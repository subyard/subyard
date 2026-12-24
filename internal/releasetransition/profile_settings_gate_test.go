package releasetransition_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/blang/semver/v4"
)

var presetAssignment = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*)=(.*)$`)

// publishedProfileInputs are one profile's registration inputs exactly as the
// published release shipped them; dev/update-rollback-baseline.py records them.
type publishedProfileInputs struct {
	Preset   string               `json:"preset"`
	Runtime  *profile.RuntimeHook `json:"runtime"`
	Settings []struct {
		Name    string   `json:"name"`
		Type    string   `json:"type"`
		Default *string  `json:"default"`
		Enum    []string `json:"enum"`
		Minimum *int     `json:"minimum"`
		Maximum *int     `json:"maximum"`
	} `json:"settings"`
}

// registration is the yard registration a yard of that release carries for the
// profile: the preset `init --profile` copied, or the profile selected alone,
// plus a value for every declared setting the preset does not assign; override
// replaces the sample of one declared setting.
func (inputs publishedProfileInputs) registration(t *testing.T, name string, override [2]string) (string, map[string]string) {
	t.Helper()
	content, values := inputs.Preset, map[string]string{}
	if content == "" {
		content = "ENVIRONMENT_PROFILES=" + name + "\n"
	}
	for _, match := range presetAssignment.FindAllStringSubmatch(content, -1) {
		values[match[1]] = strings.Trim(match[2], `"`)
	}
	for index, setting := range inputs.Settings {
		if _, assigned := values[setting.Name]; assigned {
			continue
		}
		value := ""
		switch {
		case setting.Name == override[0]:
			value = override[1]
		case setting.Default != nil && *setting.Default != "":
			value = *setting.Default
		case len(setting.Enum) != 0:
			value = setting.Enum[0]
		case setting.Type == "port":
			value = fmt.Sprint(49152 + index)
		case setting.Type == "string":
			value = "published.example"
		case setting.Type == "size":
			value = "1GiB"
		default:
			t.Fatalf("profile %s setting %s has type %q without a sample value", name, setting.Name, setting.Type)
		}
		values[setting.Name] = value
		content += setting.Name + "=" + value + "\n"
	}
	return content, values
}

// presetValues are the assignments of a yard.env preset.
func presetValues(preset string) map[string]string {
	values := map[string]string{}
	for _, match := range presetAssignment.FindAllStringSubmatch(preset, -1) {
		values[match[1]] = strings.Trim(match[2], `"`)
	}
	return values
}

// publishedBaselines returns the frozen registration inputs of every supported
// direct baseline, oldest first: each anchor, hop and direct row of
// dev/e2e/published-upgrade-baselines.tsv from the update-path anchor of
// config/release-update-path.json on, including the latest published release.
func publishedBaselines(t *testing.T, root string) ([]string, map[string]map[string]publishedProfileInputs) {
	t.Helper()
	var baseline struct {
		ProfileInputs map[string]map[string]publishedProfileInputs `json:"profileInputs"`
	}
	readJSONTest(t, "testdata/published-rollback-baseline.json", &baseline)
	var path struct {
		Boundaries []struct {
			Anchor string `json:"anchor"`
		} `json:"boundaries"`
	}
	readJSONTest(t, filepath.Join(root, "config/release-update-path.json"), &path)
	if len(path.Boundaries) == 0 {
		t.Fatal("update path declares no anchor")
	}
	floor := semver.MustParse(path.Boundaries[len(path.Boundaries)-1].Anchor)
	versions := make([]semver.Version, 0, len(baseline.ProfileInputs))
	for version := range baseline.ProfileInputs {
		versions = append(versions, semver.MustParse(version))
	}
	semver.Sort(versions)
	data, err := os.ReadFile(filepath.Join(root, "dev/e2e/published-upgrade-baselines.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	var supported []semver.Version
	latest := semver.Version{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		version := semver.MustParse(fields[0])
		if version.GT(latest) {
			latest = version
		}
		if version.GTE(floor) && slices.Contains([]string{"anchor", "hop", "direct"}, fields[3]) {
			supported = append(supported, version)
		}
	}
	semver.Sort(supported)
	var want, got []string
	for _, version := range supported {
		want = append(want, version.String())
	}
	for _, version := range versions {
		got = append(got, version.String())
	}
	if len(got) == 0 || !slices.Equal(got, want) || !slices.Contains(got, floor.String()) || got[len(got)-1] != latest.String() {
		t.Fatalf("published profile inputs cover %v, want %v from the anchor %s through %s; run python3 dev/update-rollback-baseline.py from the repository root", got, want, floor, latest)
	}
	return got, baseline.ProfileInputs
}

// boundaries are the published values a narrowed declaration could reject:
// every enum member and the range bounds, one declared setting at a time. A
// preset assignment keeps its own value.
func (inputs publishedProfileInputs) boundaries() [][2]string {
	var result [][2]string
	for _, setting := range inputs.Settings {
		for _, member := range setting.Enum {
			result = append(result, [2]string{setting.Name, member})
		}
		for _, bound := range []*int{setting.Minimum, setting.Maximum} {
			if bound != nil {
				result = append(result, [2]string{setting.Name, fmt.Sprint(*bound)})
			}
		}
	}
	return result
}

// profileSettingsGate refuses a value that a yard registered by the published
// release assigned for a profile and the current release does not carry: under
// its own name or a declared rename target it must reach the effective
// environment as a name the current release reads, unless the setting is
// retired. A removed profile must be retired. upgraded maps each profile to its
// effective environment, nil when gone. known lists the names the current
// release reads: the catalog and each profile's preset and declarations. A
// retired core setting is the core's own migration.
// Pattern-only names such as RESOURCE_*_PORT pass through loading unread, so
// only the declaring profile gives them meaning.
func profileSettingsGate(previous, upgraded map[string]map[string]string, known func(owner, setting string) bool, renamed []profile.RenamedSetting, retired []profile.RetiredComponent, version string) error {
	var refusals []error
	profiles := make([]string, 0, len(previous))
	for name := range previous {
		profiles = append(profiles, name)
	}
	slices.Sort(profiles)
	for _, name := range profiles {
		environment := upgraded[name]
		if environment == nil {
			if !slices.ContainsFunc(retired, func(component profile.RetiredComponent) bool {
				return component.Kind == "profile" && component.ID == name
			}) {
				refusals = append(refusals, fmt.Errorf("profile %s of %s is gone without a retired-components.json entry", name, version))
			}
			continue
		}
		settings := make([]string, 0, len(previous[name]))
		for setting := range previous[name] {
			settings = append(settings, setting)
		}
		slices.Sort(settings)
		for _, setting := range settings {
			// A deprecated value alias such as DEV_SUDO=0 reads as its canonical value,
			// and a legacy name as its canonical name.
			value, canonical := previous[name][setting], config.CanonicalSettingName(setting)
			read, _ := (config.Catalog{}).CanonicalSettingValue(setting, value)
			carried := known(name, canonical) && environment[canonical] == read ||
				slices.ContainsFunc(renamed, func(rename profile.RenamedSetting) bool {
					return rename.Profile == name && rename.From == setting && known(name, rename.To) && environment[rename.To] == read
				}) ||
				slices.ContainsFunc(retired, func(component profile.RetiredComponent) bool { return slices.Contains(component.Settings, setting) }) ||
				canonical == setting && (config.Catalog{}).IsLegacySetting(setting)
			if !carried {
				refusals = append(refusals, fmt.Errorf("profile %s drops setting %s=%s of %s; yards registered by it lose the value: declare the rename in config/profiles/%s/%s or keep the setting", name, setting, value, version, name, profile.RenamedSettingsFile))
			}
		}
	}
	return domain.CollectRefusals(refusals...)
}

// presetIntroductionGate refuses a name a profile's current preset assigns and
// the preset of the published release did not, so yards that release
// registered lack it: the package must declare it introduced, as a rename
// target, or give the setting a default or make it optional. An introduced
// value must reach the upgraded yard unless the yard already assigned the name,
// and the release must read it after a rollback. Profiles of that release
// without a preset registered no preset values and are skipped.
func presetIntroductionGate(presets, currentPresets, previous, upgraded map[string]map[string]string, defaulted func(string) bool, renamed []profile.RenamedSetting, introduced []profile.IntroducedSetting, version string) error {
	var refusals []error
	for _, name := range slices.Sorted(maps.Keys(presets)) {
		if presets[name] == nil || upgraded[name] == nil {
			continue
		}
		for _, setting := range slices.Sorted(maps.Keys(currentPresets[name])) {
			if _, published := presets[name][setting]; published {
				continue
			}
			value := currentPresets[name][setting]
			switch {
			case slices.Contains(introduced, profile.IntroducedSetting{Profile: name, Name: setting, Value: value}):
				if _, assigned := previous[name][setting]; !assigned && upgraded[name][setting] != value {
					refusals = append(refusals, fmt.Errorf("profile %s yard of %s does not receive introduced %s=%s", name, version, setting, value))
				}
				if !config.RollbackReadableSetting(semver.MustParse(version), setting) {
					refusals = append(refusals, fmt.Errorf("profile %s introduces %s, which %s cannot read after a rollback; use a setting name that release reads", name, setting, version))
				}
			case slices.ContainsFunc(renamed, func(rename profile.RenamedSetting) bool { return rename.Profile == name && rename.To == setting }), defaulted(setting):
			default:
				refusals = append(refusals, fmt.Errorf("profile %s preset introduces %s since %s; yards registered by it lack the setting: declare it in \"introduced\" of config/profiles/%s/%s, as a rename target, or give it a default", name, setting, version, name, profile.RenamedSettingsFile))
			}
		}
	}
	return domain.CollectRefusals(refusals...)
}

// Every profile of each supported published release, as a yard of that
// release registered it, passes the current activation and loads with its
// values intact and the preset settings it lacked.
func TestPublishedProfileYardsUpgrade(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	versions, baselines := publishedBaselines(t, root)
	packages, err := profile.Packages(root)
	if err != nil {
		t.Fatal(err)
	}
	renamed, introduced, err := profile.LoadRenamedSettings(packages)
	if err != nil {
		t.Fatal(err)
	}
	retired, err := profile.LoadRetired(root)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := config.LoadCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, definition := range catalog.SettingCatalog() {
		known[definition.Name] = true
	}
	defaulted := func(setting string) bool {
		definition, ok := catalog.LookupSetting(setting)
		return ok && (definition.Optional || definition.Default != "" || definition.DefaultFrom != nil)
	}
	// Names the current release reads for each profile, built as for a published one.
	current, currentPresets := map[string]map[string]string{}, map[string]map[string]string{}
	for _, pkg := range packages {
		inputs := publishedProfileInputs{}
		if pkg.Preset != nil {
			preset, err := pkg.Preset.Read()
			if err != nil {
				t.Fatal(err)
			}
			inputs.Preset = string(preset)
			currentPresets[pkg.Name] = presetValues(inputs.Preset)
		}
		if pkg.Descriptor != nil {
			descriptor, err := pkg.Descriptor.Read()
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(descriptor, &inputs); err != nil {
				t.Fatal(err)
			}
		}
		_, current[pkg.Name] = inputs.registration(t, pkg.Name, [2]string{})
	}
	reads := func(owner, setting string) bool {
		_, declared := current[owner][setting]
		return declared || known[setting]
	}
	var upgradeRegistration func(string) (config.Loaded, error)
	type upgradeResult struct {
		environment map[string]string
		err         error
	}
	// Releases mostly share registrations; each distinct one is upgraded once.
	upgrades := map[string]upgradeResult{}
	upgrade := func(content string) (map[string]string, error) {
		if result, done := upgrades[content]; done {
			return result.environment, result.err
		}
		loaded, err := upgradeRegistration(content)
		upgrades[content] = upgradeResult{loaded.Environment, err}
		return loaded.Environment, err
	}
	upgradeRegistration = func(content string) (config.Loaded, error) {
		home := testkit.TempDir(t)
		configHome := filepath.Join(home, ".config", "subyard")
		registration := filepath.Join(configHome, "yards", "upgrade", "config.env")
		if err := os.MkdirAll(filepath.Dir(registration), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, registration, []byte(content), 0o600)
		options := config.LoadOptions{RepositoryRoot: root, OperatorHome: home, YardName: "upgrade", Environment: map[string]string{
			"SUBYARD_OPERATOR_HOME": home, "SUBYARD_CONFIG_HOME": configHome, "SUBYARD_HOME": filepath.Join(home, ".subyard"),
		}}
		loaded, err := config.Load(options)
		if err != nil {
			return loaded, err
		}
		plan, err := loaded.Catalog.PlanRenamedSettings(configHome, nil)
		if err == nil {
			err = plan.Apply(configHome)
		}
		if err != nil {
			return loaded, err
		}
		return config.Load(options)
	}
	var refusals []error
	for _, version := range versions {
		previous, upgraded, presets := map[string]map[string]string{}, map[string]map[string]string{}, map[string]map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(baselines[version])) {
			inputs := baselines[version][name]
			content, values := inputs.registration(t, name, [2]string{})
			previous[name] = values
			if inputs.Preset != "" {
				presets[name] = presetValues(inputs.Preset)
			}
			if !slices.ContainsFunc(packages, func(pkg profile.Package) bool { return pkg.Name == name }) {
				continue
			}
			environment, err := upgrade(content)
			if err != nil {
				refusals = append(refusals, fmt.Errorf("profile %s yard of %s does not load after activation: %w", name, version, err))
				delete(previous, name)
				continue
			}
			upgraded[name] = environment
			for _, boundary := range inputs.boundaries() {
				content, _ := inputs.registration(t, name, boundary)
				if _, err := upgrade(content); err != nil {
					refusals = append(refusals, fmt.Errorf("profile %s yard of %s with %s=%s does not load after activation: %w", name, version, boundary[0], boundary[1], err))
				}
			}
		}
		refusals = append(refusals, profileSettingsGate(previous, upgraded, reads, renamed, retired, version),
			presetIntroductionGate(presets, currentPresets, previous, upgraded, defaulted, renamed, introduced, version))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		t.Fatal(err)
	}
}

func TestProfileSettingsGateRequiresRename(t *testing.T) {
	previous := map[string]map[string]string{
		"sample": {"SAMPLE_OLD_PORT": "51821", "SAMPLE_CORE": "1", "SAMPLE_RETIRED": "x"},
		"gone":   {},
	}
	upgraded := map[string]map[string]string{"sample": {"SAMPLE_OLD_PORT": "51821", "SAMPLE_NEW_PORT": "51821", "SAMPLE_CORE": "1"}}
	known := func(_, setting string) bool { return setting != "SAMPLE_OLD_PORT" }
	var refusals *domain.Refusals
	if err := profileSettingsGate(previous, upgraded, known, nil, nil, "0.30.0"); !errors.As(err, &refusals) || len(refusals.Unwrap()) != 3 {
		t.Fatalf("undeclared rename, retired setting and removed profile: %v", err)
	}
	renamed := []profile.RenamedSetting{{Profile: "sample", From: "SAMPLE_OLD_PORT", To: "SAMPLE_NEW_PORT"}}
	retired := []profile.RetiredComponent{{ID: "gone", Kind: "profile", Settings: []string{"SAMPLE_RETIRED"}}}
	if err := profileSettingsGate(previous, upgraded, known, renamed, retired, "0.30.0"); err != nil {
		t.Fatal(err)
	}
	upgraded["sample"]["SAMPLE_NEW_PORT"] = "51820"
	if err := profileSettingsGate(previous, upgraded, known, renamed, retired, "0.30.0"); err == nil {
		t.Fatal("a declared rename whose value was not carried passed")
	}
}

func TestPresetIntroductionGateRequiresDeclaration(t *testing.T) {
	presets := map[string]map[string]string{"sample": {"ENVIRONMENT_PROFILES": "sample"}, "bare": nil}
	current := map[string]map[string]string{
		"sample": {"ENVIRONMENT_PROFILES": "sample", "RESOURCE_ADDED_PORT": "443", "SAMPLE_ADDED": "1", "RESOURCE_NEW_PORT": "51820", "SAMPLE_DEFAULTED": "x"},
		"bare":   {"RESOURCE_BARE_PORT": "1"},
	}
	previous := map[string]map[string]string{"sample": {"ENVIRONMENT_PROFILES": "sample"}, "bare": {}}
	upgraded := map[string]map[string]string{"sample": {"RESOURCE_ADDED_PORT": "443", "SAMPLE_ADDED": "1"}, "bare": {}}
	defaulted := func(setting string) bool { return setting == "SAMPLE_DEFAULTED" }
	renamed := []profile.RenamedSetting{{Profile: "sample", From: "RESOURCE_OLD_PORT", To: "RESOURCE_NEW_PORT"}}
	introduced := []profile.IntroducedSetting{{Profile: "sample", Name: "RESOURCE_ADDED_PORT", Value: "443"}}
	var refusals *domain.Refusals
	if err := presetIntroductionGate(presets, current, previous, upgraded, defaulted, renamed, introduced, "0.31.0"); err == nil || errors.As(err, &refusals) {
		t.Fatalf("only the undeclared SAMPLE_ADDED must refuse: %v", err)
	}
	introduced = append(introduced, profile.IntroducedSetting{Profile: "sample", Name: "SAMPLE_ADDED", Value: "1"})
	if err := presetIntroductionGate(presets, current, previous, upgraded, defaulted, renamed, introduced, "0.33.0"); err != nil {
		t.Fatal(err)
	}
	if err := presetIntroductionGate(presets, current, previous, upgraded, defaulted, renamed, introduced, "0.31.0"); err == nil {
		t.Fatal("an introduced name 0.31.0 cannot read after a rollback passed")
	}
	upgraded["sample"]["RESOURCE_ADDED_PORT"] = ""
	if err := presetIntroductionGate(presets, current, previous, upgraded, defaulted, renamed, introduced, "0.33.0"); err == nil {
		t.Fatal("an introduced value that did not reach the yard passed")
	}
}
