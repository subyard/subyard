package ownerinventory

import (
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

// A name follows its ID only when the name is gone and one yard now serves
// the ID; in every other case the name wins.
func TestPlanYardAdoptionFollowsOnlyAGoneNameWhoseIDMoved(t *testing.T) {
	now := time.Now()
	yard := func(name, id string) domain.OwnerYard { return domain.OwnerYard{Name: name, ID: id} }
	previous := renamedInventory("owner-a", now, yard("vpn", yardIDWork))
	for name, test := range map[string]struct {
		previous, current domain.OwnerInventory
		want              []YardRename
	}{
		"renamed":                  {previous, renamedInventory("owner-a", now, yard("work", yardIDWork)), []YardRename{{Old: "vpn", New: "work"}}},
		"name still served":        {previous, renamedInventory("owner-a", now, yard("vpn", yardIDOther), yard("work", yardIDWork)), nil},
		"no previous ID":           {renamedInventory("owner-a", now, yard("vpn", "")), renamedInventory("owner-a", now, yard("work", yardIDWork)), nil},
		"owner without IDs":        {previous, renamedInventory("owner-a", now, yard("work", "")), nil},
		"ID served by copied yard": {previous, renamedInventory("owner-a", now, yard("work", yardIDWork), yard("play", yardIDWork)), nil},
	} {
		if got := PlanYardAdoption([]string{"vpn", "vpn"}, test.previous, test.current); !slices.Equal(got, test.want) {
			t.Errorf("%s: renames = %v, want %v", name, got, test.want)
		}
	}
}

type fakeAliases struct{ home, path string }

func (aliases fakeAliases) Yards(string) ([]string, error) {
	content, err := os.ReadFile(aliases.path)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(content), "\n") {
		if value, ok := strings.CutPrefix(line, "OWNER_YARD_NAME="); ok {
			return []string{strings.Trim(value, "'")}, nil
		}
	}
	return nil, nil
}

func (aliases fakeAliases) Move(_, old, renamed string) ([]string, error) {
	return nil, MoveAliasYard(aliases.home, aliases.path, old, renamed)
}

func yardAdoptionFixture(t *testing.T, now time.Time) (Connections, fakeAliases) {
	t.Helper()
	trust := testSSHHostTrust(t, "owner.example")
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
	home := testkit.TempDir(t)
	alias := filepath.Join(home, "yards", "vpn-alias", "config.env")
	if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, alias, []byte("# note\nACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\nOWNER_YARD_NAME=vpn\n"), 0o640)
	return store, fakeAliases{home: home, path: alias}
}

func assertYardAdopted(t *testing.T, store Connections, aliases fakeAliases) {
	t.Helper()
	records, err := store.List()
	if err != nil || len(records) != 1 || records[0].Yards["work"].SSHHost != "yard-vpn" || len(records[0].Yards) != 1 {
		t.Fatalf("connection did not follow the rename: %#v, %v", records, err)
	}
	if _, err := os.Stat(filepath.Join(store.routingPath("owner-a"), "work", "projects", "state")); err != nil {
		t.Fatalf("routing state did not move: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(store.routingPath("owner-a"), "vpn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old routing survived: %v", err)
	}
	alias, err := os.ReadFile(aliases.path)
	if err != nil || string(alias) != "# note\nACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\nOWNER_YARD_NAME='work'\n" {
		t.Fatalf("alias = %q, %v", alias, err)
	}
	if info, err := os.Stat(aliases.path); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("alias mode changed: %v, %v", info, err)
	}
}

// An adoption interrupted at any write leaves the previous snapshot cached,
// so the next refresh repeats it and finishes; a third run changes nothing.
func TestYardRenameAdoptionRepeatsUntilDone(t *testing.T) {
	now := time.Now()
	current := Snapshot{FetchedAt: now.Add(time.Minute), Inventory: renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork})}
	for _, point := range []string{ownerIOConnectionWrite, ownerIORoutingRename} {
		store, aliases := yardAdoptionFixture(t, now)
		connection, _ := store.ListReadOnly()
		interrupted := store
		interrupted.failIO = func(boundary string) error {
			if boundary == point {
				return errors.New("interrupted")
			}
			return nil
		}
		if _, err := interrupted.AdoptYardRenames(connection[0], current, aliases); err == nil {
			t.Fatalf("%s: the interruption did not stop the adoption", point)
		}
		for range 2 {
			if conflicts, err := store.AdoptYardRenames(connection[0], current, aliases); err != nil || len(conflicts) != 0 {
				t.Fatalf("%s: adoption = %v, %v", point, conflicts, err)
			}
			assertYardAdopted(t, store, aliases)
		}
	}
}

// Controller state already under the new name wins; the old state stays and
// the conflict names it.
func TestYardRenameAdoptionLetsExistingStateWin(t *testing.T) {
	now := time.Now()
	store, aliases := yardAdoptionFixture(t, now)
	if err := os.MkdirAll(filepath.Join(store.routingPath("owner-a"), "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	connection, _ := store.ListReadOnly()
	current := Snapshot{FetchedAt: now, Inventory: renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork})}
	conflicts, err := store.AdoptYardRenames(connection[0], current, aliases)
	if err != nil || len(conflicts) != 1 || !strings.Contains(conflicts[0], "the routing state of work already exists") {
		t.Fatalf("conflicts = %v, %v", conflicts, err)
	}
	if _, err := os.Stat(filepath.Join(store.routingPath("owner-a"), "vpn", "projects", "state")); err != nil {
		t.Fatalf("conflict moved routing state: %v", err)
	}
}

type brokenAliases struct{}

func (brokenAliases) Yards(string) ([]string, error) { return nil, errors.New("malformed peer") }
func (brokenAliases) Move(string, string, string) ([]string, error) {
	return nil, errors.New("malformed peer")
}

// Registrations are read only for a rename: an unreadable one fails no
// refresh of an owner that renamed nothing, and fails the adoption of one
// that did, so the next refresh repeats it.
func TestYardRenameAdoptionReadsRegistrationsOnlyForARename(t *testing.T) {
	now := time.Now()
	store, _ := yardAdoptionFixture(t, now)
	connection, _ := store.ListReadOnly()
	unchanged := Snapshot{FetchedAt: now, Inventory: renamedInventory("owner-a", now, domain.OwnerYard{Name: "vpn", ID: yardIDWork})}
	if conflicts, err := store.AdoptYardRenames(connection[0], unchanged, brokenAliases{}); err != nil || len(conflicts) != 0 {
		t.Fatalf("refresh without a rename = %v, %v", conflicts, err)
	}
	renamed := Snapshot{FetchedAt: now, Inventory: renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork})}
	if _, err := store.AdoptYardRenames(connection[0], renamed, brokenAliases{}); err == nil {
		t.Fatal("an unreadable registration did not fail the adoption")
	}
}
