package yardrename

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

type fixture struct {
	home, data, operator string
	markers              map[string]string
	locked               bool
	// services names the yard each profile service runs under; "" is removed.
	services    map[string]string
	credentials map[string]string
	// network names the yard the host network policy links.
	network string
}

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
	testkit.WriteFile(t, config.YardIdentityPath(f.home, "vpn"), []byte(`{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"}`+"\n"), 0o600)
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
		Profiles: []string{"github"}, Credentials: []string{"cred-1"}, Network: true}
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
		Network: func(_ context.Context, old, renamed string) error {
			switch f.network {
			case renamed:
			case old:
				f.network = renamed
			default:
				return errors.New("foreign network policy entry")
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
		MoveCredentials: func(_ context.Context, old, renamed string) error {
			for id, yard := range f.credentials {
				if yard == old {
					f.credentials[id] = renamed
				}
			}
			return nil
		},
	}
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
	assertRenamed(t, f, before.ID)
	if !f.locked {
		t.Fatal("SSH-agent grant was not locked")
	}
}

func assertRenamed(t *testing.T, f *fixture, id string) {
	t.Helper()
	registration, err := os.ReadFile(filepath.Join(f.home, "yards", "work", "config.env"))
	if err != nil || !strings.Contains(string(registration), "INCUS_PROJECT='subyard-vpn'\n") || !strings.Contains(string(registration), "SSH_HOST='yard-vpn'\n") || strings.Contains(string(registration), "HOST_BASE=/srv/subyard") {
		t.Fatalf("registration = %q, %v", registration, err)
	}
	identity, _, err := config.ReadYardIdentity(f.home, "work")
	if err != nil || identity == nil || identity.ID != id || strings.Join(identity.FormerNames, ",") != "vpn" {
		t.Fatalf("identity = %+v, %v", identity, err)
	}
	if f.network != "work" {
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
	if f.services["github"] != "work" || f.credentials["cred-1"] != "work" {
		t.Fatalf("profile service under %q, credential assigned to %q", f.services["github"], f.credentials["cred-1"])
	}
}

func TestRenameRefusesEveryIndependentProblemInStableOrder(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{filepath.Join(f.home, "yards", "taken"), filepath.Join(f.home, "activation-pending", "v1", "vpn")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, filepath.Join(f.home, "activation-pending", "v1", "vpn", "owner.json"), []byte("{}"), 0o600)
	testkit.WriteFile(t, config.DeveloperIdentityMarkerPath(f.home, "vpn"), []byte("{}"), 0o600)
	facts := f.facts("taken")
	facts.InstanceMarker = "other"
	facts.Refusals = []error{errors.New("caller refusal")}
	_, err := Prepare(facts)
	// domain.CollectRefusals orders refusals by their text.
	want := []string{"caller refusal", "belongs to yard other", "already used by", "pending developer identity", "pending activation work"}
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
		"id name":   {ConfigHome: f.home, DataHome: f.data, OperatorHome: f.operator, Old: "vpn", New: "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"},
		"same name": {ConfigHome: f.home, DataHome: f.data, OperatorHome: f.operator, Old: "vpn", New: "vpn"},
	} {
		if _, err := Prepare(facts); err == nil {
			t.Errorf("%s: rename was admitted", name)
		}
	}
}

func TestRenameRefusesRemoteFlatAndUnpreparedSourceYards(t *testing.T) {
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
	for old, want := range map[string]string{"alias": "remote alias", "flat": "flat registration", "synced": "source rename was not prepared"} {
		facts := f.facts("work")
		facts.Old = old
		if _, err := Prepare(facts); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", old, err, want)
		}
	}
	facts := f.facts("work")
	facts.Old, facts.SourceRefusal = "synced", errors.New("configuration source must be clean before a yard rename")
	if _, err := Prepare(facts); err == nil || !strings.Contains(err.Error(), "must be clean") {
		t.Errorf("source refusal = %v", err)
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

func TestRenameRecoversFromEveryInterruption(t *testing.T) {
	type state struct{ f *fixture }
	var id string
	interrupt.Sweep(t, interrupt.Case[state]{
		Setup: func(t *testing.T) state {
			f := newFixture(t)
			identity, _, _ := config.ReadYardIdentity(f.home, "vpn")
			id = identity.ID
			return state{f}
		},
		Run: func(t *testing.T, s state, in *interrupt.Injector) interrupt.Outcome {
			plan, err := Prepare(s.f.facts("work"))
			if err != nil {
				t.Fatal(err)
			}
			engine := s.f.engine()
			engine.failIO = in.Hook("rename")
			return interrupt.Outcome{Err: engine.Apply(context.Background(), plan)}
		},
		Resume: func(t *testing.T, s state) interrupt.Outcome {
			_, _, err := s.f.engine().Recover(context.Background(), s.f.home)
			return interrupt.Outcome{Err: err}
		},
		Signature: func(t *testing.T, s state) any {
			tree := interrupt.Tree(t, filepath.Dir(s.f.home), "operator/.ssh/.subyard-config.lock")
			tree["marker"] = s.f.markers["subyard-vpn/yard-vpn"]
			tree["service"] = s.f.services["github"]
			tree["credential"] = s.f.credentials["cred-1"]
			tree["network"] = s.f.network
			return tree
		},
		Completed: func(t *testing.T, s state, o interrupt.Outcome) {
			if o.Err != nil {
				t.Fatal(o.Err)
			}
			assertRenamed(t, s.f, id)
		},
		Interrupted: func(t *testing.T, _ state, p interrupt.Point, o interrupt.Outcome) {
			if !errors.Is(o.Err, interrupt.ErrInjected) {
				t.Fatalf("error = %v, want the injected failure at %s", o.Err, p)
			}
		},
		Resumed: func(t *testing.T, _ state, p interrupt.Point, o interrupt.Outcome) {
			if o.Err != nil {
				t.Fatalf("Recover after %s: %v", p, o.Err)
			}
		},
		// Moving yards/OLD to yards/NEW is the commit point.
		Committed: func(p interrupt.Point) bool { return p.Ordinal > 7 },
		MinPoints: 15,
		Require: []string{"journal-write", "registration-write", "identity-write", "ssh-include-add", "agent-lock", "profiles-remove", "commit",
			"markers", "network", "ssh-snippet", "ssh-include", "endpoints", "credentials", "profiles-apply", "removal", "journal-cleanup"},
	})
}

func TestRenameRequiresEveryHookBeforeTheJournal(t *testing.T) {
	f := newFixture(t)
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	err = Engine{LockAgent: func(context.Context) error { return nil }}.Apply(context.Background(), plan)
	for _, want := range []string{"Incus marker writer", "network policy runtime", "profile service runtime", "credential runtime"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing hooks error %v does not name %q", err, want)
		}
	}
	if _, pending, err := Pending(f.home); err != nil || pending {
		t.Fatalf("a refused apply published the journal: %v %v", pending, err)
	}
}
