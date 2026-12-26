package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A converged stage's readiness diagnostic is rendered with its observed state;
// it neither adds work nor appears on a stage that still has work.
func TestInitPlanRendersConvergedStageDiagnostics(t *testing.T) {
	yard := domain.Context{YardName: "vm", YardKind: domain.YardVM, IncusProject: "subyard", YardInstanceName: "yard"}
	var instance, power application.ReconcileStage
	for _, stage := range application.InitStages(yard) {
		switch stage.ID {
		case ports.ReconcileStageInstance:
			instance = stage
		case ports.ReconcileStagePower:
			power = stage
		}
	}
	const diagnostic = "headless VM device policy applies at the next yard start"
	execution := &initExecution{mode: initReconcile, loaded: config.Loaded{Context: yard}, hostID: "host"}
	execution.plan = application.ReconcilePlan{Steps: []application.ReconcileStep{
		{Stage: instance, Converged: true, Diagnostic: diagnostic},
		{Stage: power, Diagnostic: diagnostic},
	}}
	steps := execution.operationSteps()
	if err := domain.ValidateOperationSteps(steps); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	(&CLI{options: Options{Stdout: &output}}).printOperationSteps(domain.OperationPlan{OperationID: "operation", Steps: steps})
	rendered := output.String()
	if !strings.Contains(rendered, "[skip] init.stage.instance: subyard/yard\n    observed: converged; "+diagnostic+"\n") {
		t.Fatalf("converged instance stage lost its diagnostic:\n%s", rendered)
	}
	if strings.Count(rendered, diagnostic) != 1 {
		t.Fatalf("diagnostic was rendered on a stage with work:\n%s", rendered)
	}
	if consequences := domain.OperationStepConsequences(steps); strings.Contains(strings.Join(consequences, "\n"), diagnostic) {
		t.Fatalf("diagnostic became a consequence: %v", consequences)
	}
}

// Incus can already be converged while the network stage still needs the first guard write.
func TestInitPlanDisclosesNetworkManagerRebootBeforeApproval(t *testing.T) {
	const disclosure = "with NetworkManager active, the first init or a migration without evidence needs one host reboot; a soft reboot does not count (the host boot ID must change)"
	for _, conditional := range []bool{false, true} {
		execution := &initExecution{mode: initReconcile, loaded: config.Loaded{Context: domain.Context{
			IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0",
		}}, plan: application.ReconcilePlan{Steps: []application.ReconcileStep{
			{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}, Converged: true},
			{Stage: application.ReconcileStage{ID: ports.ReconcileStageNetwork}, Conditional: conditional},
		}}}
		steps := execution.operationSteps()
		var output bytes.Buffer
		(&CLI{options: Options{Stdout: &output}}).printOperationSteps(domain.OperationPlan{Steps: steps})
		if !strings.Contains(output.String(), disclosure) {
			t.Fatalf("native plan omitted reboot disclosure (conditional=%v): %s", conditional, output.String())
		}
		if !strings.Contains(strings.Join(domain.OperationStepConsequences(steps), "\n"), disclosure) {
			t.Fatalf("approval consequences omitted reboot disclosure (conditional=%v)", conditional)
		}
	}
}

func TestInitPlanDisclosesConditionalBubblewrapPolicyBeforeApproval(t *testing.T) {
	execution := &initExecution{
		loaded: config.Loaded{Context: domain.Context{YardKind: domain.YardContainer, IncusProject: "subyard", YardInstanceName: "yard"}},
		plan: application.ReconcilePlan{Steps: []application.ReconcileStep{{
			Stage: application.ReconcileStage{ID: ports.ReconcileStageProvision, Label: "Provision the yard"}, Conditional: true,
		}}},
	}
	steps := execution.operationSteps()
	var output bytes.Buffer
	(&CLI{options: Options{Stdout: &output}}).printOperationSteps(domain.OperationPlan{OperationID: "operation", Steps: steps})
	const disclosure = "If the developer sandbox needs AppArmor policy or the yard's managed policy needs repair, load the two distribution Bubblewrap AppArmor profiles and enable their boot loader as needed"
	if !strings.Contains(output.String(), "[conditional] init.stage.provision:") || !strings.Contains(output.String(), disclosure) ||
		!strings.Contains(strings.Join(domain.OperationStepConsequences(steps), "\n"), disclosure) {
		t.Fatalf("setup approval plan omitted the conditional policy change:\n%s", output.String())
	}
}

// The approval plan names the nested bridge filter change only when the
// pending Incus stage may convert the owned bridge, in reconcile and reset.
func TestInitPlanDisclosesNestedBridgeConversionOnlyWhenNeeded(t *testing.T) {
	const interruption = "briefly interrupting networking of running yards on that bridge"
	for _, scenario := range []struct {
		conversion setup.BridgeConversion
		want       string
	}{
		{setup.BridgeConversionNone, ""},
		{setup.BridgeConversionNeeded, "turn off the incusbr0 IPv4 bridge filter inside a user namespace, " + interruption},
		{setup.BridgeConversionPossible, "if the owned incusbr0 bridge has its IPv4 filter on, turn it off inside a user namespace, " + interruption},
	} {
		for _, mode := range []initMode{initReconcile, initReset} {
			execution := &initExecution{mode: mode, bridgeConversion: scenario.conversion, loaded: config.Loaded{Context: domain.Context{
				IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0",
			}}, plan: application.ReconcilePlan{Steps: []application.ReconcileStep{
				{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus, Label: "Install Incus"}, Conditional: mode == initReset},
			}}}
			disclosed := strings.Join(execution.consequences(), "\n")
			if mode == initReconcile {
				disclosed += "\n" + strings.Join(domain.OperationStepConsequences(execution.operationSteps()), "\n")
			}
			if strings.Contains(disclosed, interruption) != (scenario.want != "") || !strings.Contains(disclosed, scenario.want) {
				t.Fatalf("mode %v conversion %v disclosed %q", mode, scenario.conversion, disclosed)
			}
		}
	}
	// Reset runs the Incus stage too, so it assesses the owned nested bridge.
	runtime := ownedNestedBridgeRuntime(t)
	for _, mode := range []initMode{initReconcile, initReset} {
		execution := &initExecution{mode: mode, plan: application.ReconcilePlan{Steps: []application.ReconcileStep{
			{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}, Conditional: mode == initReset},
		}}}
		if err := execution.assessBridgeConversion(context.Background(), nativeSetup(runtime)); err != nil || execution.bridgeConversion != setup.BridgeConversionNeeded {
			t.Fatalf("mode %v assessed %v, %v", mode, execution.bridgeConversion, err)
		}
	}
	// A converged Incus stage needs no bridge assessment.
	execution := &initExecution{mode: initReconcile, bridgeConversion: setup.BridgeConversionNeeded, plan: application.ReconcilePlan{Steps: []application.ReconcileStep{
		{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}, Converged: true},
	}}}
	if err := execution.assessBridgeConversion(context.Background(), nativeSetup(reconcileruntime.Runtime{})); err != nil || execution.bridgeConversion != setup.BridgeConversionNone {
		t.Fatalf("converged Incus stage assessed a conversion: %v, %v", execution.bridgeConversion, err)
	}
}

// Before the question the plan names every package that the Incus stage installs.
func TestInitPlanNamesThePackagesOfThePendingIncusStage(t *testing.T) {
	runtime := reconcileruntime.Runtime{Environment: []string{"PATH=" + testkit.TempDir(t)},
		ACLToolsAvailable: func() (bool, error) { return true, nil }}
	const want = "install the missing packages incus, jq, git, curl"
	for _, mode := range []initMode{initReconcile, initReset} {
		for _, converged := range []bool{false, true} {
			execution := &initExecution{mode: mode, plan: application.ReconcilePlan{Steps: []application.ReconcileStep{
				{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus, Label: "Install Incus"}, Converged: converged, Conditional: mode == initReset},
			}}}
			if err := execution.assessHostPackages(nativeSetup(runtime)); err != nil {
				t.Fatal(err)
			}
			disclosed := [][]string{execution.consequences()}
			if mode == initReconcile {
				disclosed = append(disclosed, domain.OperationStepConsequences(execution.operationSteps()))
			}
			for _, lines := range disclosed {
				if strings.Contains(strings.Join(lines, "\n"), want) == converged {
					t.Errorf("mode %v converged=%t disclosed %q", mode, converged, lines)
				}
			}
		}
	}
}

func ownedNestedBridgeRuntime(t *testing.T) reconcileruntime.Runtime {
	t.Helper()
	proc := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(proc, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(proc, "self", "uid_map"), []byte("0 1000000 65536\n"), 0o600)
	yard := domain.Context{
		AccessKind: domain.AccessLocal, YardKind: domain.YardContainer, YardName: "default",
		YardInstanceName: "yard", IncusProject: "subyard", IncusBridge: "incusbr0",
		DevUser: "dev", ShiftMode: "shift", SSHHost: "yard", SSHPort: 2222,
		Paths: domain.RuntimePaths{DataHome: "/fixture/data", ConfigHome: "/fixture/config", HostBase: "/fixture/host"},
	}
	raw, err := json.Marshal(yard)
	if err != nil {
		t.Fatal(err)
	}
	incus := &testkit.Incus{Reconcile: ports.ReconcileState{HostNetworkStatus: "Created", HostBridgeConfig: map[string]string{
		"ipv4.address": "10.12.0.1/24", "user.subyard.operator_uid": strconv.Itoa(os.Getuid()),
		"user.subyard.data_home": yard.Paths.DataHome, "user.subyard.config_home": yard.Paths.ConfigHome,
		"user.subyard.context": string(raw),
	}}}
	return reconcileruntime.Runtime{Incus: incus, Yard: yard, ProcRoot: proc}
}
