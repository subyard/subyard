// Package lifecycle starts and stops a yard: it captures the target, projects
// the steps of the change, and carries it out through the guarded power service
// up to the readiness of the profiles that start with the yard.
package lifecycle

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// Execution is one start or stop between its plan and its result.
type Execution struct {
	// Action is start or stop; Force bypasses the session guard of a stop.
	Action string
	Force  bool
	// Changed: the observed power differs from the one the action establishes.
	Changed bool
	// Observed is the target as first captured.
	Observed *ports.InstanceInfo
	// Owner is the installed account a stop approved.
	Owner *Owner
	// Started anchors the physical start.
	Started time.Time

	status        string
	vmCPUReady    bool
	approvedSteps []domain.OperationStep
}

// Owner is the installed account. Physical session and owner-service guards
// address it. Provisioning, resource scope and desired configuration retain
// their own inputs.
type Owner struct {
	User     string
	UID      int
	Profiles string
}

// Apply addresses an adapter context to the account.
func (owner Owner) Apply(values map[string]string) {
	values["DEV_USER"], values["DEV_UID"] = owner.User, strconv.Itoa(owner.UID)
	values["ENVIRONMENT_PROFILES"] = owner.Profiles
}

// Policy is the command policy of the action.
func (execution *Execution) Policy(
	definition command.Definition,
	yard domain.Context,
) domain.CommandPolicy {
	consequences := []string{
		fmt.Sprintf("%s Incus instance %s in project %s", execution.Action,
			yard.YardInstanceName, yard.IncusProject),
	}
	if execution.Action == "start" {
		consequences = append(consequences,
			"verify the host route before and after the start",
			"record desired power as running only after the safety checks pass",
		)
	} else {
		if execution.Force {
			consequences = append(consequences, "bypass the active SSH session guard")
		} else {
			consequences = append(consequences, "refuse to stop while an SSH session is active")
		}
		consequences = append(consequences,
			"record desired power as stopped only after the instance stops",
		)
	}
	return domain.CommandPolicy{
		Name: definition.Name, Effect: domain.CommandEffect(definition.Effect),
		RemotePolicy: domain.RemotePolicy(definition.Remote), Consequences: consequences,
	}
}

func (execution *Execution) ActionPlan(
	definition command.Definition,
	yard domain.Context,
) (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil || execution.Action != "stop" {
		return "", domain.ActionDelta{}, errors.New("stop execution is required")
	}
	action := domain.ActionID("yard.stop")
	if execution.Force {
		action = "yard.stop-force"
	}
	if execution.plansRecord() {
		action = "yard.stop-record"
	}
	delta := domain.ActionDelta{Changed: execution.Changed || execution.recordsStop()}
	if delta.Changed {
		delta.Consequences = execution.Policy(definition, yard).Consequences
	}
	return action, delta, nil
}

// recordsStop: the yard to stop is already stopped, such as one Incus left stopped at a
// guest reboot, but its desired power would start it again. Only the record changes.
func (execution *Execution) recordsStop() bool {
	return execution.Action == "stop" && execution.Observed != nil && strings.EqualFold(execution.status, "stopped") &&
		execution.Observed.Config["user.subyard.managed"] == "true" &&
		execution.Observed.Config["user.subyard.desired_power"] == string(domain.PowerRunning)
}

// plansRecord: the yard was already stopped when the plan captured it. A yard that stops
// after its stop was planned keeps the planned action.
func (execution *Execution) plansRecord() bool {
	return execution.recordsStop() && strings.EqualFold(execution.Observed.Status, "stopped")
}

func (execution *Execution) Binding() string {
	return appoperation.StateDigest(struct {
		Action   string
		Force    bool
		Instance *ports.InstanceInfo
		Owner    *Owner
	}{execution.Action, execution.Force, execution.Observed, execution.Owner})
}
func (execution *Execution) Steps(yard domain.Context) []domain.OperationStep {
	if execution == nil || execution.Observed == nil {
		return nil
	}
	desired := "stopped"
	if execution.Action == "start" {
		desired = "running"
	}
	decision := domain.StepApply
	if !execution.Changed {
		decision = domain.StepSkip
	}
	target := "incus/" + yard.IncusProject + "/instance/" + yard.YardInstanceName
	steps := []domain.OperationStep{{ID: "power", Target: target, Observed: strings.ToLower(execution.status), Desired: desired, Decision: decision, Preconditions: []string{"captured instance configuration and ownership remain unchanged"}, Verify: "instance " + desired + " before desired power commit", Consequence: execution.Action + " yard instance"}}
	if execution.plansRecord() {
		steps = append(steps, domain.OperationStep{ID: "desired-power", Target: target, Observed: string(domain.PowerRunning),
			Desired: desired, Decision: domain.StepApply, Preconditions: []string{"the instance is still stopped"},
			Verify: "instance stopped before desired power commit", Consequence: "record the already stopped yard as stopped"})
	}
	// Consequences belong to the captured plan, including when its conditional
	// power work has already converged before execution.
	if execution.Action == "start" && !strings.EqualFold(execution.Observed.Status, "running") && execution.Observed.Config["user.subyard.disk_tmp"] == "" {
		steps[0].Consequence += "; " + domain.DiskTmpDisclosure(yard.YardName, true)
	}
	if weight := execution.Observed.Config["user.subyard.vm_cpu_weight"]; execution.Action == "start" && weight != "" {
		observed, decision := "drift", domain.StepApply
		if execution.Changed {
			observed, decision = strings.ToLower(execution.status), domain.StepConditional
		} else if execution.vmCPUReady {
			observed, decision = "current", domain.StepSkip
		}
		steps = append(steps, domain.OperationStep{ID: "vm-cpu", Target: target, Observed: observed,
			Desired: "cpu.weight=" + weight, Decision: decision,
			Preconditions: []string{"captured instance configuration and ownership remain unchanged"}, DependsOn: []string{"power"},
			Verify: "host CPU scheduling matches persisted weight", Consequence: "converge yard host CPU scheduling"})
	}
	return steps
}
