package github_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A client builds the App form from profile.list, without knowing the profile.
func TestProfileListDescribesTheAppSetup(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	home := testkit.TempDir(t)
	loaded, err := config.Load(config.LoadOptions{RepositoryRoot: root, OperatorHome: home, YardName: "default", Environment: map[string]string{
		"HOME": home, "SUBYARD_OPERATOR_HOME": home, "SUBYARD_CONFIG_HOME": filepath.Join(home, "config"), "SUBYARD_HOME": filepath.Join(home, "data"),
		"ENVIRONMENT_PROFILES": ""}})
	if err != nil {
		t.Fatal(err)
	}
	list, err := (ownerapi.Service{Loaded: loaded, RepositoryRoot: root}).ProfileList(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range list.Profiles {
		if entry.Name != "github" {
			continue
		}
		if entry.Setup == nil || entry.Setup.Title == "" || len(entry.Setup.Instructions) == 0 {
			t.Fatalf("setup %+v", entry.Setup)
		}
		fields, _ := json.Marshal(entry.Setup.Fields)
		if string(fields) != `[{"name":"app_id","label":"App ID","kind":"numeric-string"},{"name":"installation_id","label":"Installation ID","kind":"positive-integer"}]` {
			t.Fatalf("fields %s", fields)
		}
		return
	}
	t.Fatal("the profile is not listed")
}
