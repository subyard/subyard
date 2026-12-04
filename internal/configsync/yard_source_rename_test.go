package configsync

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
)

func (fixture *syncFixture) sync(options Options) error {
	fixture.t.Helper()
	plan, err := BuildPlan(options)
	if err != nil {
		return err
	}
	return Apply(plan)
}

func (fixture *syncFixture) moveSourceYard(old, renamed string) {
	fixture.t.Helper()
	yards := filepath.Join(fixture.source, "hosts", fixture.hostID, "yards")
	if err := os.Rename(filepath.Join(yards, old), filepath.Join(yards, renamed)); err != nil {
		fixture.t.Fatal(err)
	}
}

func inUse(names ...string) YardUseProbe {
	return func(name string) (string, bool, error) {
		return "managed Incus yard exists", slices.Contains(names, name), nil
	}
}

// A sync between renaming a yard's directory in the source and running yard
// rename moves only the synced settings, while another Git yard stays: the
// yard stays registered under its old name, no local yard appears under the
// new name, and the pending rename survives later syncs that update the new
// name's settings.
func TestSyncAfterASourceYardRenameKeepsTheRenamePending(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/yards/old/config.env", "DEV_UID=2234\n")
	fixture.writeSource("hosts/owner-a/yards/stay/config.env", "DEV_UID=2236\n")
	fixture.commit("add yards")
	options := fixture.options(false)
	options.YardInUse = inUse("old", "stay")
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards", "old", "config.env"), "SSH_PORT=3330\n", 0o600)
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards", "stay", "config.env"), "SSH_PORT=3331\n", 0o600)
	if err := fixture.sync(options); err != nil {
		t.Fatal(err)
	}
	fixture.moveSourceYard("old", "new")
	fixture.commit("rename yard")
	if err := fixture.sync(options); err != nil {
		t.Fatal(err)
	}
	fixture.writeSource("hosts/owner-a/yards/new/config.env", "DEV_UID=2235\n")
	fixture.commit("update the renamed yard")
	if err := fixture.sync(options); err != nil {
		t.Fatal(err)
	}
	if renames, err := PendingYardSourceRenames(fixture.configHome); err != nil || len(renames) != 1 || renames[0] != (YardSourceRename{Old: "old", New: "new"}) {
		t.Fatalf("pending renames = %+v, %v", renames, err)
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

// Only the definitions this sync removes and adds make a rename: deleting a
// yard with state while another Git-only yard stays is still refused.
func TestSyncStillRefusesDeletingAYardWithStateBesideAnotherGitYard(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/yards/gone/config.env", "DEV_UID=2234\n")
	fixture.writeSource("hosts/owner-a/yards/other/config.env", "DEV_UID=2236\n")
	fixture.commit("add yards")
	options := fixture.options(false)
	options.YardInUse = inUse("gone")
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards", "other", "config.env"), "SSH_PORT=3331\n", 0o600)
	if err := fixture.sync(options); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "gone")); err != nil {
		t.Fatal(err)
	}
	fixture.commit("remove yard")
	if _, err := BuildPlan(options); err == nil || !strings.Contains(err.Error(), "cannot delete yard gone definition while authoritative state exists") {
		t.Fatalf("deletion = %v", err)
	}
}

// A yard removed from the source in one sync and a yard added in a later one
// are not a rename: their native resources still may not collide.
func TestSyncChecksResourcesOfAYardAddedAfterAnotherWasRemoved(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/yards/old/config.env", "DEV_UID=2234\n")
	fixture.commit("add yard")
	options := fixture.options(false)
	if err := fixture.sync(options); err != nil {
		t.Fatal(err)
	}
	// The removed yard keeps a local registration with the port a new
	// Git-only yard takes from the fixture template.
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards", "old", "config.env"), "SSH_PORT=2234\n", 0o600)
	if err := os.RemoveAll(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "old")); err != nil {
		t.Fatal(err)
	}
	fixture.commit("remove yard")
	if err := fixture.sync(options); err != nil {
		t.Fatal(err)
	}
	fixture.writeSource("hosts/owner-a/yards/new/config.env", "DEV_UID=2235\n")
	fixture.commit("add another yard")
	if _, err := BuildPlan(options); err == nil || !strings.Contains(err.Error(), "is used by both yard") {
		t.Fatalf("colliding yard = %v", err)
	}
}
