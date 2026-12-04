package configsync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A controller following an owner's yard rename rewrites OWNER_YARD_NAME in
// its alias registration. Alias settings are local-only, so the registration
// is never in the Git source or its cache: config sync keeps the rewritten
// local file as it is, with no change, conflict or restore.
func TestRewrittenAliasRegistrationStaysLocalAcrossConfigSync(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	alias := "ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner.example\nOWNER_YARD_NAME=vpn\n"
	fixture.writeSource("hosts/owner-a/yards/alias/config.env", alias)
	fixture.commit("alias in Git")
	if _, err := BuildPlan(fixture.options(false)); err == nil || !strings.Contains(err.Error(), "OWNER_YARD_NAME (scalar settings): setting is local-only") {
		t.Fatalf("source alias registration = %v, want a local-only refusal", err)
	}
	if err := os.RemoveAll(filepath.Join(fixture.source, "hosts")); err != nil {
		t.Fatal(err)
	}
	fixture.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2234\n")
	fixture.commit("managed yard only")
	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(fixture.configHome, "yards", "alias", "config.env")
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, local, []byte(alias), 0o600)
	renamed := strings.ReplaceAll(alias, "OWNER_YARD_NAME=vpn", "OWNER_YARD_NAME=work")
	testkit.WriteFile(t, local, []byte(renamed), 0o600)

	fixture.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2235\n")
	fixture.commit("unrelated source change")
	next, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range next.Changes {
		if strings.Contains(change.Path, "alias") {
			t.Fatalf("config sync planned %+v for the local alias", change)
		}
	}
	if err := Apply(next); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, local, renamed, 0o600)
	if _, err := os.Lstat(filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "alias")); !os.IsNotExist(err) {
		t.Fatalf("alias appeared in the Git cache: %v", err)
	}
}
