package ownerinventory

import (
	"context"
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

// The stored ID is a hint, never a claim on a name: every case resolves.
func TestPlanYardAdoptionLetsTheNameWinUnlessTheIDProvesARename(t *testing.T) {
	now := time.Now()
	reused := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}}, domain.OwnerYard{Name: "vpn", ID: yardIDOther})
	route := func(id string) Connection {
		return Connection{HostID: "owner-a", Yards: map[string]YardRoute{"vpn": {SSHHost: "yard-vpn", ID: id}}}
	}
	// The yard with the route's ID lists the name: the route follows it.
	if plan := PlanYardAdoption(route(yardIDWork), []string{"vpn"}, nil, reused); len(plan.Conflicts) != 0 || len(plan.Renames) != 1 || plan.Renames[0].New != "work" {
		t.Fatalf("renamed yard with a reused name: %+v", plan)
	}
	// A route without an ID keeps the name and learns the yard under it.
	if plan := PlanYardAdoption(route(""), []string{"vpn"}, nil, reused); len(plan.Conflicts) != 0 || len(plan.Renames) != 0 || plan.Learned["vpn"] != yardIDOther {
		t.Fatalf("route without an ID: %+v", plan)
	}
	// A yard recreated under the name with a new ID: the route re-learns it.
	recreated := renamedInventory("owner-a", now, domain.OwnerYard{Name: "vpn", ID: yardIDOther})
	if plan := PlanYardAdoption(route(yardIDWork), []string{"vpn"}, nil, recreated); len(plan.Conflicts) != 0 || len(plan.Renames) != 0 || plan.Learned["vpn"] != yardIDOther {
		t.Fatalf("recreated yard: %+v", plan)
	}
	// The ID now belongs to an unrelated yard that never had the name.
	moved := renamedInventory("owner-a", now, domain.OwnerYard{Name: "vpn", ID: yardIDOther}, domain.OwnerYard{Name: "work", ID: yardIDWork})
	if plan := PlanYardAdoption(route(yardIDWork), []string{"vpn"}, nil, moved); len(plan.Conflicts) != 0 || len(plan.Renames) != 0 || plan.Learned["vpn"] != yardIDOther {
		t.Fatalf("ID without the former name: %+v", plan)
	}
	// A yard served without an ID changes nothing.
	unidentified := renamedInventory("owner-a", now, domain.OwnerYard{Name: "vpn"})
	if plan := PlanYardAdoption(route(yardIDWork), []string{"vpn"}, nil, unidentified); len(plan.Conflicts) != 0 || len(plan.Renames) != 0 || len(plan.Learned) != 0 {
		t.Fatalf("yard without an ID: %+v", plan)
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

// Yards reads the alias file, so a rewritten alias names its new yard.
func (aliases fakeAliases) Yards(string) ([]string, error) {
	content, err := os.ReadFile(aliases.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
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
func (aliases fakeAliases) Rewrites(_ string, renames []YardRename) ([]AliasRewrite, error) {
	return []AliasRewrite{{Path: aliases.path, Old: "vpn", New: renames[0].New}}, nil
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
	if err != nil || !strings.Contains(string(alias), "OWNER_YARD_NAME='work'\n") || !strings.HasPrefix(string(alias), "ACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\n") {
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
	// The renamed yard's new name already has controller routing state.
	if err := os.MkdirAll(filepath.Join(store.routingPath("owner-a"), "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	inventory := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})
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

// An adoption re-applies only the alias's OWNER_YARD_NAME: an edit made since
// planning stays, and an alias removed or pointed elsewhere is done.
func TestYardRenameAdoptionReappliesOnlyTheAliasAssignment(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	for name, edit := range map[string]func(path string){
		"edited": func(path string) {
			testkit.WriteFile(t, path, []byte("# note\nACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\nOWNER_YARD_NAME=vpn\n"), 0o600)
		},
		"removed": func(path string) { _ = os.Remove(path) },
		"retargeted": func(path string) {
			testkit.WriteFile(t, path, []byte("ACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\nOWNER_YARD_NAME=play\n"), 0o600)
		},
	} {
		store, aliases := yardAdoptionFixture(t, trust, now)
		edit(aliases.path)
		journal := yardAdoptionJournal{Aliases: []AliasRewrite{{Path: aliases.path, Old: "vpn", New: "work"}}}
		if err := store.applyAliasRewrite(journal.Aliases[0]); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		content, err := os.ReadFile(aliases.path)
		switch name {
		case "edited":
			if err != nil || !strings.HasPrefix(string(content), "# note\n") || !strings.Contains(string(content), "OWNER_YARD_NAME='work'") {
				t.Fatalf("edited alias = %q, %v", content, err)
			}
		case "removed":
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("removed alias came back: %q", content)
			}
		case "retargeted":
			if err != nil || !strings.Contains(string(content), "OWNER_YARD_NAME=play\n") {
				t.Fatalf("retargeted alias = %q, %v", content, err)
			}
		}
	}
}

// Refresh records the conflicts it decided; yard check reports exactly those,
// and the next refresh that resolves them clears them.
func TestRefreshRecordsItsAdoptionConflicts(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	store, aliases := yardAdoptionFixture(t, trust, now)
	if err := os.MkdirAll(filepath.Join(store.routingPath("owner-a"), "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	connection, _ := store.ListReadOnly()
	inventory := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})
	refresh := func() {
		t.Helper()
		client := Client{Transport: &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}, verifiedFingerprint: trust.Fingerprint}
		if _, err := RefreshConnectionWithAliases(context.Background(), client, store, connection[0], now, aliases); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	if problems, _ := store.YardAdoptionProblems(); !strings.Contains(problems["owner-a"], "already has controller state") {
		t.Fatalf("problems = %v", problems)
	}
	if err := os.Remove(filepath.Join(store.routingPath("owner-a"), "work")); err != nil {
		t.Fatal(err)
	}
	refresh()
	if problems, _ := store.YardAdoptionProblems(); len(problems) != 0 {
		t.Fatalf("resolved conflict survived: %v", problems)
	}
	assertYardAdopted(t, store, aliases)
}

// After a configuration reset and init the owner serves the yard under its
// known name with a new ID: the controller keeps its state under the name and
// re-learns the ID, with no conflict.
func TestRefreshRelearnsTheIDOfAYardRecreatedUnderItsName(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	store, aliases := yardAdoptionFixture(t, trust, now)
	connection, _ := store.ListReadOnly()
	route := connection[0].Yards["vpn"]
	route.ID = yardIDWork
	connection[0].Yards["vpn"] = route
	if err := store.Write(connection[0]); err != nil {
		t.Fatal(err)
	}
	inventory := renamedInventory("owner-a", now, domain.OwnerYard{Name: "vpn", ID: yardIDOther})
	client := Client{Transport: &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}, verifiedFingerprint: trust.Fingerprint}
	if _, err := RefreshConnectionWithAliases(context.Background(), client, store, connection[0], now, aliases); err != nil {
		t.Fatal(err)
	}
	records, err := store.List()
	if err != nil || len(records) != 1 || records[0].Yards["vpn"].ID != yardIDOther {
		t.Fatalf("route did not re-learn the ID: %#v, %v", records, err)
	}
	if problems, err := store.YardAdoptionProblems(); err != nil || len(problems) != 0 {
		t.Fatalf("recreated yard reported a conflict: %v, %v", problems, err)
	}
	if _, err := os.Stat(filepath.Join(store.routingPath("owner-a"), "vpn", "projects", "state")); err != nil {
		t.Fatalf("controller state moved: %v", err)
	}
}

// The owner reset yard work and then renamed vpn onto that name: the state
// under work belonged to the reset yard, so vpn's live state replaces it
// instead of staying a conflict forever.
func TestRefreshMergesStateOfAYardRenamedOntoAResetName(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	store, aliases := yardAdoptionFixture(t, trust, now)
	connection, _ := store.ListReadOnly()
	connection[0].Yards["vpn"] = YardRoute{SSHHost: "yard-vpn", ID: yardIDWork}
	connection[0].Yards["work"] = YardRoute{SSHHost: "yard-work", ID: yardIDOther}
	if err := store.Write(connection[0]); err != nil {
		t.Fatal(err)
	}
	workState := filepath.Join(store.routingPath("owner-a"), "work", "projects")
	if err := os.MkdirAll(workState, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(workState, "state"), []byte("work\n"), 0o600)
	inventory := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})
	for range 2 {
		connection, _ = store.ListReadOnly()
		client := Client{Transport: &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}, verifiedFingerprint: trust.Fingerprint}
		if _, err := RefreshConnectionWithAliases(context.Background(), client, store, connection[0], now, aliases); err != nil {
			t.Fatal(err)
		}
		if problems, err := store.YardAdoptionProblems(); err != nil || len(problems) != 0 {
			t.Fatalf("merge left a conflict: %v, %v", problems, err)
		}
	}
	records, err := store.List()
	if err != nil || len(records) != 1 || records[0].Yards["work"].ID != yardIDWork || records[0].Yards["work"].SSHHost != "yard-vpn" {
		t.Fatalf("routes = %#v, %v", records, err)
	}
	if _, stale := records[0].Yards["vpn"]; stale {
		t.Fatal("obsolete route survived")
	}
	if _, err := os.Lstat(filepath.Join(store.routingPath("owner-a"), "vpn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("routing state stayed under the old name: %v", err)
	}
	// The live yard's state (fixture "kept") replaced the reset yard's.
	if got, err := os.ReadFile(filepath.Join(workState, "state")); err != nil || string(got) != "kept\n" {
		t.Fatalf("state under the new name = %q, %v", got, err)
	}
	if alias, err := os.ReadFile(aliases.path); err != nil || !strings.Contains(string(alias), "OWNER_YARD_NAME='work'") {
		t.Fatalf("alias = %q, %v", alias, err)
	}
}

func TestYardRenameMergeRecoversFromEveryDurableIOBoundary(t *testing.T) {
	now, trust := time.Now(), testSSHHostTrust(t, "owner.example")
	ownerSweep(t, 6, []string{"owner-a"}, func(t *testing.T) (Connections, func(Connections) error) {
		store, aliases := yardAdoptionFixture(t, trust, now)
		connection, _ := store.ListReadOnly()
		connection[0].Yards["vpn"] = YardRoute{SSHHost: "yard-vpn", ID: yardIDWork}
		connection[0].Yards["work"] = YardRoute{SSHHost: "yard-work", ID: yardIDOther}
		if err := store.Write(connection[0]); err != nil {
			t.Fatal(err)
		}
		reset := filepath.Join(store.routingPath("owner-a"), "work", "projects")
		if err := os.MkdirAll(reset, 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(reset, "state"), []byte("reset\n"), 0o600)
		snapshot := Snapshot{FetchedAt: now.Add(time.Minute), Inventory: renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})}
		connection, _ = store.ListReadOnly()
		return store, func(store Connections) error {
			_, err := store.AdoptYardRenames(connection[0], snapshot, aliases)
			return err
		}
	}, func(t *testing.T, store Connections) {
		if got, err := os.ReadFile(filepath.Join(store.routingPath("owner-a"), "work", "projects", "state")); err != nil || string(got) != "kept\n" {
			t.Fatalf("merged state = %q, %v", got, err)
		}
		if _, err := os.Lstat(filepath.Join(store.routingPath("owner-a"), "vpn")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old routing survived: %v", err)
		}
	}, ownerIOJournalWrite, ownerIOConnectionWrite, ownerIORoutingRename, ownerIOCacheWrite, ownerIODirectorySync, ownerIOJournalCleanup)
}

// A route that learned the yard's ID in an earlier refresh may hold newer
// state than the old name's: the merge refuses rather than replace it.
func TestYardRenameMergeNeedsTheIDLearnedInTheSameRefresh(t *testing.T) {
	now := time.Now()
	inventory := renamedInventory("owner-a", now, domain.OwnerYard{Name: "work", ID: yardIDWork, FormerNames: []string{"vpn"}})
	route := func(workID string) Connection {
		return Connection{HostID: "owner-a", Yards: map[string]YardRoute{"vpn": {SSHHost: "yard-vpn", ID: yardIDWork}, "work": {SSHHost: "yard-work", ID: workID}}}
	}
	if plan := PlanYardAdoption(route(yardIDOther), []string{"vpn", "work"}, nil, inventory); len(plan.Renames) != 1 || !plan.Renames[0].Merge || len(plan.Conflicts) != 0 {
		t.Fatalf("same-refresh learning: %+v", plan)
	}
	if plan := PlanYardAdoption(route(yardIDWork), []string{"vpn", "work"}, nil, inventory); len(plan.Renames) != 0 || len(plan.Conflicts) != 1 {
		t.Fatalf("earlier learning: %+v", plan)
	}
}
