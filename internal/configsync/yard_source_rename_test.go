package configsync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
)

// A sync between renaming a yard's directory in the source and running yard
// rename moves only the synced settings: the yard stays registered under its
// old name with its instance, no local yard appears under the new name, and
// the plan names the pending rename.
func TestSyncAfterASourceYardRenameLeavesTheRenamePending(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/yards/old/config.env", "DEV_UID=2234\n")
	fixture.commit("add yard")
	options := fixture.options(false)
	// The old yard has an instance, so a lost definition would orphan it.
	options.YardInUse = func(string) (string, bool, error) { return "managed Incus yard exists", true, nil }
	plan, err := BuildPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards", "old", "config.env"), "SSH_PORT=3330\n", 0o600)
	if err := os.Rename(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "old"), filepath.Join(fixture.source, "hosts", "owner-a", "yards", "new")); err != nil {
		t.Fatal(err)
	}
	fixture.commit("rename yard")
	plan, err = BuildPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	if rename, ok := plan.PendingYardSourceRename(); !ok || rename != (YardSourceRename{Old: "old", New: "new"}) {
		t.Fatalf("pending rename = %+v, %v; changes %+v", rename, ok, plan.Changes)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards")
	for path, want := range map[string]bool{
		filepath.Join(fixture.configHome, "yards", "old", "config.env"): true,
		filepath.Join(fixture.configHome, "yards", "new"):               false,
		filepath.Join(cache, "new", "config.env"):                       true,
		filepath.Join(cache, "old", "config.env"):                       false,
	} {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", path, err == nil, want)
		}
	}
}
