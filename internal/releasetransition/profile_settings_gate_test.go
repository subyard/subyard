package releasetransition_test

import (
	"encoding/json"
	"errors"
	"fmt"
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
)

var presetAssignment = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*)=(.*)$`)

// publishedProfileInputs are one profile's registration inputs exactly as the
// published release shipped them; dev/update-rollback-baseline.py records them.
type publishedProfileInputs struct {
	Preset   string `json:"preset"`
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
// release reads: the catalog and each profile's preset and declarations.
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
			value := previous[name][setting]
			carried := known(name, setting) && environment[setting] == value ||
				slices.ContainsFunc(renamed, func(rename profile.RenamedSetting) bool {
					return rename.Profile == name && rename.From == setting && known(name, rename.To) && environment[rename.To] == value
				}) ||
				slices.ContainsFunc(retired, func(component profile.RetiredComponent) bool { return slices.Contains(component.Settings, setting) })
			if !carried {
				refusals = append(refusals, fmt.Errorf("profile %s drops setting %s=%s of %s; yards registered by it lose the value: declare the rename in config/profiles/%s/%s or keep the setting", name, setting, value, version, name, profile.RenamedSettingsFile))
			}
		}
	}
	return domain.CollectRefusals(refusals...)
}

// Every profile of the latest published release, as a yard of that release
// registered it, passes the current activation and loads with its values intact.
func TestPublishedProfileYardsUpgrade(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var baseline struct {
		Version       string                            `json:"version"`
		ProfileInputs map[string]publishedProfileInputs `json:"profileInputs"`
	}
	readJSONTest(t, "testdata/published-rollback-baseline.json", &baseline)
	if len(baseline.ProfileInputs) == 0 {
		t.Fatal("published profile inputs are missing; run python3 dev/update-rollback-baseline.py from the repository root")
	}
	packages, err := profile.Packages(root)
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := profile.LoadRenamedSettings(root)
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
	// Names the current release reads for each profile, built as for a published one.
	current := map[string]map[string]string{}
	for _, pkg := range packages {
		inputs := publishedProfileInputs{}
		if pkg.Preset != nil {
			preset, err := pkg.Preset.Read()
			if err != nil {
				t.Fatal(err)
			}
			inputs.Preset = string(preset)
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
	previous, upgraded := map[string]map[string]string{}, map[string]map[string]string{}
	var refusals []error
	upgrade := func(content string) (config.Loaded, error) {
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
	for name, inputs := range baseline.ProfileInputs {
		content, values := inputs.registration(t, name, [2]string{})
		previous[name] = values
		if !slices.ContainsFunc(packages, func(pkg profile.Package) bool { return pkg.Name == name }) {
			continue
		}
		loaded, err := upgrade(content)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("profile %s yard of %s does not load after activation: %w", name, baseline.Version, err))
			delete(previous, name)
			continue
		}
		upgraded[name] = loaded.Environment
		for _, boundary := range inputs.boundaries() {
			content, _ := inputs.registration(t, name, boundary)
			if _, err := upgrade(content); err != nil {
				refusals = append(refusals, fmt.Errorf("profile %s yard of %s with %s=%s does not load after activation: %w", name, baseline.Version, boundary[0], boundary[1], err))
			}
		}
	}
	refusals = append(refusals, profileSettingsGate(previous, upgraded, reads, renamed, retired, baseline.Version))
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
