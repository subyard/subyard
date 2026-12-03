package ownerinventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

const (
	yardIDWork  = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	yardIDOther = "7d1c2b3a-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
)

func renamedInventory(hostID string, observed time.Time, yards ...domain.OwnerYard) domain.OwnerInventory {
	inventory := fixtureInventory(hostID, observed)
	for _, yard := range yards {
		yard.Kind, yard.Instance, yard.State, yard.SSHPort, yard.DevUser = "container", "yard-"+yard.Name, "RUNNING", 2223, "dev"
		inventory.Yards = append(inventory.Yards, yard)
	}
	return inventory
}

func TestPlanYardAdoptionFollowsIDsAndUniqueFormerNames(t *testing.T) {
	now := time.Now()
	current := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})
	byID := PlanYardAdoption(Connection{HostID: "owner-a", Yards: map[string]YardRoute{"vpn": {SSHHost: "yard-vpn", ID: yardIDWork}}}, []string{"vpn"}, nil, current)
	if len(byID.Conflicts) != 0 || len(byID.Renames) != 1 || byID.Renames[0] != (YardRename{Old: "vpn", New: "work", ID: yardIDWork}) {
		t.Fatalf("ID plan = %+v", byID)
	}
	byFormer := PlanYardAdoption(Connection{HostID: "owner-a"}, []string{"vpn"}, nil, current)
	if len(byFormer.Renames) != 1 || byFormer.Renames[0].New != "work" {
		t.Fatalf("former-name plan = %+v", byFormer)
	}
	previous := renamedInventory("owner-a", now, domain.OwnerYard{Name: "vpn", ID: yardIDWork})
	byPrevious := PlanYardAdoption(Connection{HostID: "owner-a"}, []string{"vpn"}, &previous, current)
	if len(byPrevious.Renames) != 1 {
		t.Fatalf("previous-inventory plan = %+v", byPrevious)
	}
	learned := PlanYardAdoption(Connection{HostID: "owner-a", Yards: map[string]YardRoute{"work": {SSHHost: "yard-work"}}}, []string{"work"}, nil, current)
	if learned.Learned["work"] != yardIDWork || len(learned.Renames) != 0 {
		t.Fatalf("learning plan = %+v", learned)
	}
	// An owner without yard identities (an older release) changes nothing.
	old := PlanYardAdoption(Connection{HostID: "owner-a"}, []string{"vpn"}, nil, renamedInventory("owner-a", now, domain.OwnerYard{Name: "work"}))
	if len(old.Renames) != 0 || len(old.Conflicts) != 0 || len(old.Learned) != 0 {
		t.Fatalf("plan without identities = %+v", old)
	}
}

func TestPlanYardAdoptionRefusesAmbiguity(t *testing.T) {
	now := time.Now()
	for name, test := range map[string]struct {
		connection Connection
		known      []string
		current    domain.OwnerInventory
		want       string
	}{
		"former name reused by another yard": {
			Connection{HostID: "owner-a", Yards: map[string]YardRoute{"vpn": {SSHHost: "yard-vpn", ID: yardIDWork}}}, []string{"vpn"},
			renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}}, domain.OwnerYard{Name: "vpn", ID: yardIDOther}),
			"now belongs to another yard",
		},
		"former name reused without a learned ID": {
			Connection{HostID: "owner-a"}, []string{"vpn"},
			renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}}, domain.OwnerYard{Name: "vpn", ID: yardIDOther}),
			"former name of another yard",
		},
		"several former owners": {
			Connection{HostID: "owner-a"}, []string{"vpn"},
			renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}}, domain.OwnerYard{Name: "play", ID: yardIDOther, FormerNames: []string{"vpn"}}),
			"several yards",
		},
		"new name has controller state": {
			Connection{HostID: "owner-a"}, []string{"vpn", "work"},
			renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}}),
			"already has controller state",
		},
	} {
		plan := PlanYardAdoption(test.connection, test.known, nil, test.current)
		if len(plan.Renames) != 0 || len(plan.Conflicts) == 0 || !strings.Contains(errors.Join(plan.Conflicts...).Error(), test.want) {
			t.Errorf("%s: plan = %+v, want conflict %q", name, plan, test.want)
		}
	}
}

type fakeAliases struct {
	path   string
	before []byte
}

func (aliases fakeAliases) Yards(string) ([]string, error) { return []string{"vpn"}, nil }
func (aliases fakeAliases) Rewrites(_ string, renames []YardRename) ([]AliasRewrite, error) {
	sum := sha256.Sum256(aliases.before)
	return []AliasRewrite{{Path: aliases.path, BeforeDigest: hex.EncodeToString(sum[:]),
		After: []byte(strings.ReplaceAll(string(aliases.before), "OWNER_YARD_NAME=vpn", "OWNER_YARD_NAME="+renames[0].New)), Mode: 0o600}}, nil
}

func yardAdoptionFixture(t *testing.T, trust SSHHostTrust, now time.Time) (Connections, fakeAliases) {
	t.Helper()
	store := Connections{Root: testkit.TempDir(t)}
	if err := store.Write(Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust,
		Yards: map[string]YardRoute{"vpn": {SSHHost: "yard-vpn"}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.cache().Write(Snapshot{FetchedAt: now, Inventory: renamedInventory("owner-a", now, domain.OwnerYard{Name: "vpn", ID: yardIDWork})}); err != nil {
		t.Fatal(err)
	}
	routing := filepath.Join(store.routingPath("owner-a"), "vpn", "projects")
	if err := os.MkdirAll(routing, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(routing, "state"), []byte("kept\n"), 0o600)
	config := filepath.Join(testkit.TempDir(t), "config.env")
	before := []byte("ACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\nOWNER_YARD_NAME=vpn\n")
	testkit.WriteFile(t, config, before, 0o600)
	return store, fakeAliases{path: config, before: before}
}

func assertYardAdopted(t *testing.T, store Connections, aliases fakeAliases) {
	t.Helper()
	records, err := store.List()
	if err != nil || len(records) != 1 || records[0].Yards["work"].ID != yardIDWork {
		t.Fatalf("connection did not follow the rename: %#v, %v", records, err)
	}
	if _, stale := records[0].Yards["vpn"]; stale {
		t.Fatalf("old route survived: %#v", records[0].Yards)
	}
	if _, err := os.Stat(filepath.Join(store.routingPath("owner-a"), "work", "projects", "state")); err != nil {
		t.Fatalf("routing state did not move: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(store.routingPath("owner-a"), "vpn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old routing survived: %v", err)
	}
	alias, err := os.ReadFile(aliases.path)
	if err != nil || !strings.Contains(string(alias), "OWNER_YARD_NAME=work\n") {
		t.Fatalf("alias = %q, %v", alias, err)
	}
	cached, err := store.cache().Read("owner-a")
	if err != nil || !slices.ContainsFunc(cached.Inventory.Yards, func(yard domain.OwnerYard) bool { return yard.Name == "work" }) {
		t.Fatalf("cache did not publish the renamed inventory: %v", err)
	}
}

func TestYardRenameAdoptionRecoversFromEveryDurableIOBoundary(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	var aliases fakeAliases
	ownerSweep(t, 6, []string{"owner-a"}, func(t *testing.T) (Connections, func(Connections) error) {
		var store Connections
		store, aliases = yardAdoptionFixture(t, trust, now)
		snapshot := Snapshot{FetchedAt: now.Add(time.Minute), Inventory: renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})}
		connection, _ := store.ListReadOnly()
		return store, func(store Connections) error {
			_, err := store.AdoptYardRenames(connection[0], snapshot, aliases)
			return err
		}
	}, func(t *testing.T, store Connections) {
		assertYardAdopted(t, store, aliases)
	}, ownerIOJournalWrite, ownerIOConnectionWrite, ownerIORoutingRename, ownerIOCacheWrite, ownerIODirectorySync, ownerIOJournalCleanup)
}

func TestYardRenameAdoptionKeepsStateOnConflict(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	store, aliases := yardAdoptionFixture(t, trust, now)
	connection, _ := store.ListReadOnly()
	inventory := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}}, domain.OwnerYard{Name: "vpn", ID: yardIDOther})
	plan, err := store.AdoptYardRenames(connection[0], Snapshot{FetchedAt: now, Inventory: inventory}, aliases)
	if err != nil || len(plan.Conflicts) == 0 || len(plan.Renames) != 0 {
		t.Fatalf("conflict plan = %+v, %v", plan, err)
	}
	if _, err := os.Stat(filepath.Join(store.routingPath("owner-a"), "vpn", "projects", "state")); err != nil {
		t.Fatalf("conflict moved routing state: %v", err)
	}
	if pending, _ := store.InspectPendingRecovery(); len(pending) != 0 {
		t.Fatalf("conflict left journals %v", pending)
	}
}

type brokenAliases struct{ err error }

func (aliases brokenAliases) Yards(string) ([]string, error) { return nil, aliases.err }
func (aliases brokenAliases) Rewrites(string, []YardRename) ([]AliasRewrite, error) {
	return nil, aliases.err
}

// An adoption problem adopts nothing, yet the refresh still returns the
// inventory; the problem is recorded for yard check until an adoption works.
func TestRefreshSucceedsWhenYardRenameAdoptionFails(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	store, aliases := yardAdoptionFixture(t, trust, now)
	connection, _ := store.ListReadOnly()
	inventory := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})
	client := Client{Transport: &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}, verifiedFingerprint: trust.Fingerprint}
	fetched, err := RefreshConnectionWithAliases(context.Background(), client, store, connection[0], now, brokenAliases{errors.New("alias registration unreadable")})
	if err != nil || fetched.HostID != "owner-a" {
		t.Fatalf("refresh = %+v, %v", fetched, err)
	}
	problems, err := store.YardAdoptionProblems()
	if err != nil || !strings.Contains(problems["owner-a"], "alias registration unreadable") {
		t.Fatalf("problems = %v, %v", problems, err)
	}
	if _, err := os.Stat(filepath.Join(store.routingPath("owner-a"), "vpn", "projects", "state")); err != nil {
		t.Fatalf("failed adoption moved routing state: %v", err)
	}
	client.Transport = &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}
	if _, err := RefreshConnectionWithAliases(context.Background(), client, store, connection[0], now, aliases); err != nil {
		t.Fatal(err)
	}
	assertYardAdopted(t, store, aliases)
	if problems, err := store.YardAdoptionProblems(); err != nil || len(problems) != 0 {
		t.Fatalf("problem survived a successful adoption: %v, %v", problems, err)
	}
}
