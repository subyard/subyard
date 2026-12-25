package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
)

// rootStager is a platform that knows what its stages need root for.
type rootStager interface {
	ports.ReconcileStageRunner
	StageRoot(context.Context, ports.ReconcileStageID) string
}

// rootStep is a plan step that uses root on the host.
type rootStep struct {
	id  string
	why string
	// conditional: an earlier step may still make the root work unnecessary.
	conditional bool
}

// Refusal codes of a root authorization, under the refusal source host.
const (
	rootAuthorizationUnavailable    = "root-authorization-unavailable"
	rootAuthorizationFailed         = "root-authorization-failed"
	rootAuthorizationTimedOut       = "root-authorization-timed-out"
	rootAuthorizationNotSessionWide = "root-authorization-not-session-wide"
)

type rootAuthorizationError struct {
	code string
	next string
	err  error
}

func (refusal *rootAuthorizationError) Error() string { return refusal.err.Error() }
func (refusal *rootAuthorizationError) Unwrap() error { return refusal.err }

// rootRefusalData is the typed form of a root authorization refusal in err. Its
// text is fixed: the cause stays in the error message.
func rootRefusalData(err error) (rpc.ErrorData, bool) {
	var refusal *rootAuthorizationError
	if !errors.As(err, &refusal) {
		return rpc.ErrorData{}, false
	}
	text := map[string]string{
		rootAuthorizationUnavailable:    "a step needs root on the host, and this session cannot ask for it",
		rootAuthorizationFailed:         "a step needs root on the host, and the authorization failed",
		rootAuthorizationTimedOut:       "a step needs root on the host, and nobody answered the password dialog in time",
		rootAuthorizationNotSessionWide: "a step needs root on the host, and the authorization does not cover the commands that use it",
	}[refusal.code]
	return rpc.ErrorData{Refusals: []rpc.Refusal{{
		Source: rpc.RefusalSourceHost, Code: refusal.code, Text: text, Next: refusal.next,
	}}}, true
}

// rootAuthorization reports, without a prompt, how this session would get root:
// ready, prompt, or unavailable with its reason.
func (cli *CLI) rootAuthorization(ctx context.Context) (state, reason string) {
	// What a running operation of the session asked for ends with it.
	borrowed := cli.rootSession != nil && cli.rootSession.hasAsked()
	if cli.effectiveUID() == 0 || !borrowed && cli.sudoAvailableWithoutPrompt(ctx) {
		return domain.RootAuthorizationReady, ""
	}
	if _, err := exec.LookPath("sudo"); err != nil {
		return domain.RootAuthorizationUnavailable, domain.RootReasonNoSudo
	}
	if cli.rootPrompts() {
		return domain.RootAuthorizationPrompt, ""
	}
	if cli.rootSession != nil {
		return domain.RootAuthorizationUnavailable, domain.RootReasonUnsafeHelper
	}
	return domain.RootAuthorizationUnavailable, domain.RootReasonNoHelper
}

// rootTerminal is the only decision on whether an operator can answer a root
// prompt at a terminal; nobody sees the private one of a root session. A nil terminal
// means this process's own streams. A migration child gets its parent's controlling
// terminal, which the caller closes.
func (cli *CLI) rootTerminal() (terminal *os.File, ok bool) {
	if cli.rootSession != nil {
		return nil, false
	}
	if cli.operatorTerminal != nil && cli.operatorTerminal() {
		return nil, true
	}
	if cli.env["SUBYARD_INTERNAL_MIGRATION_CHILD"] != "1" || cli.openTerminal == nil {
		return nil, false
	}
	terminal, err := cli.openTerminal()
	return terminal, err == nil
}

// rootPrompts reports whether an operator can answer a root prompt.
func (cli *CLI) rootPrompts() bool {
	if cli.rootSession != nil {
		_, err := cli.rootSession.program()
		return err == nil
	}
	terminal, ok := cli.rootTerminal()
	if terminal != nil {
		_ = terminal.Close()
	}
	return ok
}

// planPrivilege is the plan's statement about root on the host.
func (cli *CLI) planPrivilege(ctx context.Context, steps []rootStep) *domain.PlanPrivilege {
	privilege := &domain.PlanPrivilege{Root: domain.PlanRootNone, Steps: []string{}}
	for _, step := range steps {
		if !slices.Contains(privilege.Steps, step.id) {
			privilege.Steps = append(privilege.Steps, step.id)
		}
		if !step.conditional {
			privilege.Root = domain.PlanRootRequired
		} else if privilege.Root == domain.PlanRootNone {
			privilege.Root = domain.PlanRootConditional
		}
	}
	if len(steps) != 0 {
		privilege.Authorization, privilege.Reason = cli.rootAuthorization(ctx)
	}
	return privilege
}

// rootStepsFor makes steps of what needs root; an empty text needs none.
func rootStepsFor(whys []string) []rootStep {
	var steps []rootStep
	for _, why := range whys {
		if why != "" {
			steps = append(steps, rootStep{why: why})
		}
	}
	return steps
}

// profileServiceRoot is what applying, or removing, a profile service needs root for.
func profileServiceRoot(ctx context.Context, runtime ProfileServiceRuntime, name string, remove bool) string {
	if runtime, ok := runtime.(interface {
		ProfileServiceRoot(context.Context, string, bool) string
	}); ok {
		return runtime.ProfileServiceRoot(ctx, name, remove)
	}
	return ""
}

// authorizeRootSteps asks for root when there are steps that use it.
func (cli *CLI) authorizeRootSteps(ctx context.Context, diagnostics io.Writer, operation string, steps []rootStep) error {
	if len(steps) == 0 {
		return nil
	}
	if err := cli.prepareSudoPrivileges(ctx, diagnostics, cli.effectiveUID(), operation); err != nil {
		var whys []string
		for _, step := range steps {
			if !slices.Contains(whys, step.why) {
				whys = append(whys, step.why)
			}
		}
		return fmt.Errorf("%s needs root to %s: %w", operation, strings.Join(whys, " and to "), err)
	}
	return nil
}

// rootSteps lists the approved steps that use root in the present state. A
// stage behind an earlier unfinished one is checked first: a converged one is
// left out, and it asks right before its root step if an earlier stage makes it
// necessary.
func (execution *initExecution) rootSteps(ctx context.Context, cli *CLI) []rootStep {
	runtime, ok := execution.platform.(rootStager)
	if !ok || execution.mode == initConfigs || execution.hooksOnly() {
		return nil
	}
	var steps []rootStep
	reset := execution.mode == initReset
	if reset {
		steps = append(steps, rootStep{id: "init.reset", why: "remove the yard"})
	}
	finalize := application.ReconcileStep{Stage: application.FinalizeStage(), Conditional: true}
	finalizes := false // the instance stage leaves a yard that finalize must commit
	for _, step := range append(slices.Clone(execution.plan.Steps), finalize) {
		if step.Converged {
			continue
		}
		isFinalize := step.Stage.ID == ports.ReconcileStageFinalize
		conditional := step.Conditional || reset
		why := runtime.StageRoot(ctx, step.Stage.ID)
		if why == "" && step.Stage.ID != ports.ReconcileStageInstance {
			continue
		}
		if conditional && !reset && !(isFinalize && finalizes) {
			if converged, err := runtime.CheckStage(ctx, step.Stage.ID); err == nil && converged {
				continue
			}
		}
		finalizes = finalizes || step.Stage.ID == ports.ReconcileStageInstance
		if why == "" {
			continue
		}
		id := "init.stage." + string(step.Stage.ID)
		if isFinalize {
			id = "init.finalize"
		}
		steps = append(steps, rootStep{id: id, why: why, conditional: conditional})
	}
	return append(steps, cli.provisionPlanRootSteps(ctx, execution.loaded, execution.profileProvision)...)
}

// provisionRootSteps is what the temporary start of a stopped yard uses root for.
func (cli *CLI) provisionRootSteps(ctx context.Context, loaded config.Loaded, instance ports.InstanceInfo) ([]rootStep, error) {
	if !strings.EqualFold(instance.Status, "stopped") || cli.options.AdapterRunner != nil {
		return nil, nil
	}
	incus, _ := cli.statusPorts()
	whys, err := application.StartRoot(ctx, incus, loaded.Context, instance, loaded.Environment["VM_CPU_WEIGHT"], true, cli.networkManagerActive)
	if err != nil {
		return nil, err
	}
	var steps []rootStep
	for _, why := range whys {
		steps = append(steps, rootStep{id: "provision.power", why: why})
	}
	return steps, nil
}

// provisionPlanRootSteps states the root steps of a provision plan. A yard that
// init has yet to create or start is covered by the steps of init.
func (cli *CLI) provisionPlanRootSteps(ctx context.Context, loaded config.Loaded, execution *provisionExecution) []rootStep {
	if execution == nil || execution.list || !execution.requiresPowerCycle {
		return nil
	}
	incus, _ := cli.statusPorts()
	instance, err := incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil {
		return nil
	}
	steps, err := cli.provisionRootSteps(ctx, loaded, instance)
	if err != nil {
		return []rootStep{{id: "provision.power", why: "start the yard"}}
	}
	return steps
}

// rootSteps is what publishing the ingress uses root for.
func (ingress *resourceIngress) rootSteps(cli *CLI) []rootStep {
	if ingress == nil || !ingress.up || cli.options.NetworkPolicy != nil {
		return nil
	}
	var steps []rootStep
	if ingress.preview.Protocol == "udp" {
		steps = append(steps, rootStep{id: "owner.ingress", why: "clear stale UDP connections"})
	}
	if ingress.preview.After.StartsWeightedVM() {
		steps = append(steps, rootStep{id: "owner.ingress", why: "apply the VM CPU weight"})
	}
	return steps
}

// rootSteps is every root step of a resource plan, by its plan step id.
func (runner *resourceApplyRunner) rootSteps(ctx context.Context) []rootStep {
	if !runner.exact.assessment().Changed {
		return nil
	}
	return append(runner.bootstrap.rootSteps(ctx, runner.cli), runner.ingress.rootSteps(runner.cli)...)
}

func (bootstrap *profileBootstrap) rootSteps(ctx context.Context, cli *CLI) []rootStep {
	if bootstrap == nil || bootstrap.init == nil {
		return nil
	}
	steps := bootstrap.init.rootSteps(ctx, cli)
	for index := range steps {
		steps[index].id = "bootstrap." + steps[index].id
	}
	return steps
}
