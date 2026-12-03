package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardrename"
)

// renameIncus records the marker relabel on top of the shared Incus fake.
type renameIncus struct {
	*testkit.Incus
	relabeled []string
}

func (incus *renameIncus) RenameYardMarkers(_ context.Context, project, instance, old, renamed string) error {
	incus.relabeled = append(incus.relabeled, project+"/"+instance+":"+old+"->"+renamed)
	if info, ok := incus.Instances[project+"/"+instance]; ok {
		info.Config["user.subyard.name"] = renamed
	}
	return nil
}

func yardRenameFixture(t *testing.T) (*cliFixture, *renameIncus, string) {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig(), withYards("vpn"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "vpn", "config.env"), "SSH_PORT=2224\n")
	identity, _, err := config.EnsureYardIdentity(fixture.ConfigHome, "vpn")
	if err != nil {
		t.Fatal(err)
	}
	incus := &renameIncus{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard-vpn/yard-vpn": {
		Name: "yard-vpn", Project: "subyard-vpn", Status: "Running", Config: map[string]string{"user.subyard.name": "vpn"},
	}}}}
	return fixture, incus, identity.ID
}

func TestYardRenameCheckRenameAndSelectByID(t *testing.T) {
	fixture, incus, id := yardRenameFixture(t)
	check := fixture.Run(Options{Incus: incus}, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "can be renamed to work") || len(incus.relabeled) != 0 {
		t.Fatalf("check = %+v, relabeled %v", check, incus.relabeled)
	}
	if _, err := os.Lstat(filepath.Join(fixture.ConfigHome, "yards", "vpn", "config.env")); err != nil {
		t.Fatalf("--check changed the yard: %v", err)
	}
	run := fixture.Run(Options{Incus: incus}, "-Y", "vpn", "rename", "work", "--yes")
	if run.Code != 0 || !strings.Contains(run.Stdout, "Yard renamed: vpn -> work") {
		t.Fatalf("rename = %+v", run)
	}
	if len(incus.relabeled) != 1 || incus.relabeled[0] != "subyard-vpn/yard-vpn:vpn->work" {
		t.Fatalf("relabeled = %v", incus.relabeled)
	}
	registration := fixture.Read(filepath.Join(fixture.ConfigHome, "yards", "work", "config.env"))
	for _, pin := range []string{"INCUS_PROJECT='subyard-vpn'", "YARD_INSTANCE_NAME='yard-vpn'", "SRV_VOLUME='yard-srv-vpn'", "SSH_HOST='yard-vpn'"} {
		if !strings.Contains(registration, pin) {
			t.Fatalf("registration %q lacks %s", registration, pin)
		}
	}
	// The stable ID now selects the renamed yard; a profile command name stays refused.
	if refused := fixture.Run(Options{Incus: incus}, "-Y", id, "rename", "vpn", "--check"); refused.Code == 0 || !strings.Contains(refused.Stderr, "profile command name") {
		t.Fatalf("rename to a command name = %+v", refused)
	}
	byID := fixture.Run(Options{Incus: incus}, "-Y", id, "rename", "play", "--check")
	if byID.Code != 0 || !strings.Contains(byID.Stdout, "Yard work can be renamed to play") {
		t.Fatalf("-Y by ID = %+v", byID)
	}
}

func TestYardRenamePendingJournalGatesAndRecovers(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	plan, err := yardrename.Prepare(yardrename.Facts{ConfigHome: fixture.ConfigHome, DataHome: fixture.DataHome, Old: "vpn", New: "work",
		Environment: map[string]string{}, Project: "subyard-vpn", Instance: "yard-vpn"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(yardrename.JournalPath(fixture.ConfigHome)), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, yardrename.JournalPath(fixture.ConfigHome), payload, 0o600)
	gated := fixture.Run(Options{Incus: incus}, "-Y", "vpn", "start", "--yes")
	if gated.Code == 0 || !strings.Contains(gated.Stderr, "yard rename vpn -> work is pending") {
		t.Fatalf("start with a pending rename = %+v", gated)
	}
	other := fixture.Run(Options{Incus: incus}, "-Y", "vpn", "rename", "play", "--yes")
	if other.Code == 0 || !strings.Contains(other.Stderr, "run yard -Y vpn rename work to finish it first") {
		t.Fatalf("other rename with a pending rename = %+v", other)
	}
	resumed := fixture.Run(Options{Incus: incus}, "-Y", "vpn", "rename", "work", "--yes")
	if resumed.Code != 0 || !strings.Contains(resumed.Stdout, "rolled back") || !strings.Contains(resumed.Stdout, "Yard renamed: vpn -> work") {
		t.Fatalf("resumed rename = %+v", resumed)
	}
	if _, pending, err := yardrename.Pending(fixture.ConfigHome); err != nil || pending {
		t.Fatalf("journal after resume: pending=%v err=%v", pending, err)
	}
}

func TestPendingYardRenameAdoptionRefusesMigration(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	fixture.Write(filepath.Join(fixture.DataHome, "owner-inventory", "yard-rename-adoption.json"), "{}\n")
	run := fixture.Run(Options{Incus: lifecycleIncus()}, "migrate", "--yes")
	if run.Code == 0 || !strings.Contains(run.Stderr, "yard rename adoption is pending") {
		t.Fatalf("migrate with a pending adoption = %+v", run)
	}
}

func TestSyncedYardGetsItsIDAtItsFirstOwnerLocalMutation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("synced"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "synced", "config.env"), "SSH_PORT=2225\n")
	// Read-only commands and refusals leave the absent identity alone.
	if run := fixture.Run(Options{Incus: lifecycleIncus()}, "-Y", "synced", "status"); strings.Contains(run.Stderr, "identity") {
		t.Fatalf("status reported the absent identity: %+v", run)
	}
	if identity, _, err := config.ReadYardIdentity(fixture.ConfigHome, "synced"); err != nil || identity != nil {
		t.Fatalf("read-only command minted %v, %v", identity, err)
	}
	fixture.Run(Options{Incus: lifecycleIncus()}, "-Y", "synced", "stop", "--yes")
	if identity, _, err := config.ReadYardIdentity(fixture.ConfigHome, "synced"); err != nil || identity == nil {
		t.Fatalf("mutation did not mint the identity: %v, %v", identity, err)
	}
}
