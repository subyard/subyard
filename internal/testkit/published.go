package testkit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// PublishedProfilePreset returns the yard.env preset the latest published
// release shipped for a profile, as dev/update-rollback-baseline.py froze it.
// A yard that release registered with `init --profile` holds exactly these
// bytes, so tests of earlier-release yards start from them, not the current tree.
func PublishedProfilePreset(t testing.TB, root, profile string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "internal/releasetransition/testdata/published-rollback-baseline.json"))
	if err != nil {
		t.Fatal(err)
	}
	var baseline struct {
		Version       string `json:"version"`
		ProfileInputs map[string]map[string]struct {
			Preset string `json:"preset"`
		} `json:"profileInputs"`
	}
	if err := json.Unmarshal(data, &baseline); err != nil {
		t.Fatal(err)
	}
	preset := baseline.ProfileInputs[baseline.Version][profile].Preset
	if preset == "" {
		t.Fatalf("the published release has no %s preset", profile)
	}
	return preset
}
