package profile

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// An introduced setting is one of the profile's own names, takes its value from
// the profile's own preset and is neither renamed nor declared twice.
func TestIntroducedSettingsComeFromTheCurrentPreset(t *testing.T) {
	load := func(declaration string) ([]IntroducedSetting, error) {
		root := testkit.TempDir(t)
		directory := filepath.Join(root, "config", "profiles", "sample")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(directory, "resources"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"new", "quoted", "other"} {
			testkit.WriteFile(t, filepath.Join(directory, "resources", id+".res"), []byte("{}\n"), 0o600)
		}
		testkit.WriteFile(t, filepath.Join(directory, "yard.env"), []byte("ENVIRONMENT_PROFILES=sample\nRESOURCE_NEW_PORT=443\nRESOURCE_QUOTED_PORT=\"443\"\nRESOURCE_FOREIGN_PORT=1\nLIMITS_CPU=2\n"), 0o600)
		testkit.WriteFile(t, filepath.Join(directory, RenamedSettingsFile), []byte(declaration), 0o600)
		packages, err := Packages(root)
		if err != nil {
			t.Fatal(err)
		}
		_, introduced, err := LoadRenamedSettings(packages)
		return introduced, err
	}
	introduced, err := load(`{"schema_version":1,"introduced":["RESOURCE_NEW_PORT"]}`)
	if err != nil || !slices.Equal(introduced, []IntroducedSetting{{Profile: "sample", Name: "RESOURCE_NEW_PORT", Value: "443"}}) {
		t.Fatalf("introduced=%+v err=%v", introduced, err)
	}
	for _, declaration := range []string{
		`{"schema_version":1,"introduced":["RESOURCE_OTHER_PORT"]}`,
		`{"schema_version":1,"introduced":["RESOURCE_FOREIGN_PORT"]}`,
		`{"schema_version":1,"introduced":["LIMITS_CPU"]}`,
		`{"schema_version":1,"introduced":["RESOURCE_QUOTED_PORT"]}`,
		`{"schema_version":1,"introduced":["RESOURCE_NEW_PORT","RESOURCE_NEW_PORT"]}`,
		`{"schema_version":1,"settings":[{"from":"RESOURCE_OLD_PORT","to":"RESOURCE_NEW_PORT"}],"introduced":["RESOURCE_NEW_PORT"]}`,
		`{"schema_version":1,"settings":[{"from":"RESOURCE_NEW_PORT","to":"RESOURCE_OTHER_PORT"}],"introduced":["RESOURCE_NEW_PORT"]}`,
		`{"schema_version":1,"introduced":[]}`,
	} {
		if _, err := load(declaration); err == nil {
			t.Fatalf("invalid declaration accepted: %s", declaration)
		}
	}
}
