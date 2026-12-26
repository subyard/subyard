package profile

import (
	"github.com/Subyard/Subyard/internal/testkit"
	"os"
	"path/filepath"
	"testing"
)

func TestRetiredDeclarationHasNoExecutableAuthority(t *testing.T) {
	root := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(root, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config/retired-components.json")
	for _, content := range []string{
		`{"schema_version":2,"components":[]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"../foreign"}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","handler":"cleanup.sh"}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old"},{"kind":"profile","id":"old"}]}`,
		`{"schema_version":1,"components":[{"kind":"integration","id":"old","adoption_keys":["security.nesting"]}]}`,
		`{"schema_version":1,"components":[{"kind":"integration","id":"old","settings":["AGENT_foreign_COMMAND"]}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","route":{"marker_key":"foreign","device_name":"old-dashboard","guest_port":3000}}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","route":{"marker_key":"user.subyard.old","device_name":"old-dashboard","guest_port":3000}}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","route":{"marker_key":"user.subyard.old","device_name":"old-dashboard","guest_port":3000,"guard":true,"remove":true}}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","route":{"marker_key":"user.subyard.old","device_name":"old-dashboard","guest_port":3000,"remove":true,"defer":true}}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","guest_cleanup":"../scripts/cleanup.sh"}]}`,
		`{"schema_version":1,"components":[{"kind":"route","id":"old","route":{"marker_key":"user.subyard.old","device_name":"old-dashboard","guest_port":3000,"remove":true}}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","last_shipped":"latest"}]}`,
		`{"schema_version":1,"components":[{"kind":"profile","id":"old","consumers":[{"id":"old-env","zone":"*","path":"../old/{zone}.env","format":"file"}]}]}`,
	} {
		testkit.WriteFile(t, path, []byte(content), 0644)
		if _, err := LoadRetired(root); err == nil {
			t.Fatalf("invalid declaration accepted: %s", content)
		}
	}
}

// A retained 0.30.0-0.39.1 release root declares its route with "defer".
func TestRetiredLoadsPublishedLegacyDeclaration(t *testing.T) {
	root := testkit.TempDir(t)
	content, err := os.ReadFile("testdata/retired-components-v0.39.1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "config/retired-components.json"), content, 0644)
	components, err := LoadRetired(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(components) != 3 || components[2].ID != "openlit" || !components[2].Route.Defer || components[2].Route.Guard || components[2].Route.Remove {
		t.Fatalf("legacy declaration read differently: %+v", components)
	}
}
