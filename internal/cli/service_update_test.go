package cli

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

type serviceUpdateCalls struct {
	platform *initPlatformFixture
	incus    *serviceUpdateIncus
	key      string
	instance ports.InstanceInfo
	// sameEngine models drift other than an engine change.
	sameEngine          bool
	engineErr, applyErr error
}

// serviceUpdateIncus fails only the native ownership read when asked to.
type serviceUpdateIncus struct {
	*testkit.Incus
	reconcileErr error
}

func (incus *serviceUpdateIncus) ReconcileState(ctx context.Context, project, instance, pool, volume, network string) (ports.ReconcileState, error) {
	if incus.reconcileErr != nil {
		return ports.ReconcileState{}, incus.reconcileErr
	}
	return incus.Incus.ReconcileState(ctx, project, instance, pool, volume, network)
}

type serviceUpdatePlatform struct {
	*initPlatformFixture
	calls *serviceUpdateCalls
}

func (platform serviceUpdatePlatform) StageEngineChanged(_ context.Context, stage ports.ReconcileStageID) (bool, error) {
	if stage != ports.ReconcileStageTestVMs {
		return false, errors.New("unexpected engine stage")
	}
	return !platform.calls.sameEngine, platform.calls.engineErr
}

func (platform serviceUpdatePlatform) ApplyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	if platform.calls.applyErr != nil {
		return platform.calls.applyErr
	}
	return platform.initPlatformFixture.ApplyStage(ctx, stage)
}

// serviceUpdateFixture binds a synthetic service to the native owner
// "fixture-owner" in its default yard, with a drifted stage.
func serviceUpdateFixture(t *testing.T) (*CLI, *testkit.Incus, *serviceSelection, *activationStageReconciler, *serviceUpdateCalls) {
	t.Helper()
	return serviceUpdateFixtureFor(t, "fixture-owner")
}

func serviceUpdateFixtureFor(t *testing.T, activation string) (*CLI, *testkit.Incus, *serviceSelection, *activationStageReconciler, *serviceUpdateCalls) {
	t.Helper()
	cliFixture := newFixture(t, withWorkingDir(""))
	root, environment := cliFixture.Root, cliFixture.Environment
	home := environmentValue(environment, "SUBYARD_CONFIG_HOME")
	if err := os.MkdirAll(filepath.Join(home, "yards/fixture-runtime"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, "yards/fixture-runtime/config.env"), []byte("SSH_PORT=3333\nYARD_KIND=container\n"), 0o600)
	instance := ports.InstanceInfo{Name: "yard-fixture-runtime", Project: "subyard-fixture-runtime", Status: "Running", Config: map[string]string{"user.subyard.managed": "true", "user.subyard.name": "fixture-runtime", "user.subyard.initialized": "true", "user.subyard.desired_power": "running", "user.subyard.bridge": "incusbr0"}}
	incus := &serviceUpdateIncus{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{instance.Project + "/" + instance.Name: instance}}}
	program := cliFixture.New(Options{RepositoryRoot: root, Environment: environment, Incus: incus})
	selection := infrastructureYardFixture(t, program, incus.Incus, "fixture-service", "fixture-runtime")
	path := filepath.Join(root, "config/profiles/synthetic-service/profile.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte(strings.Replace(string(body), `"id":"fixture-service"`, `"id":"fixture-service","registration_activation":"`+activation+`"`, 1)), 0o644)
	platform := newInitPlatformFixture()
	platform.converged[ports.ReconcileStageTestVMs] = false
	program = cliFixture.New(Options{RepositoryRoot: root, Environment: environment, Incus: incus, InitPlatform: platform, Stdout: io.Discard, Stderr: io.Discard})
	seedOwnerHostID(t, home)
	definition, declared := program.activationService(activation)
	if !declared {
		t.Fatal("synthetic service does not bind its native owner")
	}
	key := selection.record.Project + "/" + selection.record.Instance
	calls := &serviceUpdateCalls{platform: platform, incus: incus, key: key, instance: incus.Instances[key]}
	stage := &activationStageReconciler{configuration: program, id: activation, stage: ports.ReconcileStageTestVMs,
		inspectApplicability: func(ctx context.Context) (activationApplicability, error) {
			names, err := config.YardNames(home)
			if err != nil {
				return activationApplicability{}, err
			}
			return program.serviceStageApplicability(ctx, activation, names, func(name string) (config.Loaded, error) {
				return program.resolveReleaseTransitionContext(ctx, name, home)
			})
		},
		platform: func(context.Context, activationApplicability) (ports.ReconcileStageRunner, error) {
			return serviceUpdatePlatform{platform, calls}, nil
		},
		update: &serviceUpdate{cli: program, configHome: home, definition: definition},
	}
	return program, incus.Incus, selection, stage, calls
}

// A release updates its own registered runtime, or an unregistered one, in
// place and never removes it. A registration that does not prove this
// installation's ownership keeps the runtime with its previous engine.
func TestServiceUpdateAppliesInPlaceOnlyToAProvenRuntime(t *testing.T) {
	inPlace, kept, untouched, fails := "in place", "kept", "untouched", "fails"
	for scenario, want := range map[string]string{
		"proven": inPlace, "unregistered": inPlace, "other-yard": inPlace,
		"same-engine": inPlace, "same-engine-stopped": inPlace, "same-engine-foreign": inPlace,
		"converged": untouched, "stopped": untouched,
		"foreign": kept, "UUID": kept, "foreign-UUID": kept, "several": kept,
		"read-failure": fails, "engine-read-failure": fails, "recheck": fails, "apply-failure": fails,
	} {
		t.Run(scenario, func(t *testing.T) {
			_, incus, selection, stage, calls := serviceUpdateFixture(t)
			replace := func(change func(*serviceSelection)) {
				if err := selection.registry.Remove(selection.record, selection.publication); err != nil {
					t.Fatal(err)
				}
				change(selection)
				if err := selection.registry.Save(selection.record); err != nil {
					t.Fatal(err)
				}
			}
			foreign := func(selection *serviceSelection) { selection.record.Owner = strings.Repeat("f", 32) }
			power := func(desired string) {
				instance := incus.Instances[calls.key]
				instance.Status, instance.Config["user.subyard.desired_power"] = "Stopped", desired
				incus.Instances[calls.key] = instance
			}
			calls.sameEngine = strings.HasPrefix(scenario, "same-engine")
			var warnings []string
			switch scenario {
			case "converged":
				calls.platform.converged[ports.ReconcileStageTestVMs] = true
			case "stopped":
				power("stopped")
			case "same-engine-stopped":
				// A broker stopped by a host reboot keeps its running intent.
				power("running")
			case "unregistered":
				if err := selection.registry.Remove(selection.record, selection.publication); err != nil {
					t.Fatal(err)
				}
			case "other-yard":
				replace(func(selection *serviceSelection) { selection.record.Yard = "other-runtime" })
			case "foreign", "same-engine-foreign":
				replace(foreign)
				warnings = []string{"belongs to installation", "yard service remove fixture-service, then yard service install fixture-service --yard fixture-runtime"}
			case "foreign-UUID":
				// Independent findings are reported together.
				replace(foreign)
				incus.Reconcile.Instance.Config["volatile.uuid"] = "replaced-uuid"
				warnings = []string{"belongs to installation", "runtime changed"}
			case "several":
				second := *selection
				second.record.Pool = "aaa"
				foreign(&second)
				if err := selection.registry.Save(second.record); err != nil {
					t.Fatal(err)
				}
				warnings = []string{"has 2 registrations", "belongs to installation"}
			case "UUID":
				incus.Reconcile.Instance.Config["volatile.uuid"] = "replaced-uuid"
				warnings = []string{"runtime changed"}
			case "read-failure":
				calls.incus.reconcileErr = errors.New("injected Incus read failure")
			case "engine-read-failure":
				calls.engineErr = errors.New("injected Incus read failure")
			case "recheck":
				// The registration changes after assessment, before any effect.
				stage.authorize = func(context.Context) error {
					replace(func(selection *serviceSelection) {
						selection.record.Generation = strings.Repeat("e", len(selection.record.Generation))
					})
					return nil
				}
			case "apply-failure":
				calls.applyErr = errors.New("injected failure after the rename")
			}
			releases := releasetransition.ReleasePair{From: "previous-release", Target: "next-release"}
			before, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.From})
			if readFailed := strings.HasSuffix(scenario, "read-failure"); readFailed != (err != nil) {
				t.Fatalf("a failed read is an error, never an ownership refusal: %+v %v", before, err)
			} else if !readFailed {
				if before.Converged != (want == kept || want == untouched) || (len(before.Warnings) == 1) != (want == kept) {
					t.Fatalf("observation: %+v", before)
				}
				if want == kept {
					for _, warning := range warnings {
						if !strings.Contains(before.Warnings[0], warning) {
							t.Fatalf("warning lacks %q: %v", warning, before.Warnings)
						}
					}
				}
				disclosed := scenario == "proven" || scenario == "recheck" || scenario == "apply-failure"
				if disclosed != (len(before.Consequences) == 1 && strings.HasPrefix(before.Consequences[0], "update service fixture-service in yard fixture-runtime in place")) {
					t.Fatalf("consequences: %v", before.Consequences)
				}
			}
			err = stage.Reconcile(context.Background(), releasetransition.ReleaseLinks{Active: releases.Target})
			if (err != nil) != (want == fails) || scenario == "recheck" && !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("reconcile: %v", err)
			}
			if applied := slices.Equal(calls.platform.applied, []ports.ReconcileStageID{ports.ReconcileStageTestVMs}); applied != (want == inPlace) || !applied && len(calls.platform.applied) != 0 {
				t.Fatalf("applied: %v", calls.platform.applied)
			}
			if _, exists := incus.Instances[calls.key]; !exists {
				t.Fatal("the update removed the runtime")
			}
			if want == fails {
				return
			}
			after, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.Target})
			if err != nil || !after.Converged || after.Desired != before.Desired || len(after.Consequences) != 0 {
				t.Fatalf("after reconcile: %+v %v", after, err)
			}
		})
	}
}

// Every gate, rollback included, binds the guard to the declared service only.
func TestServiceUpdateBindsEveryActivation(t *testing.T) {
	program, _, _, stage, _ := serviceUpdateFixture(t)
	home := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
	for _, direction := range []releasetransition.Direction{releasetransition.DirectionActivateTarget, releasetransition.DirectionActivatePrevious} {
		stage.update = nil
		other := &activationStageReconciler{id: "unrelated-owner"}
		request := releasetransition.ProcessRequest{ConfigHome: home, Target: "next-release", Direction: direction}
		program.bindServiceUpdate(request, []releasetransition.V2ActivationReconciler{stage, other})
		if other.update != nil || stage.update == nil || stage.update.definition.InfrastructureService.ID != "fixture-service" || stage.update.configHome != home {
			t.Fatalf("binding %s: %+v %+v", direction, stage.update, other.update)
		}
	}
}

// Release work decides once per engine process that a service default yard is
// left to its init, like every other owner.
func TestServiceStageLeavesAnUnfinishedYardForTheWholeProcess(t *testing.T) {
	program, incus, selection, _, _ := serviceUpdateFixture(t)
	home := program.env["SUBYARD_CONFIG_HOME"]
	key := selection.record.Project + "/" + selection.record.Instance
	initialized := func(value string) {
		instance := incus.Instances[key]
		instance.Config = maps.Clone(instance.Config)
		instance.Config["user.subyard.initialized"] = value
		incus.Instances[key] = instance
	}
	state := func(operation *CLI) string {
		t.Helper()
		applicability, err := operation.serviceStageApplicability(context.Background(), "fixture-owner", []string{"fixture-runtime"}, func(name string) (config.Loaded, error) {
			return operation.resolveReleaseTransitionContext(context.Background(), name, home)
		})
		if err != nil {
			t.Fatal(err)
		}
		return applicability.state
	}
	operation := program.releaseActivationOperation(releasetransition.ProcessRequest{ConfigHome: home})
	initialized("false")
	if got := state(operation); got != "inactive" {
		t.Fatalf("unfinished yard: %s", got)
	}
	initialized("true")
	if got := state(operation); got != "inactive" {
		t.Fatalf("a yard left to its init was observed again in the same process: %s", got)
	}
	if got := state(program.releaseActivationOperation(releasetransition.ProcessRequest{ConfigHome: home})); got != "active" {
		t.Fatalf("a fresh process left out an initialized yard: %s", got)
	}
}

func TestServiceStageApplicabilityLeavesAbsentAndUnfinishedRuntimes(t *testing.T) {
	program, incus, selection, stage, _ := serviceUpdateFixture(t)
	key := selection.record.Project + "/" + selection.record.Instance
	install := "yard service install fixture-service --yard fixture-runtime"
	for _, test := range []struct {
		name, status, desired, initialized string
		state                              string
		applies                            bool
		warning                            string
	}{
		{"running", "Running", "running", "true", "active", true, ""},
		{"stopped-running-intent", "Stopped", "running", "true", "active", true, ""},
		{"stopped", "Stopped", "stopped", "true", "inactive", false, ""},
		{"stopped-without-intent", "Stopped", "", "true", "inactive", false, ""},
		{"unfinished-init", "Running", "running", "false", "inactive", false, "service fixture-service in yard fixture-runtime has not finished installing; run " + install},
		{"absent", "", "", "", "absent", false, "service fixture-service has no runtime in yard fixture-runtime but keeps its registration; run " + install},
	} {
		instance := incus.Instances[key]
		if test.status == "" {
			delete(incus.Instances, key)
		} else {
			instance.Status = test.status
			instance.Config["user.subyard.desired_power"], instance.Config["user.subyard.initialized"] = test.desired, test.initialized
			incus.Instances[key] = instance
		}
		applicability, err := stage.inspectApplicability(context.Background())
		if err != nil || applicability.state != test.state || applicability.applies != test.applies || strings.Join(applicability.warnings, "\n") != test.warning {
			t.Fatalf("%s: %+v %v", test.name, applicability, err)
		}
		incus.Instances[key] = instance
	}
	// A named pool is part of each reinstall command.
	if err := selection.registry.Remove(selection.record, selection.publication); err != nil {
		t.Fatal(err)
	}
	selection.record.Pool = "gpu"
	if err := selection.registry.Save(selection.record); err != nil {
		t.Fatal(err)
	}
	unfinished := incus.Instances[key]
	unfinished.Config["user.subyard.initialized"] = "false"
	incus.Instances[key] = unfinished
	if applicability, err := stage.inspectApplicability(context.Background()); err != nil || strings.Join(applicability.warnings, "\n") != "service fixture-service in yard fixture-runtime has not finished installing; run "+install+" --pool gpu" {
		t.Fatalf("unfinished pool hint: %+v %v", applicability, err)
	}
	delete(incus.Instances, key)
	if applicability, err := stage.inspectApplicability(context.Background()); err != nil || strings.Join(applicability.warnings, "\n") != "service fixture-service has no runtime in yard fixture-runtime but keeps its registration; run "+install+" --pool gpu" {
		t.Fatalf("missing runtime pool hint: %+v %v", applicability, err)
	}
	unfinished.Config["user.subyard.initialized"] = "true"
	incus.Instances[key] = unfinished
	instance := incus.Instances[key]
	instance.Status, instance.Config["user.subyard.initialized"] = "Frozen", "true"
	incus.Instances[key] = instance
	if _, err := stage.inspectApplicability(context.Background()); err == nil {
		t.Fatal("an unsupported runtime state was treated as observed")
	}
	if _, err := program.serviceStageApplicability(context.Background(), "undeclared-owner", []string{"fixture-runtime"}, nil); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME"), "yards/fixture-runtime/config.env"), []byte("SSH_PORT=3333\nYARD_KIND=vm\n"), 0o600)
	if applicability, err := stage.inspectApplicability(context.Background()); err != nil || applicability.state != "absent" || len(applicability.warnings) != 0 {
		t.Fatalf("a yard without the declared settings is not the service runtime: %+v %v", applicability, err)
	}
}

func TestLegacyTestYardInitNamesRecreation(t *testing.T) {
	cliFixture := newFixture(t, withWorkingDir(""))
	root, env := cliFixture.Root, cliFixture.Environment
	home := environmentValue(env, "SUBYARD_CONFIG_HOME")
	path := filepath.Join(home, "yards", legacyTestYardName, "config.env")
	writeConfigCommandFile(t, path, "SSH_PORT=2240\n")
	program := cliFixture.New(Options{RepositoryRoot: root, Environment: env})
	loaded, err := program.loadContext(legacyTestYardName)
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.manifest.Lookup("init")
	prepared := &preparedCommand{CLI: admitPreparedFixture(program), Loaded: loaded, Definition: definition}
	if err := prepared.prepareInit(context.Background(), nil); err == nil || !strings.Contains(err.Error(), legacyTestYardRecreation) {
		t.Fatalf("init lost the recreation commands: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "SSH_PORT=2240\n" {
		t.Fatal("refusal changed registration", err)
	}
}

// The native stage owner observes a registration staged by the release exactly
// as it observes the published one, whatever its ordinary mode.
func TestServiceStageProspectiveRegistrationPreservesDesired(t *testing.T) {
	program, _, _, _, _ := serviceUpdateFixtureFor(t, "test-vm-broker")
	configHome := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
	path := filepath.Join(configHome, "yards/fixture-runtime/config.env")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	actor := program.brokerActivationReconciler(releasetransition.ProcessRequest{ConfigHome: configHome}).(*activationStageReconciler)
	pair := releasetransition.ReleasePair{From: "a", Target: "a"}
	ordinary, err := actor.Observe(context.Background(), pair, releasetransition.ReleaseLinks{})
	if err != nil {
		t.Fatal(err)
	}
	view := prospectiveOwnerSettingsView{yards: []string{"fixture-runtime"}, snapshots: map[string]config.PersistentFileSnapshot{path: {Exists: true, Content: payload}}}
	projected, err := actor.ObserveProspective(context.Background(), pair, releasetransition.ReleaseLinks{}, view)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, payload, 0o600)
	published, err := actor.Observe(context.Background(), pair, releasetransition.ReleaseLinks{})
	if err != nil {
		t.Fatal(err)
	}
	if ordinary.Desired == published.Desired || projected.Desired != published.Desired {
		t.Fatalf("registration desired scope: absent=%s prospective=%s published=%s", ordinary.Desired, projected.Desired, published.Desired)
	}
	for _, mode := range []os.FileMode{0o640, 0o644} {
		t.Run(mode.String(), func(t *testing.T) {
			testkit.WriteFile(t, path, payload, mode)
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			retained, normalErr := actor.Observe(context.Background(), pair, releasetransition.ReleaseLinks{})
			prospective, projectedErr := actor.ObserveProspective(context.Background(), pair, releasetransition.ReleaseLinks{}, retainedActivationSettingsView{configHome})
			if normalErr != nil || projectedErr != nil || prospective.Desired != retained.Desired {
				t.Fatalf("retained registration bridge changed desired: %v/%v", normalErr, projectedErr)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Fatal("prospective observation mutated registration")
			}
		})
	}
}

// A refused update names the commands for the registration's own pool.
func TestRefusedUpdateNamesTheRegisteredPool(t *testing.T) {
	_, _, selection, stage, calls := serviceUpdateFixture(t)
	if err := selection.registry.Remove(selection.record, selection.publication); err != nil {
		t.Fatal(err)
	}
	foreign := selection.record
	foreign.Owner, foreign.Pool = strings.Repeat("f", 32), "gpu"
	if err := selection.registry.Save(foreign); err != nil {
		t.Fatal(err)
	}
	releases := releasetransition.ReleasePair{From: "previous-release", Target: "next-release"}
	observed, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.From})
	want := "replace it with yard service remove fixture-service --pool gpu, then yard service install fixture-service --yard fixture-runtime --pool gpu"
	if err != nil || len(observed.Warnings) != 1 || !strings.HasSuffix(observed.Warnings[0], want) || len(calls.platform.applied) != 0 {
		t.Fatalf("refusal for a named pool: %+v %v", observed, err)
	}
}
