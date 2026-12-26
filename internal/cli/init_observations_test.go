package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestInitReadyStageObserverKeepsColdAndStoppedTailSerial(t *testing.T) {
	for _, status := range []string{"absent", "stopped"} {
		t.Run(status, func(t *testing.T) {
			root := testkit.TempDir(t)
			if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
				t.Fatal(err)
			}
			canary := filepath.Join(root, "tail")
			testkit.WriteFile(t, filepath.Join(root, "scripts/profile-services.sh"), []byte("#!/bin/sh\nprintf reached > \"$CANARY\"\n"), 0o700)
			incus := &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: status != "absent"}, Instances: map[string]ports.InstanceInfo{"subyard/yard": {Status: status}}}
			runtime := reconcileruntime.Runtime{RepositoryRoot: root, Incus: incus, Yard: domain.Context{IncusProject: "subyard", YardInstanceName: "yard"}, Environment: []string{"PATH=/usr/bin:/bin", "CANARY=" + canary}}
			stages := []application.ReconcileStage{{ID: ports.ReconcileStageMounts, Label: "mounts"}, {ID: ports.ReconcileStageProfileServices, Label: "services"}}
			runner := setup.NewStageObserver(context.Background(), nativeSetup(runtime), runtime.Yard, nil, stages, nil)
			if _, err := os.Stat(canary); !os.IsNotExist(err) {
				t.Fatalf("cold/stopped planning eagerly observed a tail stage: %v", err)
			}
			plan, err := (application.Reconciler{Stages: stages, Runner: runner}).Plan(context.Background())
			if err != nil || plan.Steps[1].Conditional != (status == "absent") {
				t.Fatalf("conditional traversal changed: plan=%+v err=%v", plan, err)
			}
			if _, err := os.Stat(canary); status == "absent" && !os.IsNotExist(err) || status == "stopped" && err != nil {
				t.Fatalf("tail did not follow serial conditional consumption: status=%s err=%v", status, err)
			}
		})
	}
}

func TestInitStageBatchEligibilityKeepsInjectedAndRepairCallersSerial(t *testing.T) {
	client := incusclient.New("unopened")
	for _, scenario := range []string{"native", "injected platform", "injected reader", "injected executor", "child", "resource", "reset", "profile", "source"} {
		t.Run(scenario, func(t *testing.T) {
			program := &CLI{}
			runtime := reconcileruntime.Runtime{Incus: client, Executor: client}
			execution := &setup.Execution{Platform: nativeSetup(runtime), Mode: setup.Reconcile}
			switch scenario {
			case "injected platform":
				program.options.InitPlatform = newInitPlatformFixture()
			case "injected reader":
				program.options.Incus = client
			case "injected executor":
				program.options.Executor = client
			case "child":
				program.releaseTransitionChild = true
			case "resource":
				execution.ResourceCommand = "sample"
			case "reset":
				execution.Mode = setup.Reset
			case "profile":
				execution.RequestedProfile = "sample"
			case "source":
				runtime.PreparedSources = &config.ProspectiveFiles{}
				execution.Platform = nativeSetup(runtime)
			}
			if program.setup().BatchEligible(execution) != (scenario == "native") {
				t.Fatalf("unexpected native batching eligibility for %s", scenario)
			}
		})
	}
}

func TestInitStageBatchRefreshObservesLaterNativeDriftWithoutConsumingInput(t *testing.T) {
	root := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	state, calls := filepath.Join(root, "state"), filepath.Join(root, "calls")
	testkit.WriteFile(t, state, []byte("ready"), 0o600)
	testkit.WriteFile(t, filepath.Join(root, "scripts/profile-services.sh"), []byte("#!/bin/sh\nprintf 'check\\n' >> \"$CALLS\"\nif read -r ignored; then exit 9; fi\n[ \"$(cat \"$STATE\")\" != ready ] || exit 0\nprintf 'profile service check owner=sample native-exit=1 reason=unit-inactive\\n'\nexit 1\n"), 0o700)
	input := strings.NewReader("operator payload\n")
	incus := &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true}, Instances: map[string]ports.InstanceInfo{"subyard/yard": {Status: "running"}}}
	runtime := reconcileruntime.Runtime{RepositoryRoot: root, Incus: incus, Stdin: input, Yard: domain.Context{IncusProject: "subyard", YardInstanceName: "yard"}, Environment: []string{"PATH=/usr/bin:/bin", "STATE=" + state, "CALLS=" + calls}}
	stages := []application.ReconcileStage{{ID: ports.ReconcileStageMounts, Label: "mounts"}, {ID: ports.ReconcileStageProfileServices, Label: "services"}}
	approved, err := (application.Reconciler{Stages: stages, Runner: setup.NewStageObserver(context.Background(), nativeSetup(runtime), runtime.Yard, nil, stages, nil)}).Plan(context.Background())
	if err != nil || approved.Pending() != 0 || input.Len() != len("operator payload\n") {
		t.Fatalf("initial read consumed input or required work: plan=%+v err=%v remaining=%d", approved, err, input.Len())
	}
	testkit.WriteFile(t, state, []byte("drift"), 0o600)
	_, err = (application.Reconciler{Stages: stages, Runner: setup.NewStageObserver(context.Background(), nativeSetup(runtime), runtime.Yard, nil, stages, nil)}).RefreshApproved(context.Background(), approved)
	if !errors.Is(err, domain.ErrPlanStale) || !strings.Contains(err.Error(), `init stage "profile-services" now requires work (owner=sample native-exit=1)`) || input.Len() != len("operator payload\n") {
		t.Fatalf("fresh batch accepted drift or consumed operator input: %v", err)
	}
	data, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(data), "check") != 2 {
		t.Fatalf("later assessment reused prior native facts: calls=%q err=%v", data, err)
	}
}
