package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type initMode uint8

const (
	initReconcile initMode = iota
	initConfigs
	initReset
)

const forwardedSSHAgentConsequence = "SSH agent forwarding enables git push and other host access from " +
	"inside the yard with the forwarded, write-enabled credential while the SSH session is active. " +
	"No private key is copied into the yard, but any process that can reach the forwarded agent can " +
	"exercise it; agent ask-rules are a UX safeguard, not a security boundary"

type initArguments struct {
	adopt   bool
	mode    initMode
	profile string
	// consentFD carries a config apply parent's consent to init --configs.
	// Zero has none.
	consentFD int
}

type initBootstrap struct {
	source     *profile.Source
	profile    string
	sourcePath string
	targetPath string
	content    []byte
}

type initExecution struct {
	// approvedPersist binds provisioning to the persist plan confirmed by init.
	approvedPersist *string
	adoption        *initYardAdoption
	// legacyLeftover says a registered yard still has a legacy record to remove.
	legacyLeftover       bool
	resourceCommand      string
	resourceArguments    []string
	provisionProfile     string
	requestedProfile     string
	profileProvision     *profiles.Provision
	profileSetup         *initProfileSet
	operationID          string
	integrationSelection *initIntegrationSelection
	powerPaths           *config.PowerPathsWrite
	integrationBaseline  *initIntegrationBaseline
	integrationAdoption  setup.IntegrationAdoption
	integrationWarnings  []string
	loaded               config.Loaded
	mode                 initMode
	bootstrap            *initBootstrap
	plan                 application.ReconcilePlan
	approvedPlan         application.ReconcilePlan
	approvedFinalize     application.ReconcilePlan
	inputBaseline        setupInputs
	teardownResources    []ports.TeardownResource
	resetBaseline        *teardown.ResetBaseline
	platform             ports.InitPlatform
	configConsent        *ports.ConfigConsent
	powerYards           []domain.Context
	hostID               string
	hostIDPending        bool
	configsChanged       bool
	hooksApplicable      bool
	// pendingRecords are this yard's recorded yard-scoped runtime failures, which
	// a converged init retires, so an otherwise converged init is not a no-op.
	pendingRecords []string
	// refreshingRecords belong to owners this init applies; each goes only if
	// its refreshed runtime then converges.
	refreshingRecords     []string
	orphanIngress         *resources.OrphanIngress
	orphanIngressDeferred bool
	runtimePlan           setup.RuntimePlan
	hookPlan              setup.HookPlan
	hookProjects          []domain.ProjectRecord
	// extrasDetach names the owned extras devices the extras stage detaches.
	extrasDetach setup.ExtrasDetach
	// routeRemoval names the route mounts the instance stage removes.
	routeRemoval []string
	// kvmDetach reports that the instance stage detaches the core kvm device.
	kvmDetach bool
	// networkPairs are the declared pairs the network-policy stage saves
	// and removes under isolation.
	networkPairs [2][]yardnetwork.Pair
	// networkServices are the declared host and LAN services the
	// network-policy stage saves and removes under isolation.
	networkServices [2][]yardnetwork.HostService
	// networkStage is the plan of the network-policy stage, or why init
	// could not plan it.
	networkStage    yardnetwork.StagePlan
	networkStageErr error
	// networkDefault says the stage enables isolation on this new host;
	// networkMayDefault that it may, on a host init cannot read before it.
	networkDefault, networkMayDefault bool
	// hostPackages are the packages that the pending Incus stage installs.
	hostPackages []string
	// bridgeConversion records whether the Incus stage turns off the owned
	// bridge's IPv4 filter on a host inside a user namespace.
	bridgeConversion setup.BridgeConversion
}

type initExecutionLockKey struct{}

type initExecutionBoundary struct {
	execution *initExecution
	active    bool
	assessed  bool
}

// The marker belongs to this call and exact execution, never a retained plan.
func (execution *initExecution) lock(ctx context.Context, service *setupService) (context.Context, func(), error) {
	boundary, _ := ctx.Value(initExecutionLockKey{}).(*initExecutionBoundary)
	if boundary != nil && boundary.active && boundary.execution == execution {
		return ctx, func() {}, nil
	}
	unlock, err := service.Hold(ctx, execution.loaded)
	if err != nil {
		return ctx, nil, err
	}
	boundary = &initExecutionBoundary{execution: execution, active: true}
	return context.WithValue(ctx, initExecutionLockKey{}, boundary), func() {
		boundary.active, boundary.assessed = false, false
		unlock()
	}, nil
}

// approvedStages projects only authorization captured during read-only prepare.
func (execution *initExecution) approvedStages(stage application.ReconcileStage) application.ReconcilePlan {
	for _, step := range execution.approvedPlan.Steps {
		if step.Stage == stage {
			return application.ReconcilePlan{Steps: []application.ReconcileStep{step}}
		}
	}
	return application.ReconcilePlan{}
}

type initReporter struct{ output io.Writer }

func (reporter initReporter) StageSkipped(stage application.ReconcileStage) {
	fmt.Fprintf(reporter.output, "  [ .. ] %s (already converged)\n", stage.ID)
}

func (reporter initReporter) StageStarted(stage application.ReconcileStage) {
	fmt.Fprintf(reporter.output, "  [ .. ] %s\n", stage.ID)
}

func (execution *initExecution) consequences() []string {
	if execution.hooksOnly() {
		return []string{"restore missing registered project metadata and retry installed project hooks once for active resources"}
	}
	hostIDConsequences := execution.profileProvisionConsequences()
	if execution.adopting() {
		hostIDConsequences = append(hostIDConsequences, "register the assessed existing yard, then reconcile the approved init stages", "allow a later yard teardown --full to delete this project with its workloads and data; unproven shared infrastructure and host namespaces gain no deletion ownership", "remove any legacy continuation record of this yard after verified registration")
	}
	if execution.legacyLeftover {
		hostIDConsequences = append(hostIDConsequences, "remove the unused legacy continuation record of this registered yard")
	}
	hostIDConsequences = append(hostIDConsequences, integrationAdoptionConsequences(execution.loaded.Context.YardName, execution.integrationAdoption)...)
	hostIDConsequences = append(hostIDConsequences, execution.profileSetup.consequences()...)
	if execution.integrationSelection != nil {
		hostIDConsequences = append(hostIDConsequences, "record the selected yard's requested integration set")
	}
	if execution.powerPaths != nil {
		hostIDConsequences = append(hostIDConsequences, "persist effective command power paths as desired host settings; retain them if later initialization fails")
	}
	if execution.bootstrap != nil {
		hostIDConsequences = append(hostIDConsequences, execution.bootstrap.description())
	}
	if execution.hostIDPending {
		hostIDConsequences = append(hostIDConsequences, "record owner HostID "+execution.hostID)
	}
	hostIDConsequences = append(hostIDConsequences, execution.orphanIngress.Consequences()...)
	if execution.mode == initReconcile {
		if execution.runtimePlan != nil {
			hostIDConsequences = append(hostIDConsequences, execution.runtimePlan.Consequences()...)
		}
	}
	if execution.orphanIngressDeferred {
		hostIDConsequences = append(hostIDConsequences,
			"restore owner Incus access and inspect deselected public ingress; any discovered route requires a new init approval")
	}
	switch execution.mode {
	case initConfigs:
		return append(hostIDConsequences, "refresh in-yard agent instructions and default configs")
	case initReset:
		result := []string{"delete the yard instance and its disk data"}
		for _, step := range execution.plan.Steps {
			result = execution.appendStageConsequences(result, step)
		}
		return append(hostIDConsequences, result...)
	default:
		result := make([]string, 0, execution.plan.Pending())
		for _, step := range execution.plan.Steps {
			if !step.Converged {
				result = execution.appendStageConsequences(result, step)
			}
		}
		return append(hostIDConsequences, result...)
	}
}

func (execution *initExecution) appendStageConsequences(
	result []string,
	step application.ReconcileStep,
) []string {
	result = append(result, step.Stage.Label)
	if step.Stage.ID == ports.ReconcileStageIncus {
		if disclosure := execution.hostPackagesConsequence(); disclosure != "" {
			result = append(result, disclosure)
		}
		if disclosure := execution.bridgeConversionConsequence(); disclosure != "" {
			result = append(result, disclosure)
		}
	}
	if step.Stage.ID == ports.ReconcileStageProvision {
		if disclosure := execution.bubblewrapProvisionConsequence(); disclosure != "" {
			result = append(result, disclosure)
		}
	}
	if step.Stage.ID == ports.ReconcileStageSSH && execution.loaded.Context.ForwardSSHAgent {
		result = append(result, forwardedSSHAgentConsequence)
	}
	return result
}

func (execution *initExecution) actionPlan() (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil {
		return "", domain.ActionDelta{}, errors.New("init execution is required")
	}
	action := domain.ActionID("yard.init.reconcile")
	changed := execution.powerPaths != nil || execution.adopting() || execution.legacyLeftover || execution.profileSetup != nil || execution.profileProvisionChanged() || execution.plan.Pending() != 0 || execution.bootstrap != nil || execution.hostIDPending || execution.integrationSelection != nil || execution.orphanIngress != nil || execution.orphanIngressDeferred
	switch execution.mode {
	case initReconcile:
		if execution.hooksOnly() {
			action, changed = "yard.init.project-hooks", execution.hooksApplicable || len(execution.pendingRecords) != 0
		}
	case initConfigs:
		action = "yard.init.configs"
		changed = execution.configsChanged || execution.bootstrap != nil || execution.hostIDPending
	case initReset:
		action = "yard.init.reset"
		changed = true
	default:
		return "", domain.ActionDelta{}, errors.New("invalid init mode")
	}
	delta := domain.ActionDelta{Changed: changed}
	if changed {
		delta.Consequences = execution.consequences()
	}
	return action, delta, nil
}

func (execution *initExecution) hooksOnly() bool {
	return execution.powerPaths == nil && !execution.adopting() && !execution.legacyLeftover && execution.profileSetup == nil && !execution.profileProvisionChanged() && execution.mode == initReconcile && execution.plan.Pending() == 0 &&
		execution.bootstrap == nil && !execution.hostIDPending && execution.integrationSelection == nil && execution.orphanIngress == nil && !execution.orphanIngressDeferred
}

func (execution *initExecution) actionFacts(action domain.ActionID) string {
	actionLabel, mode, firstPending := "unknown", "unknown", "none"
	switch action {
	case "yard.init.reconcile", "yard.init.project-hooks", "yard.init.configs", "yard.init.reset":
		actionLabel = string(action)
	}
	switch execution.mode {
	case initReconcile:
		mode = "reconcile"
	case initConfigs:
		mode = "configs"
	case initReset:
		mode = "reset"
	}
	for _, step := range execution.plan.Steps {
		if step.Converged {
			continue
		}
		firstPending = "unknown"
		for _, stage := range application.InitStages(execution.loaded.Context) {
			if step.Stage.ID == stage.ID {
				firstPending = string(stage.ID)
				break
			}
		}
		break
	}
	return fmt.Sprintf("action=%s hooks_only=%t setup=%t provision_changed=%t mode=%s pending=%d first_pending=%s bootstrap=%t host_id_pending=%t selection=%t ingress=%t ingress_deferred=%t",
		actionLabel, execution.hooksOnly(), execution.profileSetup != nil, execution.profileProvisionChanged(), mode, execution.plan.Pending(), firstPending,
		execution.bootstrap != nil, execution.hostIDPending, execution.integrationSelection != nil, execution.orphanIngress != nil, execution.orphanIngressDeferred)
}

func (execution *initExecution) printIntegrationWarnings(output io.Writer) {
	for _, warning := range execution.integrationWarnings {
		fmt.Fprintf(output, "  Warning: yard %s: %s\n", execution.loaded.Context.YardName, warning)
	}
}

func (execution *initExecution) printPlan(output io.Writer) {
	if execution.mode == initConfigs {
		fmt.Fprintln(output, "init --configs: refresh agent configuration")
		return
	}
	fmt.Fprintln(output, "\nSubyard init")
	for _, consequence := range integrationAdoptionConsequences(execution.loaded.Context.YardName, execution.integrationAdoption) {
		fmt.Fprintf(output, "  [do  ] %s\n", consequence)
	}
	execution.printIntegrationWarnings(output)
	for _, consequence := range execution.orphanIngress.Consequences() {
		fmt.Fprintf(output, "  [do  ] %s\n", consequence)
	}
	if execution.orphanIngressDeferred {
		fmt.Fprintln(output, "  [do  ] restore owner Incus access and inspect deselected public ingress before continuing")
	}
	for _, step := range execution.plan.Steps {
		state := "do"
		if step.Converged {
			state = "skip"
		}
		fmt.Fprintf(output, "  [%-4s] %s\n", state, step.Stage.Label)
	}
}

func integrationAdoptionConsequences(yard string, plan setup.IntegrationAdoption) []string {
	result := make([]string, 0, len(plan.Paths))
	for _, path := range plan.Paths {
		result = append(result, fmt.Sprintf("yard %s: take matching legacy path under integration management: %s", yard, path))
	}
	return result
}

func (execution *initExecution) rebuildPlatform(service *setupService) {
	execution.platform = service.Open(execution.loaded, execution.powerYards)
	execution.approvePlatform()
}

// approvePlatform hands what this plan approves so far to its platform.
func (execution *initExecution) approvePlatform() {
	if runtime, ok := execution.platform.(setup.Platform); ok {
		execution.platform = runtime.WithInitApproval(execution.approval())
	}
}

func (execution *initExecution) approval() ports.InitApproval {
	approval := ports.InitApproval{Runtimes: execution.runtimePlan, Hooks: execution.hookPlan, Persist: execution.approvedPersist,
		LegacyIntegrations: execution.integrationAdoption.Fingerprint,
		Profile:            execution.requestedProfile, ProvisionProfile: execution.provisionProfile,
		ResourceCommand: execution.resourceCommand, ResourceArguments: execution.resourceArguments}
	if execution.mode == initReset {
		approval.Reset = execution.resetBaseline.Approval()
	}
	return approval
}

// authorizeRoot asks for root before the first change of init when a step is
// known to use it. Root work that shows up later asks right before it.
func (execution *initExecution) authorizeRoot(ctx context.Context, service *setupService, diagnostics io.Writer, operation string) error {
	if execution.mode == initConfigs || execution.hooksOnly() {
		return nil
	}
	if err := service.AuthorizeRoot(ctx, diagnostics, operation, execution.rootSteps(ctx, service)); err != nil {
		return err
	}
	if service.Supplied {
		return nil
	}
	execution.rebuildPlatform(service)
	if runtime, ok := execution.platform.(setup.Platform); ok {
		execution.platform = runtime.WithRootAuthorization(func(ctx context.Context, why string) error {
			return service.AuthorizeRoot(ctx, diagnostics, operation, []rootStep{{why: why}})
		})
	}
	return nil
}

// rootStep is a plan step that uses root on the host.
type rootStep struct {
	id  string
	why string
	// conditional: an earlier step may still make the root work unnecessary.
	conditional bool
}

// rootStager is a platform that knows what its stages need root for.
type rootStager interface {
	ports.ReconcileStageRunner
	StageRoot(context.Context, ports.ReconcileStageID) string
}

// rootSteps lists the approved steps that use root in the present state. A
// stage behind an earlier unfinished one is checked first: a converged one is
// left out, and it asks right before its root step if an earlier stage makes it
// necessary.
func (execution *initExecution) rootSteps(ctx context.Context, service *setupService) []rootStep {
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
	return append(steps, service.ProvisionRoot(ctx, execution.loaded, execution.profileProvision)...)
}
