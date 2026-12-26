package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// leftoverIncus can fail only one of the reads that prove an instance gone.
type leftoverIncus struct {
	*testkit.Incus
	stateErr, listErr error
	// checkStorage sees the pool, volume and network of every state read.
	checkStorage func(pool, volume, network string)
}

// requireStorage refuses a state read of other storage or another network
// than the yard's.
func (incus *leftoverIncus) requireStorage(t *testing.T, loaded config.Loaded) {
	t.Helper()
	want := [3]string{loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], loaded.Context.IncusBridge}
	if slices.Contains(want[:2], want[2]) {
		t.Fatalf("fixture cannot tell the targets apart: %q", want)
	}
	incus.checkStorage = func(pool, volume, network string) {
		if got := [3]string{pool, volume, network}; got != want {
			t.Errorf("state read of %q, want %q", got, want)
		}
	}
}

func (incus *leftoverIncus) ReconcileState(ctx context.Context, project, instance, pool, volume, network string) (ports.ReconcileState, error) {
	if incus.checkStorage != nil {
		incus.checkStorage(pool, volume, network)
	}
	if incus.stateErr != nil {
		return ports.ReconcileState{}, incus.stateErr
	}
	return incus.Incus.ReconcileState(ctx, project, instance, pool, volume, network)
}

func (incus *leftoverIncus) ListInstances(ctx context.Context) ([]ports.InstanceInfo, error) {
	if incus.listErr != nil {
		return nil, incus.listErr
	}
	return incus.Incus.ListInstances(ctx)
}

// leftoverPlatform creates the instance as the init instance stage does.
type leftoverPlatform struct {
	*initPlatformFixture
	create func()
}

func (platform *leftoverPlatform) ApplyStage(ctx context.Context, id ports.ReconcileStageID) error {
	if id == ports.ReconcileStageInstance {
		platform.create()
	}
	return platform.initPlatformFixture.ApplyStage(ctx, id)
}

type leftoverFixture struct {
	program   *CLI
	incus     *leftoverIncus
	runner    *testkit.ScriptedAdapter
	selection *profiles.ServiceSelection
	record    string
	route     string
}

const leftoverKey = "subyard/yard"

// newLeftoverFixture registers a service, then removes its instance and keeps
// the project. In state "recreated" init has created another instance.
func newLeftoverFixture(t *testing.T, state string) *leftoverFixture {
	t.Helper()
	fixture := newFixture(t, withWorkingDir(""))
	native := lifecycleIncus()
	result := &leftoverFixture{incus: &leftoverIncus{Incus: native}}
	result.runner = &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Apply: func(request domain.AdapterRequest) {
		delete(native.Instances, leftoverKey)
		native.Reconcile.InstanceFound, native.Reconcile.Instance = false, ports.InstanceInfo{}
		if request.Context["SUBYARD_TEARDOWN_KEEP_DATA"] != "1" {
			native.Reconcile = ports.ReconcileState{}
		}
	}}}}
	platform := &leftoverPlatform{initPlatformFixture: newInitPlatformFixture()}
	platform.converged[ports.ReconcileStageInstance] = state == "recreated"
	result.program = fixture.New(Options{Incus: result.incus, InitPlatform: platform, AdapterRunner: result.runner, NetworkPolicy: allowTestNetworkPolicy()})
	result.selection = infrastructureFixture(t, result.program, native, "fixture-service")
	result.record = filepath.Join(result.selection.Registry.Root, "fixture-service/default.json")
	result.route = filepath.Join(result.selection.Publication, "fixture-service/default.json")
	platform.create = func() { result.create("replacement-uuid") }
	platform.create()
	if state == "instance-gone" {
		native.Reconcile.ProfileFound = true
		result.removeInstance()
	}
	return result
}

func (fixture *leftoverFixture) create(uuid string) {
	instance := fixture.incus.Reconcile.Instance
	if instance.Config == nil {
		instance = ports.InstanceInfo{Name: "yard", Project: "subyard", Status: "Stopped", Config: map[string]string{"user.subyard.managed": "true", "user.subyard.name": "default"}}
	}
	instance.Config = maps.Clone(instance.Config)
	instance.Config["volatile.uuid"] = uuid
	fixture.incus.Reconcile.InstanceFound, fixture.incus.Reconcile.Instance = true, instance
	fixture.incus.Instances[leftoverKey] = instance
}

func (fixture *leftoverFixture) removeInstance() {
	delete(fixture.incus.Instances, leftoverKey)
	fixture.incus.Reconcile.InstanceFound, fixture.incus.Reconcile.Instance = false, ports.InstanceInfo{}
}

// run executes one public command; between runs after its confirmation.
func (fixture *leftoverFixture) run(t *testing.T, arguments []string, between func()) (domain.OperationPlan, error) {
	t.Helper()
	ctx := t.Context()
	loaded, err := fixture.program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	fixture.incus.requireStorage(t, loaded)
	definition := command.Definition{Name: "service", Family: command.FamilyService, Remote: command.RemoteForward, Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
	if arguments[0] != "service" {
		definition, _ = fixture.program.manifest.Lookup(arguments[0])
	}
	prepared, err := admitPreparedFixture(fixture.program).prepareCommand(ctx, prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments[1:], ExplicitYard: true})
	if err != nil {
		return domain.OperationPlan{}, err
	}
	defer prepared.Close()
	orchestrator := fixture.program.operationOrchestrator(prepared.Plan.OperationID, prepared.Loaded, nil, &definition)
	if _, err := prepared.Confirm(ctx, orchestrator, true); err != nil {
		return prepared.Plan, err
	}
	if between != nil {
		between()
	}
	_, err = prepared.Execute(ctx, orchestrator, io.Discard)
	return prepared.Plan, err
}

var leftoverCommands = map[string][]string{
	"teardown":  {"teardown"},
	"keep-data": {"teardown", "--keep-data"},
	"remove":    {"service", "remove", "fixture-service"},
	"install":   {"service", "install", "fixture-service", "--yard", "default"},
}

// A teardown that removed the instance and then failed leaves the service
// registration. Ordinary commands finish that cleanup.
func TestLeftoverServiceRegistrationIsRetired(t *testing.T) {
	for _, state := range []string{"instance-gone", "recreated"} {
		for name, arguments := range leftoverCommands {
			for _, interrupted := range []bool{false, true} {
				label := state + "/" + name
				if interrupted {
					label += "/route-already-removed"
				}
				t.Run(label, func(t *testing.T) {
					fixture := newLeftoverFixture(t, state)
					if interrupted {
						if err := os.Remove(fixture.route); err != nil {
							t.Fatal(err)
						}
					}
					plan, err := fixture.run(t, arguments, nil)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.ContainsFunc(plan.Steps, func(step domain.OperationStep) bool {
						return strings.Contains(step.Target+step.Observed, fixture.selection.Record.Generation) && strings.Contains(step.Observed, "recorded instance is gone")
					}) {
						t.Fatalf("plan does not name the leftover registration: %+v", plan.Steps)
					}
					if name == "install" {
						record, err := fixture.selection.Registry.Resolve(fixture.selection.Record.Owner, "fixture-service", "default")
						if err != nil || record.UUID != "replacement-uuid" || record.Generation == fixture.selection.Record.Generation {
							t.Fatalf("installed registration = %+v, %v", record.Public, err)
						}
						if err := fixture.selection.Registry.Published(record, fixture.selection.Publication); err != nil {
							t.Fatal(err)
						}
						return
					}
					for _, path := range []string{fixture.record, fixture.route} {
						if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("%s left: %v", path, err)
						}
					}
					// Removing only the registration keeps the replacement runtime.
					if name == "remove" && (len(fixture.runner.Requests) != 0 || fixture.incus.Reconcile.InstanceFound != (state == "recreated")) {
						t.Fatal("service remove changed the yard")
					}
				})
			}
		}
	}
}

func TestLeftoverServiceRegistrationNeedsProof(t *testing.T) {
	unavailable := errors.New("incus unavailable")
	for _, test := range []struct {
		name   string
		state  string
		change func(*leftoverFixture)
	}{
		{"unreachable", "instance-gone", func(f *leftoverFixture) { f.incus.Err = unavailable }},
		{"unreadable state", "instance-gone", func(f *leftoverFixture) { f.incus.stateErr = unavailable }},
		{"unreadable list", "instance-gone", func(f *leftoverFixture) { f.incus.listErr = unavailable }},
		{"missing UUID", "recreated", func(f *leftoverFixture) { f.create("") }},
		{"foreign project", "instance-gone", func(f *leftoverFixture) {
			f.incus.Reconcile.ProjectConfig["user.subyard.data_home"] = "/foreign"
		}},
		{"unproven instance with the recorded UUID", "recreated", func(f *leftoverFixture) {
			f.create(f.selection.Record.UUID)
			delete(f.incus.Reconcile.Instance.Config, "user.subyard.managed")
		}},
		{"recorded UUID under another name", "instance-gone", func(f *leftoverFixture) {
			f.incus.Instances["other/renamed"] = ports.InstanceInfo{Name: "renamed", Project: "other", Config: map[string]string{"volatile.uuid": f.selection.Record.UUID}}
		}},
	} {
		for name, arguments := range leftoverCommands {
			for _, late := range []bool{false, true} {
				label := test.name + "/" + name
				if late {
					label += "/after-confirmation"
				}
				t.Run(label, func(t *testing.T) {
					fixture := newLeftoverFixture(t, test.state)
					between := func() { test.change(fixture) }
					if !late {
						between()
						between = nil
					}
					if _, err := fixture.run(t, arguments, between); err == nil {
						t.Fatal("unproven registration was retired")
					}
					fixture.requireRecord(t, fixture.selection.Record)
				})
			}
		}
	}
}

func TestLeftoverServiceRegistrationOfAnotherOwnerIsKept(t *testing.T) {
	for _, change := range []func(*ownerservice.Registration){
		func(record *ownerservice.Registration) { record.Owner = "another-owner" },
		func(record *ownerservice.Registration) { record.Yard = "another-yard" },
	} {
		for name, arguments := range leftoverCommands {
			t.Run(name, func(t *testing.T) {
				fixture := newLeftoverFixture(t, "recreated")
				record := fixture.selection.Record
				change(&record)
				for path, value := range map[string]any{fixture.record: record, fixture.route: record.Public} {
					payload, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					mode := os.FileMode(0o600)
					if path == fixture.route {
						mode = 0o644
					}
					testkit.WriteFile(t, path, payload, mode)
				}
				_, err := fixture.run(t, arguments, nil)
				if err == nil && arguments[0] == "service" {
					t.Fatal("service command accepted another registration")
				}
				fixture.requireRecord(t, record)
			})
		}
	}
}

// The proof reads the recorded project on this host, so it holds only for a
// local yard whose native target is still the recorded one.
func TestLeftoverServiceRegistrationNeedsTheRecordedTarget(t *testing.T) {
	for _, test := range []struct {
		name   string
		gone   bool
		change func(*config.Loaded)
	}{
		{"recorded target", true, func(*config.Loaded) {}},
		{"remote yard", false, func(loaded *config.Loaded) { loaded.Context.AccessKind = domain.AccessRemote }},
		{"other project", false, func(loaded *config.Loaded) { loaded.Context.IncusProject = "other" }},
		{"other instance", false, func(loaded *config.Loaded) { loaded.Context.YardInstanceName = "other" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newLeftoverFixture(t, "instance-gone")
			loaded, err := fixture.program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			test.change(&loaded)
			// The project's own markers follow the yard's current target.
			fixture.incus.Reconcile.ProjectConfig["user.subyard.instance_name"] = loaded.Context.YardInstanceName
			gone, err := fixture.program.profileService().ServiceInstanceGone(t.Context(), loaded, fixture.selection)
			if err != nil || gone != test.gone {
				t.Fatalf("gone = %t, %v; want %t", gone, err, test.gone)
			}
		})
	}
}

func (fixture *leftoverFixture) requireRecord(t *testing.T, want ownerservice.Registration) {
	t.Helper()
	records, err := fixture.selection.Registry.List("fixture-service")
	if err != nil || len(records) != 1 || records[0] != want {
		t.Fatalf("registration changed: %+v, %v", records, err)
	}
	if err := fixture.selection.Registry.Published(want, fixture.selection.Publication); err != nil {
		t.Fatalf("route changed: %v", err)
	}
}
