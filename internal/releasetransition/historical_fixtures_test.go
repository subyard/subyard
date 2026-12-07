package releasetransition

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func settingsV2Fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	configHome := t.TempDir()
	if err := os.Chmod(configHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configHome, "yards"), 0o700); err != nil {
		t.Fatal(err)
	}
	for relative, content := range files {
		path := filepath.Join(configHome, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return configHome
}

// v2HistoricalRegistryPayload is the frozen v0.30.0 registry reduced to its
// epoch-1 settings and owner-registration migrations: retained history and
// rollback targets read it; the current engine never runs its migrations.
func v2HistoricalRegistryPayload(t *testing.T) []byte {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join("testdata", "v0.30.0-release-transition.json"))
	if err != nil {
		t.Fatal(err)
	}
	var registry RegistryV2
	if err := json.Unmarshal(payload, &registry); err != nil {
		t.Fatal(err)
	}
	registry.CurrentEpochs["owner-registration"] = 2
	registry.Migrations = slices.DeleteFunc(registry.Migrations, func(m MigrationDefinitionV2) bool { return nativeMigration(m) })
	registry.CurrentEpochs["power-metadata"] = 1
	registry.Migrations = slices.DeleteFunc(registry.Migrations, func(m MigrationDefinitionV2) bool {
		return m.Kind == "owner-publication-state-v1" || m.Kind == nmDeviceGuardMigration
	})
	registry.CurrentEpochs["settings"] = 2
	registry.Migrations = slices.DeleteFunc(registry.Migrations, func(m MigrationDefinitionV2) bool { return m.Kind == localSSHPortMigration })
	payload, err = json.Marshal(registry)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func v2HistoricalTestRegistry(t *testing.T) RegistryV2 {
	t.Helper()
	registry, _, err := ParseRegistryV2(v2HistoricalRegistryPayload(t), BuiltinCapabilityCatalog())
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

// v2RegistryPayloadBeforeVehicle is the vehicle registry before its migration
// was introduced: every domain at its current floor.
func v2RegistryPayloadBeforeVehicle() []byte {
	return []byte(`{"schemaVersion":2,"minimumEpochs":{"owner-registration":3,"power-metadata":3,"project-state":1,"settings":3},"currentEpochs":{"owner-registration":3,"power-metadata":3,"project-state":1,"settings":3},"migrations":[]}` + "\n")
}

// goldenFirstJournal names the journal a golden history retains for its
// assertions; it is not a file of the history.
const goldenFirstJournal = "#first-journal"

// goldenHistory reads a configuration tree the pre-retirement engine wrote.
func goldenHistory(t *testing.T, name string) map[string]string {
	t.Helper()
	var files map[string]string
	if err := json.Unmarshal(mustReadTestdata(t, name), &files); err != nil {
		t.Fatal(err)
	}
	return files
}
