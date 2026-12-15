package releasetransition_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

var presetAssignment = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*)=`)

// currentProfileSettings mirrors dev/update-rollback-baseline.py: the names each
// profile's preset assigns or its declaration owns, plus the former names its
// rename declaration still carries over.
func currentProfileSettings(root string) (map[string][]string, error) {
	packages, err := profile.Packages(root)
	if err != nil {
		return nil, err
	}
	result := map[string][]string{}
	for _, pkg := range packages {
		names := []string{}
		if preset, err := os.ReadFile(filepath.Join(pkg.Root, "yard.env")); err == nil {
			for _, match := range presetAssignment.FindAllStringSubmatch(string(preset), -1) {
				names = append(names, match[1])
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		if declaration, err := os.ReadFile(filepath.Join(pkg.Root, "profile.json")); err == nil {
			var settings struct{ Settings []struct{ Name string } }
			if err := json.Unmarshal(declaration, &settings); err != nil {
				return nil, err
			}
			for _, setting := range settings.Settings {
				names = append(names, setting.Name)
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		result[pkg.Name] = names
	}
	return result, nil
}

// profileSettingsGate refuses a setting that a published profile preset or
// declaration named and the current profile drops without a declared rename,
// so yards registered by that release keep their values. A removed profile
// must be retired.
func profileSettingsGate(current, previous map[string][]string, renamed []profile.RenamedSetting, retired []profile.RetiredComponent, version string) error {
	var refusals []error
	for _, name := range slicesSortedKeys(previous) {
		names, present := current[name]
		if !present {
			if !slices.ContainsFunc(retired, func(component profile.RetiredComponent) bool {
				return component.Kind == "profile" && component.ID == name
			}) {
				refusals = append(refusals, fmt.Errorf("profile %s of %s is gone without a retired-components.json entry", name, version))
			}
			continue
		}
		for _, setting := range previous[name] {
			carried := slices.ContainsFunc(renamed, func(rename profile.RenamedSetting) bool { return rename.Profile == name && rename.From == setting })
			if !carried && !slices.Contains(names, setting) {
				refusals = append(refusals, fmt.Errorf("profile %s drops setting %s of %s; yards registered by it lose the value: declare the rename in config/profiles/%s/%s or keep the setting", name, setting, version, name, profile.RenamedSettingsFile))
			}
		}
	}
	return domain.CollectRefusals(refusals...)
}

func slicesSortedKeys(values map[string][]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestPublishedProfileSettingsSurvive(t *testing.T) {
	root := filepath.Join("..", "..")
	var baseline struct {
		Version         string              `json:"version"`
		ProfileSettings map[string][]string `json:"profileSettings"`
	}
	readJSONTest(t, "testdata/published-rollback-baseline.json", &baseline)
	if len(baseline.ProfileSettings) == 0 {
		t.Fatal("published profile settings are missing; run python3 dev/update-rollback-baseline.py from the repository root")
	}
	current, err := currentProfileSettings(root)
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
	if err := profileSettingsGate(current, baseline.ProfileSettings, renamed, retired, baseline.Version); err != nil {
		t.Fatal(err)
	}
}

func TestProfileSettingsGateRequiresRename(t *testing.T) {
	previous := map[string][]string{"sample": {"SAMPLE_OLD_PORT"}, "gone": nil}
	current := map[string][]string{"sample": {"SAMPLE_NEW_PORT"}}
	var both *domain.Refusals
	if err := profileSettingsGate(current, previous, nil, nil, "0.30.0"); !errors.As(err, &both) || len(both.Unwrap()) != 2 {
		t.Fatalf("undeclared rename and removed profile: %v", err)
	}
	renamed := []profile.RenamedSetting{{Profile: "sample", From: "SAMPLE_OLD_PORT", To: "SAMPLE_NEW_PORT"}}
	retired := []profile.RetiredComponent{{ID: "gone", Kind: "profile"}}
	if err := profileSettingsGate(current, previous, renamed, retired, "0.30.0"); err != nil {
		t.Fatal(err)
	}
}
