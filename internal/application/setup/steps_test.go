package setup

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestInitNetworkPolicyStepNamesPairTargetsItRestarts(t *testing.T) {
	added := []yardnetwork.Pair{{From: "client", To: "broker", Protocol: "tcp", Port: 22, Profile: "pool-client"}}
	removed := []yardnetwork.Pair{{From: "client", To: "old", Protocol: "tcp", Port: 23, Profile: "gone"}}
	text := networkPairConsequence("", [2][]yardnetwork.Pair{added, removed}, 0)
	for _, want := range []string{
		"save network pair client -> broker tcp/22 declared by profile pool-client",
		"remove network pair client -> old tcp/23 declared by profile gone",
		"restarts target yards broker, old",
		"sessions other yards hold through them",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("consequence %q lacks %q", text, want)
		}
	}
	if networkPairConsequence("x", [2][]yardnetwork.Pair{}, 0) != "x" {
		t.Fatal("no pairs added consequence text")
	}
}

func TestInitNetworkPolicyStepNamesSavedServices(t *testing.T) {
	added := []yardnetwork.HostService{{From: "client", Protocol: "tcp", Port: 5432, Destination: "gateway", Profile: "db"}}
	removed := []yardnetwork.HostService{{From: "client", Protocol: "udp", Port: 514, Destination: "192.168.1.10/32", Profile: "syslog"}}
	text := networkServiceConsequence("", [2][]yardnetwork.HostService{added, removed})
	for _, want := range []string{
		"save network service client -> gateway tcp/5432 declared by profile db",
		"remove network service client -> 192.168.1.10/32 udp/514 declared by profile syslog",
		"without restarting yards",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("consequence %q lacks %q", text, want)
		}
	}
	if networkServiceConsequence("x", [2][]yardnetwork.HostService{}) != "x" {
		t.Fatal("no services added consequence text")
	}
}

// The network-policy step names pairs and services within the step limit.
func TestInitNetworkPolicyStepStaysWithinTheStepLimit(t *testing.T) {
	var services []yardnetwork.HostService
	var pairs []yardnetwork.Pair
	for port := 5100; port <= 5105; port++ {
		services = append(services, yardnetwork.HostService{From: "client", Protocol: "tcp", Port: port, Destination: "gateway", Profile: "db"})
	}
	// Distinct targets too many to name.
	for index := range 10 {
		pairs = append(pairs, yardnetwork.Pair{From: "client", To: fmt.Sprintf("destination-service-%02d", index), Protocol: "tcp", Port: 5100, Profile: "pool-client"})
	}
	for _, withPairs := range []bool{false, true} {
		var declared [2][]yardnetwork.Pair
		if withPairs {
			declared[0] = pairs
		}
		consequence := networkPolicyConsequence("Reconcile same-host yard network policy (may restart affected running yards when isolation is enabled)",
			declared, [2][]yardnetwork.HostService{services})
		step := domain.OperationStep{ID: "network-policy", Target: "yard client", Observed: "differs", Desired: "network policy",
			Decision: domain.StepApply, Verify: "converged", Consequence: consequence}
		if err := domain.ValidateOperationSteps([]domain.OperationStep{step}); err != nil || !strings.Contains(consequence, "as root") ||
			withPairs && !strings.Contains(consequence, "restarts ") {
			t.Fatalf("pairs=%t: %q: %v", withPairs, consequence, err)
		}
	}
}

func TestInitExecutionBuildsTypedActionDelta(t *testing.T) {
	for _, test := range []struct {
		name      string
		execution Execution
		action    domain.ActionID
		changed   bool
	}{
		{name: "converged infrastructure retries hooks", execution: Execution{Mode: Reconcile, HooksApplicable: true}, action: "yard.init.project-hooks", changed: true},
		{name: "stopped yard skips hooks", execution: Execution{Mode: Reconcile}, action: "yard.init.project-hooks"},
		{
			name: "pending reconcile",
			execution: Execution{Mode: Reconcile, Plan: application.ReconcilePlan{
				Steps: []application.ReconcileStep{{Stage: application.ReconcileStage{ID: "fixture", Label: "apply fixture"}}},
			}},
			action: "yard.init.reconcile", changed: true,
		},
		{name: "pending host identity", execution: Execution{Mode: Reconcile, HostIDPending: true}, action: "yard.init.reconcile", changed: true},
		{name: "configs converged", execution: Execution{Mode: Configs}, action: "yard.init.configs"},
		{name: "configs changed", execution: Execution{Mode: Configs, ConfigsChanged: true}, action: "yard.init.configs", changed: true},
		{name: "reset", execution: Execution{Mode: Reset}, action: "yard.init.reset", changed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			action, delta, err := test.execution.ActionPlan()
			if err != nil || action != test.action || delta.Changed != test.changed {
				t.Fatalf("action=%q delta=%#v err=%v", action, delta, err)
			}
			if test.changed && len(delta.Consequences) == 0 {
				t.Fatal("changed init action has no consequences")
			}
		})
	}
}

func TestInitExecutionPlansForwardedSSHAgentBoundaryOnlyForPendingSSH(t *testing.T) {
	sshStep := application.ReconcileStep{
		Stage: application.ReconcileStage{ID: ports.ReconcileStageSSH, Label: "Set up SSH access"},
	}
	for _, test := range []struct {
		name      string
		execution Execution
		forward   bool
		want      bool
	}{
		{
			name: "pending SSH",
			execution: Execution{Mode: Reconcile, Plan: application.ReconcilePlan{
				Steps: []application.ReconcileStep{sshStep},
			}},
			forward: true,
			want:    true,
		},
		{
			name: "reset",
			execution: Execution{Mode: Reset, Plan: application.ReconcilePlan{
				Steps: []application.ReconcileStep{sshStep},
			}},
			forward: true,
			want:    true,
		},
		{
			name: "pending SSH without forwarding",
			execution: Execution{Mode: Reconcile, Plan: application.ReconcilePlan{
				Steps: []application.ReconcileStep{sshStep},
			}},
		},
		{
			name: "converged SSH",
			execution: Execution{Mode: Reconcile, Plan: application.ReconcilePlan{
				Steps: []application.ReconcileStep{{Stage: sshStep.Stage, Converged: true}},
			}},
			forward: true,
		},
		{name: "configs only", execution: Execution{Mode: Configs, ConfigsChanged: true}, forward: true},
		{name: "hooks only", execution: Execution{Mode: Reconcile, HooksApplicable: true}, forward: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.execution.Loaded.Context.ForwardSSHAgent = test.forward
			_, delta, err := test.execution.ActionPlan()
			if err != nil {
				t.Fatal(err)
			}
			consequences := strings.Join(delta.Consequences, "\n")
			for _, expected := range []string{
				"git push",
				"forwarded, write-enabled credential",
				"No private key is copied",
				"any process that can reach the forwarded agent can exercise it",
				"agent ask-rules are a UX safeguard, not a security boundary",
			} {
				if strings.Contains(consequences, expected) != test.want {
					t.Fatalf("forwarding consequence presence for %q = %v, want %v: %q",
						expected, strings.Contains(consequences, expected), test.want, consequences)
				}
			}
		})
	}
}

// The init plan names each owned extras device the pending extras stage
// detaches, and renders an extras diagnostic of a converged VM yard stage as
// observed state.
func TestInitPlanDisclosesExtrasDetachAndDiagnostics(t *testing.T) {
	extras := application.ReconcileStage{ID: ports.ReconcileStageExtras, Label: "yard extras"}
	execution := &Execution{Mode: Reconcile, Loaded: config.Loaded{Context: domain.Context{YardName: "box", IncusProject: "subyard-box", YardInstanceName: "yard-box"}}}
	execution.Plan = application.ReconcilePlan{Steps: []application.ReconcileStep{{Stage: extras, Diagnostic: `YARD_DEVICES entry "kvm" in /p/profile.conf is not applicable to VM yards`}}}
	execution.ExtrasDetach = ExtrasDetach{Devices: []string{"yx-dev-dri-renderD128", "yx-dev-fuse"}}
	steps := execution.OperationSteps()
	index := slices.IndexFunc(steps, func(step domain.OperationStep) bool { return step.ID == "init.stage.extras" })
	if index < 0 {
		t.Fatalf("plan lacks the extras stage: %#v", steps)
	}
	step := steps[index]
	if step.Consequence != "yard box: detaches devices no selected profile requests: yx-dev-dri-renderD128 yx-dev-fuse" ||
		step.Observed != "not converged" || step.Decision != domain.StepApply {
		t.Fatalf("extras step = %#v", step)
	}
	// An unreadable instance discloses the generic loss.
	execution.ExtrasDetach = ExtrasDetach{Unverified: true}
	if step := execution.OperationSteps()[index]; step.Consequence != "yard box: detaches any attached yx-* device that no selected profile requests (the instance is not readable now)" {
		t.Fatalf("unverified extras step = %#v", step)
	}
	// Many long device names stay within the step text bound.
	var many []string
	for index := range 25 {
		many = append(many, fmt.Sprintf("yx-%s-%02d", strings.Repeat("long-mount-name", 3), index))
	}
	execution.ExtrasDetach = ExtrasDetach{Devices: many}
	step = execution.OperationSteps()[index]
	step.DependsOn = nil
	if err := domain.ValidateOperationSteps([]domain.OperationStep{step}); err != nil {
		t.Fatalf("bounded step refused: %v", err)
	}
	if consequence := step.Consequence; len(consequence) > 512 || !strings.Contains(consequence, many[0]) || !regexp.MustCompile(` and \d+ more$`).MatchString(consequence) {
		t.Fatalf("unbounded consequence %q", consequence)
	}
	execution.ExtrasDetach = ExtrasDetach{}
	// Many VM not-applicable diagnostics stay within the step text bound too.
	var diagnostics []string
	for index := range 12 {
		diagnostics = append(diagnostics, fmt.Sprintf(`YARD_DEVICES entry "kvm" in /srv/%s-%02d/profile.conf is not applicable to VM yards`, strings.Repeat("profile-path", 3), index))
	}
	execution.Plan.Steps[0].Converged, execution.Plan.Steps[0].Diagnostic = true, strings.Join(diagnostics, "; ")
	step = execution.OperationSteps()[index]
	step.DependsOn = nil
	if err := domain.ValidateOperationSteps([]domain.OperationStep{step}); err != nil || !strings.HasPrefix(step.Observed, "converged; "+diagnostics[0]) ||
		!regexp.MustCompile(` and \d+ more$`).MatchString(step.Observed) {
		t.Fatalf("unbounded diagnostics %q: %v", step.Observed, err)
	}
	execution.Plan.Steps[0].Diagnostic = `YARD_DEVICES entry "kvm" in /p/profile.conf is not applicable to VM yards`
	step = execution.OperationSteps()[index]
	if step.Consequence != "yard extras" || step.Observed != `converged; YARD_DEVICES entry "kvm" in /p/profile.conf is not applicable to VM yards` {
		t.Fatalf("converged extras step = %#v", step)
	}
}

// The init plan names each route mount the pending instance stage removes, and
// why a VM yard restarts for it, and the undeclared core kvm device it detaches.
func TestInitPlanDisclosesRouteMountRemoval(t *testing.T) {
	instance := application.ReconcileStage{ID: ports.ReconcileStageInstance, Label: "yard instance"}
	execution := &Execution{Mode: Reconcile, Loaded: config.Loaded{Context: domain.Context{YardName: "box", YardKind: domain.YardVM, IncusProject: "subyard-box", YardInstanceName: "yard-box"}}}
	execution.Plan = application.ReconcilePlan{Steps: []application.ReconcileStep{{Stage: instance}}}
	execution.routeRemoval = []string{"subyard-e2e-routes"}
	steps := execution.OperationSteps()
	index := slices.IndexFunc(steps, func(step domain.OperationStep) bool { return step.ID == "init.stage.instance" })
	if index < 0 || steps[index].Consequence != "yard instance. yard box: removes route mounts no selected profile declares: subyard-e2e-routes; a running VM yard restarts to remove them" {
		t.Fatalf("instance step = %#v", steps)
	}
	execution.Loaded.Context.YardKind = domain.YardContainer
	if step := execution.OperationSteps()[index]; strings.Contains(step.Consequence, "restarts") || !strings.Contains(step.Consequence, "subyard-e2e-routes") {
		t.Fatalf("container instance step = %#v", step)
	}
	execution.routeRemoval, execution.kvmDetach = nil, true
	if step := execution.OperationSteps()[index]; step.Consequence != "yard instance. yard box: detaches the core /dev/kvm device kvm (only NESTED_E2E_VMS uses it); a profile's YARD_DEVICES=kvm keeps its own yx-dev-kvm; processes that opened it keep it until they exit" {
		t.Fatalf("core KVM detach step = %#v", step)
	}
	execution.kvmDetach, execution.temporaryStart = false, true
	if step := execution.OperationSteps()[index]; step.Consequence != "yard instance. yard box: starts the stopped yard for this init, then stops it again" {
		t.Fatalf("temporary start step = %#v", step)
	}
}

func TestInitProfileFactKeepsSettingLabelsWhenValuesAreLong(t *testing.T) {
	setup := &ProfileSetup{
		Definition: profile.Definition{Name: "fixture", Setup: &profile.Setup{Fields: []profile.Field{
			{Name: "first", Label: "First path"}, {Name: "second", Label: "Second path"}, {Name: "absent", Label: "Unused path"},
		}}},
		Path:   "/fixture/settings.json",
		Values: map[string]any{"first": strings.Repeat("x", 300), "second": strings.Repeat("y", 300)},
	}
	execution := Execution{HostID: "owner", ProfileSetup: &ProfileSet{Items: []*ProfileSetup{setup}}}
	steps := execution.OperationSteps()
	if err := domain.ValidateOperationSteps(steps); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if step.ID != "init.profile.fixture" {
			continue
		}
		if !strings.Contains(step.Consequence, "First path, Second path") ||
			!strings.Contains(step.Consequence, "fingerprint:") ||
			strings.Contains(step.Consequence, "Unused path") || strings.Contains(step.Consequence, strings.Repeat("x", 300)) {
			t.Fatalf("profile consequence = %q", step.Consequence)
		}
		return
	}
	t.Fatal("profile step is missing")
}
