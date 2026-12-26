package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type Mode uint8

const (
	Reconcile Mode = iota
	Configs
	Reset
)

const forwardedSSHAgentConsequence = "SSH agent forwarding enables git push and other host access from " +
	"inside the yard with the forwarded, write-enabled credential while the SSH session is active. " +
	"No private key is copied into the yard, but any process that can reach the forwarded agent can " +
	"exercise it; agent ask-rules are a UX safeguard, not a security boundary"

type Request struct {
	Adopt   bool
	Mode    Mode
	Profile string
	// consentFD carries a config apply parent's consent to init --configs.
	// Zero has none.
	ConsentFD int
}

type Draft struct {
	Source     *profile.Source
	Profile    string
	SourcePath string
	TargetPath string
	Content    []byte
}

type Execution struct {
	// approvedPersist binds provisioning to the persist plan confirmed by init.
	ApprovedPersist *string
	Adoption        *yardAdoption
	// legacyLeftover says a registered yard still has a legacy record to remove.
	LegacyLeftover       bool
	ResourceCommand      string
	ResourceArguments    []string
	ProvisionProfile     string
	RequestedProfile     string
	ProfileProvision     *profiles.Provision
	ProfileSetup         *ProfileSet
	operationID          string
	IntegrationSelection *integrationSelection
	PowerPaths           *config.PowerPathsWrite
	IntegrationBaseline  *integrationBaseline
	IntegrationAdoption  IntegrationAdoption
	IntegrationWarnings  []string
	Loaded               config.Loaded
	Mode                 Mode
	Bootstrap            *Draft
	Plan                 application.ReconcilePlan
	ApprovedPlan         application.ReconcilePlan
	approvedFinalize     application.ReconcilePlan
	InputBaseline        Inputs
	TeardownResources    []ports.TeardownResource
	ResetBaseline        *teardown.ResetBaseline
	Platform             ports.InitPlatform
	configConsent        *ports.ConfigConsent
	PowerYards           []domain.Context
	HostID               string
	HostIDPending        bool
	ConfigsChanged       bool
	HooksApplicable      bool
	// pendingRecords are this yard's recorded yard-scoped runtime failures, which
	// a converged init retires, so an otherwise converged init is not a no-op.
	PendingRecords []string
	// refreshingRecords belong to owners this init applies; each goes only if
	// its refreshed runtime then converges.
	refreshingRecords     []string
	orphanIngress         *resources.OrphanIngress
	OrphanIngressDeferred bool
	RuntimePlan           RuntimePlan
	HookPlan              HookPlan
	HookProjects          []domain.ProjectRecord
	// extrasDetach names the owned extras devices the extras stage detaches.
	ExtrasDetach ExtrasDetach
	// routeRemoval names the route mounts the instance stage removes.
	routeRemoval []string
	// kvmDetach reports that the instance stage detaches the core kvm device.
	kvmDetach bool
	// networkPairs are the declared pairs the network-policy stage saves
	// and removes under isolation.
	NetworkPairs [2][]yardnetwork.Pair
	// networkServices are the declared host and LAN services the
	// network-policy stage saves and removes under isolation.
	NetworkServices [2][]yardnetwork.HostService
	// networkStage is the plan of the network-policy stage, or why init
	// could not plan it.
	networkStage    yardnetwork.StagePlan
	NetworkStageErr error
	// networkDefault says the stage enables isolation on this new host;
	// networkMayDefault that it may, on a host init cannot read before it.
	NetworkDefault, networkMayDefault bool
	// hostPackages are the packages that the pending Incus stage installs.
	hostPackages []string
	// bridgeConversion records whether the Incus stage turns off the owned
	// bridge's IPv4 filter on a host inside a user namespace.
	BridgeConversion BridgeConversion
}

type boundaryKey struct{}

type boundaryState struct {
	execution *Execution
	active    bool
	assessed  bool
}

// The marker belongs to this call and exact execution, never a retained plan.
func (execution *Execution) Lock(ctx context.Context, service *Service) (context.Context, func(), error) {
	boundary, _ := ctx.Value(boundaryKey{}).(*boundaryState)
	if boundary != nil && boundary.active && boundary.execution == execution {
		return ctx, func() {}, nil
	}
	unlock, err := service.Hold(ctx, execution.Loaded)
	if err != nil {
		return ctx, nil, err
	}
	boundary = &boundaryState{execution: execution, active: true}
	return context.WithValue(ctx, boundaryKey{}, boundary), func() {
		boundary.active, boundary.assessed = false, false
		unlock()
	}, nil
}

// MarkAssessed records that a hooks-only init was just assessed under its lock.
// Repair/provision paths can wait for privilege or another repair lock before
// dispatch; they retain their independent native guards.
func (execution *Execution) MarkAssessed(ctx context.Context) {
	if boundary, _ := ctx.Value(boundaryKey{}).(*boundaryState); boundary != nil {
		boundary.assessed = execution.HooksOnly()
	}
}

// approvedStages projects only authorization captured during read-only prepare.
func (execution *Execution) approvedStages(stage application.ReconcileStage) application.ReconcilePlan {
	for _, step := range execution.ApprovedPlan.Steps {
		if step.Stage == stage {
			return application.ReconcilePlan{Steps: []application.ReconcileStep{step}}
		}
	}
	return application.ReconcilePlan{}
}

type Reporter struct{ Output io.Writer }

func (reporter Reporter) StageSkipped(stage application.ReconcileStage) {
	fmt.Fprintf(reporter.Output, "  [ .. ] %s (already converged)\n", stage.ID)
}

func (reporter Reporter) StageStarted(stage application.ReconcileStage) {
	fmt.Fprintf(reporter.Output, "  [ .. ] %s\n", stage.ID)
}

func (execution *Execution) Consequences() []string {
	if execution.HooksOnly() {
		return []string{"restore missing registered project metadata and retry installed project hooks once for active resources"}
	}
	hostIDConsequences := execution.profileProvisionConsequences()
	if execution.Adopting() {
		hostIDConsequences = append(hostIDConsequences, "register the assessed existing yard, then reconcile the approved init stages", "allow a later yard teardown --full to delete this project with its workloads and data; unproven shared infrastructure and host namespaces gain no deletion ownership", "remove any legacy continuation record of this yard after verified registration")
	}
	if execution.LegacyLeftover {
		hostIDConsequences = append(hostIDConsequences, "remove the unused legacy continuation record of this registered yard")
	}
	hostIDConsequences = append(hostIDConsequences, integrationAdoptionConsequences(execution.Loaded.Context.YardName, execution.IntegrationAdoption)...)
	hostIDConsequences = append(hostIDConsequences, execution.ProfileSetup.Consequences()...)
	if execution.IntegrationSelection != nil {
		hostIDConsequences = append(hostIDConsequences, "record the selected yard's requested integration set")
	}
	if execution.PowerPaths != nil {
		hostIDConsequences = append(hostIDConsequences, "persist effective command power paths as desired host settings; retain them if later initialization fails")
	}
	if execution.Bootstrap != nil {
		hostIDConsequences = append(hostIDConsequences, execution.Bootstrap.description())
	}
	if execution.HostIDPending {
		hostIDConsequences = append(hostIDConsequences, "record owner HostID "+execution.HostID)
	}
	hostIDConsequences = append(hostIDConsequences, execution.orphanIngress.Consequences()...)
	if execution.Mode == Reconcile {
		if execution.RuntimePlan != nil {
			hostIDConsequences = append(hostIDConsequences, execution.RuntimePlan.Consequences()...)
		}
	}
	if execution.OrphanIngressDeferred {
		hostIDConsequences = append(hostIDConsequences,
			"restore owner Incus access and inspect deselected public ingress; any discovered route requires a new init approval")
	}
	switch execution.Mode {
	case Configs:
		return append(hostIDConsequences, "refresh in-yard agent instructions and default configs")
	case Reset:
		result := []string{"delete the yard instance and its disk data"}
		for _, step := range execution.Plan.Steps {
			result = execution.appendStageConsequences(result, step)
		}
		return append(hostIDConsequences, result...)
	default:
		result := make([]string, 0, execution.Plan.Pending())
		for _, step := range execution.Plan.Steps {
			if !step.Converged {
				result = execution.appendStageConsequences(result, step)
			}
		}
		return append(hostIDConsequences, result...)
	}
}

func (execution *Execution) appendStageConsequences(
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
	if step.Stage.ID == ports.ReconcileStageSSH && execution.Loaded.Context.ForwardSSHAgent {
		result = append(result, forwardedSSHAgentConsequence)
	}
	return result
}

func (execution *Execution) ActionPlan() (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil {
		return "", domain.ActionDelta{}, errors.New("init execution is required")
	}
	action := domain.ActionID("yard.init.reconcile")
	changed := execution.PowerPaths != nil || execution.Adopting() || execution.LegacyLeftover || execution.ProfileSetup != nil || execution.profileProvisionChanged() || execution.Plan.Pending() != 0 || execution.Bootstrap != nil || execution.HostIDPending || execution.IntegrationSelection != nil || execution.orphanIngress != nil || execution.OrphanIngressDeferred
	switch execution.Mode {
	case Reconcile:
		if execution.HooksOnly() {
			action, changed = "yard.init.project-hooks", execution.HooksApplicable || len(execution.PendingRecords) != 0
		}
	case Configs:
		action = "yard.init.configs"
		changed = execution.ConfigsChanged || execution.Bootstrap != nil || execution.HostIDPending
	case Reset:
		action = "yard.init.reset"
		changed = true
	default:
		return "", domain.ActionDelta{}, errors.New("invalid init mode")
	}
	delta := domain.ActionDelta{Changed: changed}
	if changed {
		delta.Consequences = execution.Consequences()
	}
	return action, delta, nil
}

func (execution *Execution) HooksOnly() bool {
	return execution.PowerPaths == nil && !execution.Adopting() && !execution.LegacyLeftover && execution.ProfileSetup == nil && !execution.profileProvisionChanged() && execution.Mode == Reconcile && execution.Plan.Pending() == 0 &&
		execution.Bootstrap == nil && !execution.HostIDPending && execution.IntegrationSelection == nil && execution.orphanIngress == nil && !execution.OrphanIngressDeferred
}

func (execution *Execution) ActionFacts(action domain.ActionID) string {
	actionLabel, mode, firstPending := "unknown", "unknown", "none"
	switch action {
	case "yard.init.reconcile", "yard.init.project-hooks", "yard.init.configs", "yard.init.reset":
		actionLabel = string(action)
	}
	switch execution.Mode {
	case Reconcile:
		mode = "reconcile"
	case Configs:
		mode = "configs"
	case Reset:
		mode = "reset"
	}
	for _, step := range execution.Plan.Steps {
		if step.Converged {
			continue
		}
		firstPending = "unknown"
		for _, stage := range application.InitStages(execution.Loaded.Context) {
			if step.Stage.ID == stage.ID {
				firstPending = string(stage.ID)
				break
			}
		}
		break
	}
	return fmt.Sprintf("action=%s hooks_only=%t setup=%t provision_changed=%t mode=%s pending=%d first_pending=%s bootstrap=%t host_id_pending=%t selection=%t ingress=%t ingress_deferred=%t",
		actionLabel, execution.HooksOnly(), execution.ProfileSetup != nil, execution.profileProvisionChanged(), mode, execution.Plan.Pending(), firstPending,
		execution.Bootstrap != nil, execution.HostIDPending, execution.IntegrationSelection != nil, execution.orphanIngress != nil, execution.OrphanIngressDeferred)
}

func (execution *Execution) PrintIntegrationWarnings(output io.Writer) {
	for _, warning := range execution.IntegrationWarnings {
		fmt.Fprintf(output, "  Warning: yard %s: %s\n", execution.Loaded.Context.YardName, warning)
	}
}

func (execution *Execution) PrintPlan(output io.Writer) {
	if execution.Mode == Configs {
		fmt.Fprintln(output, "init --configs: refresh agent configuration")
		return
	}
	fmt.Fprintln(output, "\nSubyard init")
	for _, consequence := range integrationAdoptionConsequences(execution.Loaded.Context.YardName, execution.IntegrationAdoption) {
		fmt.Fprintf(output, "  [do  ] %s\n", consequence)
	}
	execution.PrintIntegrationWarnings(output)
	for _, consequence := range execution.orphanIngress.Consequences() {
		fmt.Fprintf(output, "  [do  ] %s\n", consequence)
	}
	if execution.OrphanIngressDeferred {
		fmt.Fprintln(output, "  [do  ] restore owner Incus access and inspect deselected public ingress before continuing")
	}
	for _, step := range execution.Plan.Steps {
		state := "do"
		if step.Converged {
			state = "skip"
		}
		fmt.Fprintf(output, "  [%-4s] %s\n", state, step.Stage.Label)
	}
}

func integrationAdoptionConsequences(yard string, plan IntegrationAdoption) []string {
	result := make([]string, 0, len(plan.Paths))
	for _, path := range plan.Paths {
		result = append(result, fmt.Sprintf("yard %s: take matching legacy path under integration management: %s", yard, path))
	}
	return result
}

func (execution *Execution) RebuildPlatform(service *Service) {
	execution.Platform = service.Open(execution.Loaded, execution.PowerYards)
	execution.ApprovePlatform()
}

// ApprovePlatform hands what this plan approves so far to its platform.
func (execution *Execution) ApprovePlatform() {
	if runtime, ok := execution.Platform.(Platform); ok {
		execution.Platform = runtime.WithInitApproval(execution.Approval())
	}
}

func (execution *Execution) Approval() ports.InitApproval {
	approval := ports.InitApproval{Runtimes: execution.RuntimePlan, Hooks: execution.HookPlan, Persist: execution.ApprovedPersist,
		LegacyIntegrations: execution.IntegrationAdoption.Fingerprint,
		Profile:            execution.RequestedProfile, ProvisionProfile: execution.ProvisionProfile,
		ResourceCommand: execution.ResourceCommand, ResourceArguments: execution.ResourceArguments}
	if execution.Mode == Reset {
		approval.Reset = execution.ResetBaseline.Approval()
	}
	return approval
}

// AuthorizeRoot asks for root before the first change of init when a step is
// known to use it. Root work that shows up later asks right before it.
func (execution *Execution) AuthorizeRoot(ctx context.Context, service *Service, diagnostics io.Writer, operation string) error {
	if execution.Mode == Configs || execution.HooksOnly() {
		return nil
	}
	if err := service.AuthorizeRoot(ctx, diagnostics, operation, execution.RootSteps(ctx, service)); err != nil {
		return err
	}
	if service.Supplied {
		return nil
	}
	execution.RebuildPlatform(service)
	if runtime, ok := execution.Platform.(Platform); ok {
		execution.Platform = runtime.WithRootAuthorization(func(ctx context.Context, why string) error {
			return service.AuthorizeRoot(ctx, diagnostics, operation, []RootStep{{Why: why}})
		})
	}
	return nil
}

// RootStep is a plan step that uses root on the host.
type RootStep struct {
	ID  string
	Why string
	// conditional: an earlier step may still make the root work unnecessary.
	Conditional bool
}

// rootStager is a platform that knows what its stages need root for.
type rootStager interface {
	ports.ReconcileStageRunner
	StageRoot(context.Context, ports.ReconcileStageID) string
}

// RootSteps lists the approved steps that use root in the present state. A
// stage behind an earlier unfinished one is checked first: a converged one is
// left out, and it asks right before its root step if an earlier stage makes it
// necessary.
func (execution *Execution) RootSteps(ctx context.Context, service *Service) []RootStep {
	runtime, ok := execution.Platform.(rootStager)
	if !ok || execution.Mode == Configs || execution.HooksOnly() {
		return nil
	}
	var steps []RootStep
	reset := execution.Mode == Reset
	if reset {
		steps = append(steps, RootStep{ID: "init.reset", Why: "remove the yard"})
	}
	finalize := application.ReconcileStep{Stage: application.FinalizeStage(), Conditional: true}
	finalizes := false // the instance stage leaves a yard that finalize must commit
	for _, step := range append(slices.Clone(execution.Plan.Steps), finalize) {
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
		steps = append(steps, RootStep{ID: id, Why: why, Conditional: conditional})
	}
	return append(steps, service.ProvisionRoot(ctx, execution.Loaded, execution.ProfileProvision)...)
}
