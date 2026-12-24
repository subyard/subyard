package yardrename

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

type fixture struct {
	home, data, operator string
	markers              map[string]string
	locked               bool
	// services names the yard each profile service runs under; "" is removed.
	services    map[string]string
	credentials map[string]string
	// network is the key of the yard in the host network policy.
	network string
}

const fixtureYardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := testkit.TempDir(t)
	f := &fixture{home: filepath.Join(root, "config"), data: filepath.Join(root, "data"), operator: filepath.Join(root, "operator"), markers: map[string]string{"subyard-vpn/yard-vpn": "vpn"},
		services: map[string]string{"github": "vpn"}, credentials: map[string]string{"cred-1": "vpn"}, network: "vpn"}
	for _, directory := range []string{filepath.Join(f.home, "yards", "vpn", "projects"), f.data} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, filepath.Join(f.home, "yards", "vpn", "config.env"), []byte("SSH_PORT=2223\nHOST_BASE=/srv/custom\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(f.home, "yards", "vpn", "projects", "state"), []byte("kept\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(f.data, "space-vpn.cache"), []byte("1\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(f.data, "space-vpn.cache.lock"), nil, 0o600)
	// The operator's SSH client includes the yard snippet among its own lines.
	if err := os.MkdirAll(filepath.Join(f.operator, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(f.operator, ".ssh", "subyard-vpn.config"), []byte("Host yard-vpn\n    Port 2223\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(f.operator, ".ssh", "config"), []byte("Include subyard.config\nInclude subyard-vpn.config\nHost other\n"), 0o600)
	// A fixed identity keeps every sweep run comparable; .sync is the owner's
	// existing configuration metadata directory.
	testkit.WriteFile(t, config.YardIdentityPath(f.home, "vpn"), []byte(`{"schema":1,"id":"`+fixtureYardID+`"}`+"\n"), 0o600)
	if err := os.MkdirAll(filepath.Join(f.home, ".sync"), 0o700); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) facts(renamed string) Facts {
	return Facts{ConfigHome: f.home, DataHome: f.data, OperatorHome: f.operator, Old: "vpn", New: renamed,
		Environment: map[string]string{
			"INCUS_PROJECT": "subyard-vpn", "YARD_INSTANCE_NAME": "yard-vpn", "SRV_VOLUME": "yard-srv-vpn",
			"HOST_BASE": "/srv/custom", "RESTRICTED_DISK_PATHS": "/srv/subyard-vpn", "SSH_HOST": "yard-vpn",
		},
		Project: "subyard-vpn", Instance: "yard-vpn", InstanceFound: true, InstanceMarker: f.markers["subyard-vpn/yard-vpn"],
		Profiles: []string{"github"}, Keyed: []KeyedStore{{Store: "network policy", Consequence: "key the network policy"},
			{Store: "exclusive credentials", Consequence: "assign cred-1 by ID"}}}
}

func (f *fixture) engine() Engine {
	return Engine{
		Markers: func(_ context.Context, project, instance, old, renamed string) error {
			key := project + "/" + instance
			switch f.markers[key] {
			case renamed:
			case old:
				f.markers[key] = renamed
			default:
				return errors.New("foreign marker")
			}
			return nil
		},
		LockAgent: func(context.Context) error { f.locked = true; return nil },
		RemoveProfiles: func(_ context.Context, yard string, profiles []string) error {
			for _, name := range profiles {
				if f.services[name] == yard {
					f.services[name] = ""
				}
			}
			return nil
		},
		ApplyProfiles: func(_ context.Context, yard string, profiles []string) error {
			for _, name := range profiles {
				f.services[name] = yard
			}
			return nil
		},
		Stores: []IDKeyedStore{f.networkStore(), f.credentialStore()},
	}
}

// Stores are keyed before the commit point, while only the old yard is
// registered, so a rollback keeps them valid.
func (f *fixture) beforeCommit(yard YardRef) error {
	if _, err := os.Stat(filepath.Join(f.home, "yards", yard.Name)); err != nil {
		return fmt.Errorf("store keyed after the commit point: %w", err)
	}
	if yard.ID != fixtureYardID {
		return fmt.Errorf("store keyed by %q", yard.ID)
	}
	return nil
}

func (f *fixture) networkStore() IDKeyedStore {
	return IDKeyedStore{Name: "network policy",
		Readiness: func(context.Context, YardRef) (StoreReadiness, error) { return StoreReadiness{}, nil },
		KeyByID: func(_ context.Context, yard YardRef) error {
			if err := f.beforeCommit(yard); err != nil {
				return err
			}
			switch f.network {
			case fixtureYardID:
			case yard.Name:
				f.network = fixtureYardID
			default:
				return errors.New("foreign network policy entry")
			}
			return nil
		}}
}

func (f *fixture) credentialStore() IDKeyedStore {
	return IDKeyedStore{Name: "exclusive credentials",
		Readiness: func(context.Context, YardRef) (StoreReadiness, error) { return StoreReadiness{}, nil },
		KeyByID: func(_ context.Context, yard YardRef) error {
			if err := f.beforeCommit(yard); err != nil {
				return err
			}
			for id, assigned := range f.credentials {
				if assigned == yard.Name {
					f.credentials[id] = yard.ID
				}
			}
			return nil
		}}
}

func TestRenamePinsNativeAddressesAndMovesTheYard(t *testing.T) {
	f := newFixture(t)
	before, _, _ := config.ReadYardIdentity(f.home, "vpn")
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Pins, ",") != "INCUS_PROJECT,YARD_INSTANCE_NAME,SRV_VOLUME,RESTRICTED_DISK_PATHS,SSH_HOST" {
		t.Fatalf("pins = %v; HOST_BASE is already explicit", plan.Pins)
	}
	if err := f.engine().Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	assertRenamed(t, f, before)
	if !f.locked {
		t.Fatal("SSH-agent grant was not locked")
	}
}

// The rename rewrites the registration in place: its mode stays.
func TestRenameKeepsTheRegistrationMode(t *testing.T) {
	f := newFixture(t)
	if err := os.Chmod(filepath.Join(f.home, "yards", "vpn", "config.env"), 0o640); err != nil {
		t.Fatal(err)
	}
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.engine().Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(f.home, "yards", "work", "config.env")); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("registration mode = %v, %v", info, err)
	}
}

func assertRenamed(t *testing.T, f *fixture, id string) {
	t.Helper()
	registration, err := os.ReadFile(filepath.Join(f.home, "yards", "work", "config.env"))
	if err != nil || !strings.Contains(string(registration), "INCUS_PROJECT='subyard-vpn'\n") || !strings.Contains(string(registration), "SSH_HOST='yard-vpn'\n") || strings.Contains(string(registration), "HOST_BASE=/srv/subyard") {
		t.Fatalf("registration = %q, %v", registration, err)
	}
	if identity, _, err := config.ReadYardIdentity(f.home, "work"); err != nil || identity != id {
		t.Fatalf("identity = %q, %v", identity, err)
	}
	if f.network != id {
		t.Fatalf("network policy names %q", f.network)
	}
	if _, err := os.Stat(filepath.Join(f.home, "yards", "work", "projects", "state")); err != nil {
		t.Fatalf("project state did not move: %v", err)
	}
	if snippet, err := os.ReadFile(filepath.Join(f.operator, ".ssh", "subyard-work.config")); err != nil || string(snippet) != "Host yard-vpn\n    Port 2223\n" {
		t.Fatalf("SSH snippet = %q, %v", snippet, err)
	}
	if include, err := os.ReadFile(filepath.Join(f.operator, ".ssh", "config")); err != nil || string(include) != "Include subyard-work.config\nInclude subyard.config\nHost other\n" {
		t.Fatalf("SSH config = %q, %v", include, err)
	}
	for _, path := range []string{filepath.Join(f.home, "yards", "vpn"), filepath.Join(f.data, "space-vpn.cache"),
		filepath.Join(f.operator, ".ssh", "subyard-vpn.config"), JournalPath(f.home)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived: %v", path, err)
		}
	}
	// A cache lock may be held open by a concurrent reader, so it stays.
	if _, err := os.Lstat(filepath.Join(f.data, "space-vpn.cache.lock")); err != nil {
		t.Fatalf("cache lock removed: %v", err)
	}
	if f.markers["subyard-vpn/yard-vpn"] != "work" {
		t.Fatalf("instance marker = %q", f.markers["subyard-vpn/yard-vpn"])
	}
	if f.services["github"] != "work" || f.credentials["cred-1"] != fixtureYardID {
		t.Fatalf("profile service under %q, credential assigned to %q", f.services["github"], f.credentials["cred-1"])
	}
}

func TestRenameRefusesEveryIndependentProblemInStableOrder(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{filepath.Join(f.home, "yards", "taken"), filepath.Join(f.home, "activation-pending", "v1", "vpn"), filepath.Join(f.home, "ownership", "legacy-continuations")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, filepath.Join(f.home, "activation-pending", "v1", "vpn", "owner.json"), []byte("{}"), 0o600)
	testkit.WriteFile(t, config.DeveloperIdentityMarkerPath(f.home, "vpn"), []byte("{}"), 0o600)
	testkit.WriteFile(t, filepath.Join(f.home, "ownership", "legacy-continuations", "vpn.json"), []byte("{}"), 0o600)
	facts := f.facts("taken")
	facts.InstanceMarker, facts.Unregistered = "other", true
	facts.Refusals = []error{errors.New("caller refusal")}
	_, err := Prepare(facts)
	// domain.CollectRefusals orders refusals by their text.
	want := []string{"caller refusal", "belongs to yard other", "already used by", "pending developer identity", "pending activation work", "legacy continuation record; run yard -Y vpn init first"}
	if err == nil {
		t.Fatal("rename was admitted")
	}
	message, last := err.Error(), -1
	for _, part := range want {
		index := strings.Index(message, part)
		if index < 0 || index < last {
			t.Fatalf("refusals %q: want %q in order %v", message, part, want)
		}
		last = index
	}
	for name, facts := range map[string]Facts{
		"default":   {ConfigHome: f.home, DataHome: f.data, OperatorHome: f.operator, Old: "default", New: "work"},
		"unknown":   {ConfigHome: f.home, DataHome: f.data, OperatorHome: f.operator, Old: "nope", New: "work"},
		"same name": {ConfigHome: f.home, DataHome: f.data, OperatorHome: f.operator, Old: "vpn", New: "vpn"},
	} {
		if _, err := Prepare(facts); err == nil {
			t.Errorf("%s: rename was admitted", name)
		}
	}
}

func TestRenameRefusesRemoteFlatAndSourceManagedYards(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(filepath.Join(f.home, "yards", "alias"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(f.home, "yards", "alias", "config.env"), []byte("ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(f.home, "yards", "flat.env"), []byte("SSH_PORT=2224\n"), 0o600)
	if err := os.MkdirAll(filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "synced"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "synced", "config.env"), []byte("SSH_PORT=2225\n"), 0o600)
	// A yard with settings in the Git source refuses whether or not it also
	// has a local registration, and the refusal is collected with the others.
	if err := os.MkdirAll(filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "vpn", "overrides"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "vpn", "overrides", "rules"), []byte("allow\n"), 0o600)
	const sourceHint = "settings in the synced Git configuration source; rename yards/%[1]s to yards/work in the source repository, run yard config sync, then run yard -Y %[1]s rename work"
	for old, want := range map[string]string{"alias": "remote alias", "flat": "flat registration",
		"synced": fmt.Sprintf(sourceHint, "synced"), "vpn": fmt.Sprintf(sourceHint, "vpn")} {
		facts := f.facts("work")
		facts.Old = old
		if _, err := Prepare(facts); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", old, err, want)
		}
	}
	facts := f.facts("work")
	facts.Refusals = []error{errors.New("independent refusal")}
	if _, err := Prepare(facts); err == nil || !strings.Contains(err.Error(), fmt.Sprintf(sourceHint, "vpn")) || !strings.Contains(err.Error(), "independent refusal") {
		t.Errorf("collected refusals = %v", err)
	}
}

// After the operator renamed the yard's directory in the Git source and synced
// it, the synced copy holds yards/work and no yards/vpn: the rename adopts it
// and renames everything else as usual. A yard defined only by the source
// has the empty registration config sync kept for it; an interrupted rename
// of it rolls back to that empty file or finishes.
func TestRenameAdoptsARenameAlreadyDoneInTheGitSource(t *testing.T) {
	for _, test := range []struct {
		name      string
		empty     bool
		interrupt int
	}{{"local registration", false, 0}, {"kept empty registration", true, 0},
		{"kept empty registration, interrupted before the commit", true, 3}, {"kept empty registration, interrupted after the commit", true, 7}} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			if test.empty {
				testkit.WriteFile(t, filepath.Join(f.home, "yards", "vpn", "config.env"), nil, 0o600)
			}
			synced := filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "work", "config.env")
			if err := os.MkdirAll(filepath.Dir(synced), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, synced, []byte("DEV_UID=2234\n"), 0o600)
			// Config sync leaves the emptied directory of the old name behind.
			if err := os.MkdirAll(filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "vpn"), 0o700); err != nil {
				t.Fatal(err)
			}
			// Config sync records the pending rename; the rename ends it.
			marker := config.PendingYardSourceRenamePath(f.home, "vpn")
			if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, marker, []byte("work\n"), 0o600)
			facts := f.facts("work")
			if test.empty {
				facts.Environment["HOST_BASE"] = DerivedNativeValue("HOST_BASE", "vpn")
			}
			plan, err := Prepare(facts)
			if err != nil {
				t.Fatal(err)
			}
			if !plan.SourceRenamed || !strings.Contains(strings.Join(plan.Consequences(), "\n"), "adopt the Git settings the source already renamed to yards/work") {
				t.Fatalf("plan = %+v", plan.Consequences())
			}
			engine := f.engine()
			if test.interrupt != 0 {
				engine.Interrupt, _ = failAt(test.interrupt)
				if err := engine.Apply(context.Background(), plan); err == nil {
					t.Fatal("the interrupted rename finished")
				}
				_, committed, err := f.engine().Recover(context.Background(), f.home)
				if err != nil {
					t.Fatal(err)
				}
				if !committed {
					if content, err := os.ReadFile(filepath.Join(f.home, "yards", "vpn", "config.env")); err != nil || len(content) != 0 {
						t.Fatalf("rolled back registration = %q, %v", content, err)
					}
					assertNoJournal(t, f.home)
					return
				}
			} else if err := engine.Apply(context.Background(), plan); err != nil {
				t.Fatal(err)
			}
			assertRenamed(t, f, "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b")
			if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("pending source rename record survived: %v", err)
			}
			if content, err := os.ReadFile(synced); err != nil || string(content) != "DEV_UID=2234\n" {
				t.Fatalf("synced settings = %q, %v", content, err)
			}
		})
	}
}

func TestRenameRefusesAStalePlan(t *testing.T) {
	f := newFixture(t)
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(f.home, "yards", "vpn", "config.env"), []byte("SSH_PORT=2299\n"), 0o600)
	if err := f.engine().Apply(context.Background(), plan); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("stale apply error = %v", err)
	}
	if _, pending, _ := Pending(f.home); pending {
		t.Fatal("stale apply left a journal")
	}
}

func TestRenameJournalCodecIsStrict(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(filepath.Dir(JournalPath(f.home)), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string]string{
		"unknown field": `{"schemaVersion":1,"extra":1}`,
		"invalid plan":  `{"schemaVersion":1,"configHome":"` + f.home + `"}`,
		"trailing":      `{} {}`,
	} {
		testkit.WriteFile(t, JournalPath(f.home), []byte(payload), 0o600)
		if _, _, err := Pending(f.home); err == nil {
			t.Errorf("%s: journal accepted", name)
		}
	}
}

func TestRenameRequiresEveryHookBeforeTheJournal(t *testing.T) {
	f := newFixture(t)
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	err = Engine{LockAgent: func(context.Context) error { return nil }}.Apply(context.Background(), plan)
	for _, want := range []string{"Incus marker writer", "network policy runtime", "profile service runtime", "exclusive credentials runtime"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing hooks error %v does not name %q", err, want)
		}
	}
	if _, pending, err := Pending(f.home); err != nil || pending {
		t.Fatalf("a refused apply published the journal: %v %v", pending, err)
	}
}

// The stores keyed by ID follow a yard only by its own ID: a yard without
// one, or with an ID another yard records, is refused with the repair.
func TestRenameRefusesAYardWithoutItsOwnStableID(t *testing.T) {
	f := newFixture(t)
	if err := os.Remove(config.YardIdentityPath(f.home, "vpn")); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(f.facts("work")); err == nil || !strings.Contains(err.Error(), "yard vpn has no stable yard ID yet; run yard -Y vpn init") {
		t.Fatalf("rename without an ID = %v", err)
	}
	g := newFixture(t)
	if err := os.MkdirAll(filepath.Join(g.home, "yards", "twin"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(g.home, "yards", "twin", "config.env"), []byte("SSH_PORT=2230\n"), 0o600)
	testkit.WriteFile(t, config.YardIdentityPath(g.home, "twin"), []byte(`{"schema":1,"id":"`+fixtureYardID+`"}`+"\n"), 0o600)
	if _, err := Prepare(g.facts("work")); err == nil || !strings.Contains(err.Error(), "shares its stable yard ID") {
		t.Fatalf("rename with a shared ID = %v", err)
	}
}
