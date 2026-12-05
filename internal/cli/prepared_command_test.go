package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestDirectPreparedCommandPreservesFailurePhaseDiagnostics(t *testing.T) {
	t.Run("plan", func(t *testing.T) {
		fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=invalid operation id"))
		incus := lifecycleIncus()
		instance := incus.Instances["subyard/yard"]
		instance.Status = "Running"
		incus.Instances["subyard/yard"] = instance
		var stderr bytes.Buffer
		program := fixture.New(Options{
			InitPlatform: newInitPlatformFixture(),
			Arguments:    []string{"stop", "--force", "--yes"},
			Incus:        incus, Stderr: &stderr,
		})
		if code := program.Run(context.Background()); code != 1 ||
			!strings.Contains(stderr.String(), "yard: plan stop: ID source returned an invalid operation ID") {
			t.Fatalf("plan failure diagnostic: code=%d stderr=%q", code, stderr.String())
		}
	})

	t.Run("update preparation", func(t *testing.T) {
		cliFixture, root, environment, _ := newUpdateReleaseFixture(t)
		var stderr bytes.Buffer
		program := cliFixture.New(Options{
			RepositoryRoot: root, Program: "yard",
			Arguments: []string{
				"update", "--rollback", "--runtime-root", filepath.Join(root, "missing-runtime"),
			},
			Environment: environment, WorkingDir: root, Stderr: &stderr,
		})
		if code := program.Run(context.Background()); code != 1 ||
			!strings.Contains(stderr.String(), "yard: update:") ||
			strings.Contains(stderr.String(), "yard: prepare update:") {
			t.Fatalf("update preparation diagnostic: code=%d stderr=%q", code, stderr.String())
		}
	})
}

func TestPreparedCommandResolverContract(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root := fixture.Root
	program := fixture.New(Options{})

	tests := []struct {
		name     string
		prepared bool
		rpc      bool
	}{
		{name: "init", prepared: true, rpc: true},
		{name: "start", prepared: true, rpc: true},
		{name: "provision", prepared: true, rpc: true},
		{name: "test-vms", prepared: true, rpc: true},
		{name: "stop", prepared: true, rpc: true},
		{name: "teardown", prepared: true, rpc: true},
		{name: "sync", prepared: true, rpc: true},
		{name: "bind", prepared: true, rpc: true},
		{name: "clone", prepared: true, rpc: true},
		{name: "code", prepared: true, rpc: true},
		{name: "export", prepared: true, rpc: true},
		{name: "remove", prepared: true, rpc: true},
		{name: "up", prepared: true, rpc: true},
		{name: "down", prepared: true, rpc: true},
		{name: "info", prepared: true, rpc: false},
		{name: "remote", prepared: true, rpc: false},
		{name: "update", prepared: true, rpc: true},
		{name: "keys", prepared: true, rpc: true},
		{name: "svc", rpc: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			definition, ok := program.manifest.Lookup(test.name)
			if !ok {
				t.Fatalf("command %q is missing from the manifest", test.name)
			}
			behavior, err := resolveCoreCommand(definition)
			if err != nil {
				t.Fatal(err)
			}
			if test.name == "test-vms" {
				for name, action := range behavior.shellActions(root)["test-vms"] {
					want := time.Duration(0) // Other actions retain the runner's default.
					if name == "refresh" {
						want = 75 * time.Minute
					}
					if action.Timeout != want {
						t.Fatalf("%s timeout=%s, want %s", name, action.Timeout, want)
					}
				}
			}
			if (behavior.prepare != nil) != test.prepared {
				t.Fatalf("prepared=%v, want %v (reason=%q)", behavior.prepare != nil, test.prepared, behavior.nonRPCReason)
			}
			rpcEligible := definition.Visibility == command.VisibilityPublic &&
				definition.Effect == command.EffectMutate && behavior.prepare != nil &&
				behavior.nonRPCReason == ""
			if rpcEligible != test.rpc {
				t.Fatalf("rpc=%v, want %v", rpcEligible, test.rpc)
			}
		})
	}
	for alias, canonical := range map[string]string{"setup": "init", "uninstall": "teardown"} {
		definition, ok := program.manifest.Lookup(alias)
		if !ok || definition.Name != canonical {
			t.Fatalf("alias %q resolved to %#v, want %q", alias, definition, canonical)
		}
	}
}

func TestPrepareCommandOwnsCanonicalStopPlan(t *testing.T) {
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=prepared-stop"))
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	program := fixture.New(Options{
		InitPlatform: newInitPlatformFixture(),
		Incus:        incus,
		Clock:        testkit.NewManualClock(time.Unix(100, 0)),
	})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := program.manifest.Lookup("stop")
	if !ok {
		t.Fatal("stop is missing from the manifest")
	}
	arguments := []string{"--force"}
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{
		Loaded:     loaded,
		Definition: definition,
		Arguments:  arguments,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	arguments[0] = "changed-after-prepare"
	if !slices.Equal(prepared.Arguments, []string{"--force"}) ||
		prepared.Plan.OperationID != "prepared-stop" || prepared.Plan.Command != "stop" ||
		prepared.Plan.Assessment == nil || prepared.Plan.Assessment.Action != "yard.stop-force" ||
		!prepared.Plan.Assessment.Changed || prepared.Plan.Confirmed {
		t.Fatalf("prepared stop lost canonical plan inputs: %#v", prepared)
	}
}

func TestPreparedCommandExecutesItsCapturedStopPlan(t *testing.T) {
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=prepared-execute"))
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{
		Result: domain.AdapterResult{Schema: 1, OperationID: "prepared-execute", Status: "ok"},
	}}}
	powerScriptedIncus(runner, incus)
	program := fixture.New(Options{
		InitPlatform:  newInitPlatformFixture(),
		Incus:         incus,
		AdapterRunner: runner,
		Clock:         testkit.NewManualClock(time.Unix(100, 0)),
	})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.manifest.Lookup("stop")
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{
		Loaded: loaded, Definition: definition, Arguments: []string{"--force"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	orchestrator := prepared.CLI.operationOrchestrator(
		prepared.Plan.OperationID, prepared.Loaded, nil, &prepared.Definition,
	)
	_, err = prepared.Confirm(context.Background(), orchestrator, true)
	if err != nil {
		t.Fatal(err)
	}
	result, err := prepared.Execute(context.Background(), orchestrator, io.Discard)
	if err != nil || result.Status != "ok" || len(runner.Requests) != 1 ||
		runner.Requests[0].Adapter != "lifecycle" || runner.Requests[0].Action != "stop" {
		t.Fatalf("result=%#v requests=%#v err=%v", result, runner.Requests, err)
	}
}

func TestPreparedCommandRejectsCancellationAfterConfirmation(t *testing.T) {
	prepared := preparedCommand{
		CLI: &CLI{gateAdmitted: &gateAdmission{kind: admissionExempt}},
		Plan: domain.OperationPlan{
			OperationID: "test-cancelled-command", Command: "stop", Effect: domain.CommandMutate,
			Confirmation: domain.ConfirmationPromptDefaultYes,
		},
		execute: func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error) {
			t.Error("cancelled command reached its effect")
			return domain.AdapterResult{Status: "ok"}, nil
		},
	}
	prepared.seal()
	defer prepared.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	orchestrator := &application.Orchestrator{}
	if _, err := prepared.Confirm(ctx, orchestrator, true); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := prepared.Execute(ctx, orchestrator, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("execute after cancellation: %v", err)
	}
}

func TestPreparedCommandClassifiesProjectCommitFailure(t *testing.T) {
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=prepared-commit"))
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{
		Result: domain.AdapterResult{Schema: 1, OperationID: "prepared-commit", Status: "ok"},
	}}}
	powerScriptedIncus(runner, incus)
	program := fixture.New(Options{
		InitPlatform: newInitPlatformFixture(),
		Incus:        incus, AdapterRunner: runner,
	})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.manifest.Lookup("stop")
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{
		Loaded: loaded, Definition: definition, Arguments: []string{"--force"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	store, err := state.NewFileStore(secureTempDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	prepared.Project = &projectExecution{
		Store: store, Commit: projectCommitDelete,
		Record: domain.ProjectRecord{ProjectID: "invalid project"},
	}
	orchestrator := prepared.CLI.operationOrchestrator(
		prepared.Plan.OperationID, prepared.Loaded, nil, &prepared.Definition,
	)
	_, err = prepared.Confirm(context.Background(), orchestrator, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = prepared.Execute(context.Background(), orchestrator, io.Discard)
	var commitErr *commandCommitError
	if !errors.As(err, &commitErr) || !strings.Contains(err.Error(), "invalid project ID") {
		t.Fatalf("project commit error was not classified: %v", err)
	}
}

func TestPreparedCommandCloseReleasesProjectReservationOnce(t *testing.T) {
	directory := testkit.TempDir(t)
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := state.NewFileStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := store.Admit(
		context.Background(), "operation-one", "/work/demo",
		domain.ProjectSync, "demo", false,
	)
	if err != nil {
		t.Fatal(err)
	}
	prepared := &preparedCommand{
		CLI: admitPreparedFixture(&CLI{}),
		Project: &projectExecution{
			Store:       store,
			Reservation: reservation.Reservation,
		},
	}
	if err := prepared.Close(); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Admit(
		context.Background(), "operation-two", "/work/demo",
		domain.ProjectSync, "demo", false,
	); err != nil {
		t.Fatalf("reservation remained after close: %v", err)
	}
}

func TestRPCHandlerCloseReleasesEveryPreparedCommand(t *testing.T) {
	store, err := state.NewFileStore(secureTempDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := store.Admit(
		context.Background(), "operation-rpc-one", "/work/rpc-demo",
		domain.ProjectSync, "rpc-demo", false,
	)
	if err != nil {
		t.Fatal(err)
	}
	release := &releaseExecution{runtime: releaseruntime.New(releaseruntime.Config{})}
	handler := &rpcHandler{plans: map[string]*preparedCommand{
		"operation-rpc-one": {
			lifecycle:     &preparedLifecycle{},
			CLI:           admitPreparedFixture(&CLI{}),
			closeResource: release.Close,
			Project: &projectExecution{
				Store:       store,
				Reservation: reservation.Reservation,
			},
		},
	}}
	handler.closePlans()
	if len(handler.plans) != 0 {
		t.Fatalf("closed handler retained %d plans", len(handler.plans))
	}
	if release.runtime != nil {
		t.Fatal("RPC disconnect retained the prepared release handle")
	}
	if _, err := store.Admit(
		context.Background(), "operation-rpc-two", "/work/rpc-demo",
		domain.ProjectSync, "rpc-demo", false,
	); err != nil {
		t.Fatalf("RPC disconnect retained project reservation: %v", err)
	}
}

func secureTempDirectory(t *testing.T) string {
	t.Helper()
	directory := testkit.TempDir(t)
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	return directory
}

func TestPreparedCommandManifestCompletenessRejectsUnownedMutation(t *testing.T) {
	manifest, err := command.Parse(strings.NewReader(
		"future||@future||local|mutate|dynamic|public|lifecycle|simple|future|future command||\n",
	))
	if err != nil {
		t.Fatal(err)
	}
	definition := manifest.Commands()[0]
	if _, err := resolveCoreCommand(definition); err == nil ||
		!strings.Contains(err.Error(), "@future") {
		t.Fatalf("unowned mutating handler passed validation: %v", err)
	}
}

func TestRepositoryPreparedCommandManifestIsComplete(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	program := fixture.New(Options{})
	for _, definition := range program.manifest.Commands() {
		if _, err := resolveCoreCommand(definition); err != nil {
			t.Fatalf("command %q: %v", definition.Name, err)
		}
	}
}

func TestPreparedPlanUsesOneStepsSnapshot(t *testing.T) {
	for _, assessed := range []bool{false, true} {
		t.Run(strconv.FormatBool(assessed), func(t *testing.T) {
			fixture := newFixture(t)
			program := fixture.New(Options{})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			prepared := preparedCommand{CLI: admitPreparedFixture(program), Loaded: loaded, Definition: command.Definition{Name: "stop", Confirmation: command.ConfirmationNever}, policy: domain.CommandPolicy{Name: "stop", Effect: domain.CommandRead, RemotePolicy: domain.RemoteOnOwner}, execute: func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error) {
				return domain.AdapterResult{}, nil
			}, steps: func() []domain.OperationStep {
				calls++
				return []domain.OperationStep{{ID: "one", Target: "fixture", Observed: "before", Desired: "after", Decision: domain.StepApply, Verify: "read result", Consequence: strconv.Itoa(calls)}}
			}}
			if assessed {
				prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
					return "test-vms.logs", domain.ActionDelta{}, nil
				}
			}
			if err := prepared.preparePlan(context.Background()); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || len(prepared.Plan.Steps) != 1 || prepared.Plan.Steps[0].Consequence != "1" {
				t.Fatalf("steps snapshot: calls=%d plan=%+v", calls, prepared.Plan)
			}
			if assessed && !slices.Equal(prepared.Plan.Assessment.Consequences, []string{"1"}) {
				t.Fatalf("consequences differ from steps: %+v", prepared.Plan)
			}
		})
	}
}
