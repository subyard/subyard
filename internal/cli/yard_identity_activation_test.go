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

func TestYardIdentityActivationMintsOnceAndSkipsRemoteAliases(t *testing.T) {
	home := testkit.TempDir(t)
	for name, content := range map[string]string{"vpn": "SSH_PORT=2224\n", "alias": "ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner\n"} {
		if err := os.MkdirAll(filepath.Join(home, "yards", name), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(home, "yards", name, "config.env"), []byte(content), 0o600)
	}
	owner := &yardIdentityActivation{home: home}
	first, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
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
	again, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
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
	observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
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
	home := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(home, "config.env"), []byte("SSH_PORT=2222\n"), 0o600)
	cold := &yardIdentityActivation{home: home, Cold: func() bool { return true }}
	if observed, err := cold.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || !observed.Converged {
		t.Fatalf("cold observation = %+v, %v", observed, err)
	}
	owner := &yardIdentityActivation{home: home, Cold: func() bool { return false }}
	observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || observed.Converged || len(observed.Consequences) != 1 || !strings.Contains(observed.Consequences[0], "yard default") {
		t.Fatalf("warm observation = %+v, %v", observed, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if identity, _, err := config.ReadYardIdentity(home, "default"); err != nil || identity == nil {
		t.Fatalf("default identity = %v, %v", identity, err)
	}
	if again, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || !again.Converged {
		t.Fatalf("second observation = %+v, %v", again, err)
	}
}
