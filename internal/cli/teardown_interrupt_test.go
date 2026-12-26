package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// teardownCase is one isolated yard whose physical removal steps can each be
// interrupted right before and right after their effect.
type teardownCase struct {
	fixture *cliFixture
	host    *yardnetworktest.Host
	service *yardnetwork.Service
	incus   projectIncus
	effects map[string]func() error
	command []string
}

func newTeardownCase(t *testing.T, command ...string) (*teardownCase, config.Loaded) {
	t.Helper()
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
	loaded, err := fixture.New(Options{Incus: lifecycleIncus(), NetworkPolicy: allowTestNetworkPolicy()}).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	yard := networkYard(loaded.Context)
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables",
		Networks: map[string]yardnetwork.Network{yard.Network: {Name: yard.Network, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
		Yards: []yardnetwork.ObservedYard{{Yard: yard, ProjectFound: true, ProfileFound: true, InstanceFound: true, InstanceInfo: ports.InstanceInfo{Status: "Stopped"},
			ProjectConfig: map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{
				"eth0": {"type": "nic", "network": yard.Network}, "root": {"type": "disk", "path": "/", "pool": "default"}}}}})
	service := yardnetworktest.Service(yardnetwork.IDKeyedHost{Host: host, IDs: func() (map[string]string, error) { return map[string]string{}, nil }})
	isolation := true
	change, err := service.Prepare(t.Context(), []yardnetwork.Yard{yard}, yardnetwork.Change{Isolation: &isolation})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(t.Context(), change); err != nil {
		t.Fatal(err)
	}
	base := lifecycleIncus()
	// Another installation's instance keeps the shared bridge.
	base.Instances = map[string]ports.InstanceInfo{"other/neighbor": {Name: "neighbor", Project: "other"}}
	base.Reconcile.HostNetworkFound = true
	test := &teardownCase{fixture: fixture, host: host, service: &service, command: command,
		incus: projectIncus{isolatedYardIncus: &isolatedYardIncus{Incus: base, host: host, volume: strings.Repeat("a", 64)}}}
	test.effects = map[string]func() error{"apply": func() error {
		observed := &host.Snapshot.Yards[0]
		observed.InstanceFound, observed.ProjectFound, observed.ProfileFound, test.incus.volume = false, false, false, ""
		observed.ProjectConfig, observed.ProfileDevices = nil, nil
		return os.RemoveAll(loaded.Context.Paths.StateDir)
	}}
	return test, loaded
}

func (test *teardownCase) run(in *interrupt.Injector) interrupt.Outcome {
	runner := runnerFunc(func(request domain.AdapterRequest) error {
		if request.Action == "converge-egress" {
			return nil // its failure is only a warning
		}
		if err := in.Hit("before", request.Action); err != nil {
			return err
		}
		if effect := test.effects[request.Action]; effect != nil {
			if err := effect(); err != nil {
				return err
			}
		}
		return in.Hit("after", request.Action)
	})
	result := test.fixture.Run(Options{AdapterRunner: runner, Incus: test.incus, NetworkPolicy: test.service,
		ObserveCoreProducers: func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error) {
			return nil, nil
		}}, append(test.command, "--yes")...)
	return interrupt.Outcome{Code: result.Code, Output: result.Stdout + result.Stderr}
}

func (test *teardownCase) sweep(t *testing.T, sweep interrupt.Case[*teardownCase]) {
	t.Helper()
	sweep.Run = func(_ *testing.T, test *teardownCase, in *interrupt.Injector) interrupt.Outcome { return test.run(in) }
	sweep.Resumed = func(t *testing.T, _ *teardownCase, p interrupt.Point, o interrupt.Outcome) {
		if o.Code != 0 {
			t.Fatalf("%s: %+v", p, o)
		}
	}
	interrupt.Sweep(t, sweep)
}

// A selected-yard teardown keeps no journal: the same command finishes it after
// an interruption, and the network policy of a project that still exists stays closed.
func TestTeardownFinishesAfterEveryInterruption(t *testing.T) {
	(&teardownCase{}).sweep(t, interrupt.Case[*teardownCase]{
		Setup: func(t *testing.T) *teardownCase {
			test, loaded := newTeardownCase(t, "teardown")
			test.fixture.Write(filepath.Join(loaded.Context.Paths.StateDir, "sample.json"), "{}")
			return test
		},
		Signature: func(t *testing.T, test *teardownCase) any { return test.signature(t) },
		Completed: func(t *testing.T, test *teardownCase, o interrupt.Outcome) {
			if o.Code != 0 || test.host.Snapshot.Yards[0].ProjectFound || len(test.host.Stored.Policy.Bindings) != 0 {
				t.Fatalf("%+v: %+v", test.host, o)
			}
		},
		Interrupted: func(t *testing.T, test *teardownCase, p interrupt.Point, o interrupt.Outcome) {
			if o.Code != 1 || len(test.host.Stored.Policy.Bindings) != 1 {
				t.Fatalf("%s: bindings=%v: %+v", p, test.host.Stored.Policy.Bindings, o)
			}
		},
		MinPoints: 2,
	})
}

// A full uninstall killed around any physical step resumes from its saved plan:
// services stop before the yards go, and files go only after them.
func TestFullTeardownResumesAroundEveryPhysicalStep(t *testing.T) {
	(&teardownCase{}).sweep(t, interrupt.Case[*teardownCase]{
		Setup: newFullTeardownCase,
		Resume: func(_ *testing.T, test *teardownCase) interrupt.Outcome {
			if _, err := os.Lstat(test.fixture.DataHome + ".uninstall"); errors.Is(err, os.ErrNotExist) {
				return interrupt.Outcome{} // finished: nothing is left to resume
			}
			return test.run(&interrupt.Injector{})
		},
		Signature: func(t *testing.T, test *teardownCase) any { return test.signature(t) },
		Completed: func(t *testing.T, test *teardownCase, o interrupt.Outcome) {
			_, store := os.Lstat(test.fixture.DataHome + ".uninstall")
			epoch, err := uninstall.ReadOwnerEpoch(test.fixture.DataHome)
			if o.Code != 0 || !errors.Is(store, os.ErrNotExist) || err != nil || epoch != 3 || len(test.host.Stored.Policy.Bindings) != 0 {
				t.Fatalf("epoch=%d store=%v: %+v", epoch, store, o)
			}
		},
		Interrupted: func(t *testing.T, test *teardownCase, p interrupt.Point, o interrupt.Outcome) {
			exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }
			service, yard, files := exists(filepath.Join(test.fixture.Root, "unit.service")), test.host.Snapshot.Yards[0].ProjectFound, exists(filepath.Join(test.fixture.DataHome, "state"))
			if o.Code != 1 || !strings.Contains(o.Output, "yard _uninstall-resume ") || !exists(test.fixture.DataHome+".uninstall/plan.json") || service && !yard || yard && !files {
				t.Fatalf("%s: service=%t yard=%t files=%t: %+v", p, service, yard, files, o)
			}
			saved, _, err := (uninstall.RecoveryStore{Directory: test.fixture.DataHome + ".uninstall", UID: uint32(os.Getuid())}).Read()
			if err != nil || (saved.Stage == uninstall.RecoveryYardsRemoved) != (p.Name == "remove-files") {
				t.Fatalf("%s: saved stage %q: %v", p, saved.Stage, err)
			}
		},
		MinPoints: 12,
		Require:   []string{"check-sessions", "check-profiles", "stop-services", "apply", "remove-shared", "remove-files"},
	})
}

// newFullTeardownCase saves the approved plan of a full uninstall that has not
// yet changed anything.
func newFullTeardownCase(t *testing.T) *teardownCase {
	test, loaded := newTeardownCase(t, "teardown", "--full")
	store, plan := interruptedFullUninstall(t, test.fixture, yardstate.BootID(), false)
	unit := test.fixture.Write("unit.service", "unit\n")
	artifact, err := uninstall.CaptureArtifact(unit)
	if err != nil {
		t.Fatal(err)
	}
	approved := &fullTeardown{full: true, Assessed: true}
	if err := test.fixture.New(Options{Incus: test.incus, NetworkPolicy: test.service}).observeTeardownYard(t.Context(), loaded, approved, false); err != nil {
		t.Fatal(err)
	}
	plan.Stage, plan.Yards = uninstall.RecoveryPrepared, approved.Yards
	plan.Services = []uninstall.RecoveryService{{Scope: "system", Units: []string{"unit.service"}, Artifacts: []ports.TeardownArtifact{artifact}}}
	plan.Shared = []ports.TeardownResource{{Kind: "pool", Name: "default", Binding: strings.Repeat("0", 64)}}
	plan.ProfileChecks = []uninstall.RecoveryProfileCheck{{Profile: "sample", Hook: "check"}}
	plan.BindInstances()
	_, binding, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(plan, &binding); err != nil {
		t.Fatal(err)
	}
	removed := func(path string) func() error {
		return func() error {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}
	}
	test.effects["stop-services"], test.effects["remove-files"] = removed(unit), removed(plan.Trees[0].Path)
	return test
}

func (test *teardownCase) signature(t *testing.T) map[string]string {
	signature := interrupt.Tree(t, test.fixture.Root, "config")
	epoch, err := uninstall.ReadOwnerEpoch(test.fixture.DataHome)
	signature["host"] = fmt.Sprint(epoch, err, test.host.Snapshot.Yards[0].ProjectFound, test.host.Stored.Policy.Bindings)
	return signature
}
