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
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
)

// Refusal codes of a root authorization, under the refusal source host.
const (
	rootAuthorizationUnavailable    = rpc.HostRefusalRootAuthorizationUnavailable
	rootAuthorizationFailed         = rpc.HostRefusalRootAuthorizationFailed
	rootAuthorizationTimedOut       = rpc.HostRefusalRootAuthorizationTimedOut
	rootAuthorizationNotSessionWide = rpc.HostRefusalRootAuthorizationNotSessionWide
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
	// What a running operation of the session obtained ends with it.
	borrowed := cli.rootSession != nil && cli.rootSession.withdraws()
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
func (cli *CLI) planPrivilege(ctx context.Context, steps []setup.RootStep) *domain.PlanPrivilege {
	privilege := &domain.PlanPrivilege{Root: domain.PlanRootNone, Steps: []string{}}
	for _, step := range steps {
		if !slices.Contains(privilege.Steps, step.ID) {
			privilege.Steps = append(privilege.Steps, step.ID)
		}
		if !step.Conditional {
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
func rootStepsFor(whys []string) []setup.RootStep {
	var steps []setup.RootStep
	for _, why := range whys {
		if why != "" {
			steps = append(steps, setup.RootStep{Why: why})
		}
	}
	return steps
}

// authorizeRootSteps asks for root when there are steps that use it.
func (cli *CLI) authorizeRootSteps(ctx context.Context, diagnostics io.Writer, operation string, steps []setup.RootStep) error {
	if len(steps) == 0 {
		return nil
	}
	if err := cli.prepareSudoPrivileges(ctx, diagnostics, cli.effectiveUID(), operation); err != nil {
		var whys []string
		for _, step := range steps {
			if !slices.Contains(whys, step.Why) {
				whys = append(whys, step.Why)
			}
		}
		return fmt.Errorf("%s needs root to %s: %w", operation, strings.Join(whys, " and to "), err)
	}
	return nil
}

// provisionRootSteps is what the temporary start of a stopped yard uses root for.
func (cli *CLI) provisionRootSteps(ctx context.Context, loaded config.Loaded, instance ports.InstanceInfo) ([]setup.RootStep, error) {
	if !strings.EqualFold(instance.Status, "stopped") || cli.options.AdapterRunner != nil {
		return nil, nil
	}
	incus, _ := cli.statusPorts()
	whys, err := application.StartRoot(ctx, incus, loaded.Context, instance, loaded.Environment["VM_CPU_WEIGHT"], true, cli.networkManagerActive)
	if err != nil {
		return nil, err
	}
	var steps []setup.RootStep
	for _, why := range whys {
		steps = append(steps, setup.RootStep{ID: "provision.power", Why: why})
	}
	return steps, nil
}

// provisionPlanRootSteps states the root steps of a provision plan. A yard that
// init has yet to create or start is covered by the steps of init.
func (cli *CLI) provisionPlanRootSteps(ctx context.Context, loaded config.Loaded, execution *profiles.Provision) []setup.RootStep {
	if execution == nil || execution.List || !execution.RequiresPowerCycle {
		return nil
	}
	incus, _ := cli.statusPorts()
	instance, err := incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil {
		return nil
	}
	steps, err := cli.provisionRootSteps(ctx, loaded, instance)
	if err != nil {
		return []setup.RootStep{{ID: "provision.power", Why: "start the yard"}}
	}
	return steps
}

// ingressRootSteps is what publishing the ingress uses root for.
func (cli *CLI) ingressRootSteps(ingress *resources.Ingress) []setup.RootStep {
	if cli.options.NetworkPolicy != nil {
		return nil
	}
	var steps []setup.RootStep
	for _, why := range ingress.RootWork() {
		steps = append(steps, setup.RootStep{ID: "owner.ingress", Why: why})
	}
	return steps
}
