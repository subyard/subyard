package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// identityUpdate activates the first release with yard identities over an
// older one, whose yards the backfill identifies.
var identityUpdate = releasetransition.ReleasePair{From: "0.34.0-older", Target: "0.35.0-identity"}

// A release installed fresh has no yard that predates identities: a yard
// defined by hand afterwards does not hold the release for a migration; init
// gives it its ID.
func TestYardIdentityActivationIgnoresYardsDefinedAfterAFreshInstall(t *testing.T) {
	home := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(home, "config.env"), []byte("STORAGE_PATH=/srv/pool\n"), 0o600)
	if err := os.MkdirAll(filepath.Join(home, "yards", "hermes"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, "yards", "hermes", "config.env"), []byte("SSH_PORT=35001\n"), 0o600)
	owner := &yardIdentityActivation{home: home, Cold: func() bool { return false }}
	active := releasetransition.ReleasePair{From: "0.35.0-identity", Target: "0.35.0-identity"}
	for _, releases := range []releasetransition.ReleasePair{{Target: "0.35.0-identity"}, active} {
		observed, err := owner.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: "0.35.0-identity"})
		if err != nil || !observed.Converged || len(observed.Consequences) != 0 {
			t.Fatalf("fresh install %+v observation = %+v, %v", releases, observed, err)
		}
	}
	// The update over an older release identifies the yards it finds.
	if observed, err := owner.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{}); err != nil || observed.Converged {
		t.Fatalf("update observation = %+v, %v", observed, err)
	}
}

// A cold install updated while still cold writes no backfill marker; a yard
// defined by hand afterwards does not hold the updated release either.
func TestYardIdentityActivationIgnoresYardsDefinedAfterAColdUpdate(t *testing.T) {
	home := testkit.TempDir(t)
	cold := &yardIdentityActivation{home: home, Cold: func() bool { return true }}
	update := releasetransition.ReleasePair{From: "0.35.0-identity", Target: "0.36.0-identity"}
	if observed, err := cold.Observe(context.Background(), update, releasetransition.ReleaseLinks{}); err != nil || !observed.Converged {
		t.Fatalf("cold update observation = %+v, %v", observed, err)
	}
	if backfilled, err := config.YardIdentityBackfilled(home); err != nil || backfilled {
		t.Fatalf("cold update wrote the backfill marker: %v, %v", backfilled, err)
	}
	if err := os.MkdirAll(filepath.Join(home, "yards", "hermes"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, "yards", "hermes", "config.env"), []byte("SSH_PORT=35001\n"), 0o600)
	owner := &yardIdentityActivation{home: home, Cold: func() bool { return false }}
	previous := releasetransition.ReleaseID("0.35.0-identity")
	updated := releasetransition.ReleasePair{From: "0.36.0-identity", Previous: &previous, Target: "0.36.0-identity"}
	if observed, err := owner.Observe(context.Background(), updated, releasetransition.ReleaseLinks{Active: "0.36.0-identity", Previous: &previous}); err != nil || !observed.Converged {
		t.Fatalf("hand-defined yard after a cold update = %+v, %v", observed, err)
	}
}

func TestYardIdentityActivationMintsOnceAndSkipsRemoteAliases(t *testing.T) {
	home := testkit.TempDir(t)
	for name, content := range map[string]string{"vpn": "SSH_PORT=2224\n", "alias": "ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner\n"} {
		if err := os.MkdirAll(filepath.Join(home, "yards", name), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(home, "yards", name, "config.env"), []byte(content), 0o600)
	}
	owner := &yardIdentityActivation{home: home}
	first, err := owner.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{})
	if err != nil || first.Converged || len(first.Consequences) != 1 {
		t.Fatalf("first observation = %+v, %v; want vpn only", first, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	minted, _, err := config.ReadYardIdentity(home, "vpn")
	if err != nil || minted == nil {
		t.Fatalf("vpn identity = %v, %v", minted, err)
	}
	if alias, _, err := config.ReadYardIdentity(home, "alias"); err != nil || alias != nil {
		t.Fatalf("remote alias identity = %v, %v", alias, err)
	}
	again, err := owner.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{})
	if err != nil || !again.Converged || again.Binding != first.Binding {
		t.Fatalf("second observation = %+v, %v", again, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if kept, _, _ := config.ReadYardIdentity(home, "vpn"); kept == nil || kept.ID != minted.ID {
		t.Fatalf("identity changed: %v -> %v", minted, kept)
	}
}

func TestYardIdentityActivationLeavesColdInstallationUntouched(t *testing.T) {
	home := testkit.TempDir(t)
	owner := &yardIdentityActivation{home: home}
	observed, err := owner.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{})
	if err != nil || !observed.Converged || len(observed.Consequences) != 0 {
		t.Fatalf("cold observation = %+v, %v; want converged", observed, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("cold installation was written: %v, %v", entries, err)
	}
}

// A default yard from before yards/default existed reads the host-wide layer;
// on an installation that is not cold it gets its ID like every other yard.
func TestYardIdentityActivationIdentifiesHistoricalDefaultYard(t *testing.T) {
	home, operator := testkit.TempDir(t), testkit.TempDir(t)
	// A historical default yard has no yards/default; its init left the
	// operator SSH snippet. Host-wide settings alone do not define it.
	testkit.WriteFile(t, filepath.Join(home, "config.env"), []byte("SSH_PORT=2222\n"), 0o600)
	settingsOnly := &yardIdentityActivation{home: home, Cold: func() bool { return false }}
	if observed, err := settingsOnly.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{}); err != nil || !observed.Converged {
		t.Fatalf("host-wide settings only = %+v, %v", observed, err)
	}
	if err := os.MkdirAll(filepath.Join(operator, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(operator, ".ssh", "subyard.config"), []byte("Host yard\n"), 0o600)
	cold := &yardIdentityActivation{home: home, operatorHome: operator, Cold: func() bool { return true }}
	if observed, err := cold.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{}); err != nil || !observed.Converged {
		t.Fatalf("cold observation = %+v, %v", observed, err)
	}
	owner := &yardIdentityActivation{home: home, operatorHome: operator, Cold: func() bool { return false }}
	observed, err := owner.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{})
	if err != nil || observed.Converged || len(observed.Consequences) != 1 || !strings.Contains(observed.Consequences[0], "yard default") {
		t.Fatalf("warm observation = %+v, %v", observed, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if identity, _, err := config.ReadYardIdentity(home, "default"); err != nil || identity == nil {
		t.Fatalf("default identity = %v, %v", identity, err)
	}
	if again, err := owner.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{}); err != nil || !again.Converged {
		t.Fatalf("second observation = %+v, %v", again, err)
	}
}

// A host that only defined named yards has no default yard: the backfill
// identifies the named yards and writes no yards/default.
func TestYardIdentityActivationLeavesAnUndefinedDefaultYardUnwritten(t *testing.T) {
	home := testkit.TempDir(t)
	if err := os.MkdirAll(filepath.Join(home, "yards", "hermes"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, "yards", "hermes", "config.env"), []byte("SSH_PORT=35001\n"), 0o600)
	owner := &yardIdentityActivation{home: home, Cold: func() bool { return false }}
	observed, err := owner.Observe(context.Background(), identityUpdate, releasetransition.ReleaseLinks{})
	if err != nil || observed.Converged || strings.Join(observed.Consequences, ";") != "assign a stable yard ID to yard hermes" {
		t.Fatalf("observation = %+v, %v", observed, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, "yards", "default")); !os.IsNotExist(err) {
		t.Fatalf("the backfill wrote an undefined default yard: %v", err)
	}
	if identity, _, err := config.ReadYardIdentity(home, "hermes"); err != nil || identity == nil {
		t.Fatalf("hermes identity = %v, %v", identity, err)
	}
}
