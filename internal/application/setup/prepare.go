package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func (service *Service) Prepare(
	ctx context.Context,
	loaded config.Loaded,
	request Request,
	bootstrap *Draft,
) (*Execution, error) {
	if err := service.CheckOwner(ctx, loaded, request); err != nil {
		return nil, err
	}
	return service.PreparePlan(ctx, loaded, request, bootstrap, false)
}

func (service *Service) PreparePlan(ctx context.Context, loaded config.Loaded, request Request, bootstrap *Draft, ordinary bool) (*Execution, error) {
	projectName := loaded.Context.IncusProject
	// Incus further restricts the lowercase names accepted by the setting catalog.
	if len(projectName) < 2 || len(projectName) > 64 || !domain.SafeName(projectName) || strings.ContainsRune(projectName, '_') || projectName[len(projectName)-1] == '-' {
		return nil, fmt.Errorf("invalid effective INCUS_PROJECT %q for yard %q: must use lowercase letters, digits or hyphens, start and end with a letter or digit, and be 2-64 bytes long; set a valid INCUS_PROJECT override", projectName, loaded.Context.YardName)
	}
	mode := request.Mode
	baseline, err := CaptureIntegrationBaseline(loaded)
	if err != nil {
		return nil, err
	}
	var selection *integrationSelection
	// The durable release transition owns restricted-role registration bytes and
	// paths until verification. Public init can adopt them after it completes.
	transitionOwnsRegistration := service.ReleaseChild && !loaded.Integrations.AllowsCodingTools
	if mode != Configs && !transitionOwnsRegistration {
		loaded, selection, err = service.PrepareIntegrationSelection(ctx, loaded, bootstrap)
		if err != nil {
			return nil, err
		}
	}
	if mode != Configs {
		if selectionErr := service.CheckSandbox(loaded.Environment["BWRAP_APPARMOR"], loaded.Environment["CODING_TOOL_INTEGRATIONS"]); selectionErr != nil {
			_, provisionErr := service.Open(loaded, nil).CheckStage(ctx, ports.ReconcileStageProvision)
			if errors.Is(provisionErr, selectionErr) {
				return nil, provisionErr
			}
			return nil, domain.CollectRefusals(selectionErr, provisionErr)
		}
	}
	var powerYards []domain.Context
	if !service.Supplied {
		powerYards, err = service.Peers(loaded, false)
		if err != nil {
			return nil, err
		}
	}
	platform := service.Open(loaded, powerYards)
	execution := &Execution{
		RequestedProfile: request.Profile, Loaded: loaded, Mode: mode, Bootstrap: bootstrap, Platform: platform, PowerYards: powerYards,
		IntegrationSelection: selection, IntegrationBaseline: baseline,
	}
	if execution.configConsent, err = service.ConfigConsent(request.ConsentFD); err != nil {
		return nil, err
	}
	if mode != Configs {
		execution.PowerPaths, err = service.Catalog.PlanCommandPowerPathsWrite(loaded, service.BaseEnvironment)
		if err != nil {
			return nil, err
		}
	}
	if runtime, ok := execution.Platform.(Platform); ok {
		if mode == Reset {
			execution.ResetBaseline, err = service.Teardown().PrepareReset(ctx, loaded)
			if err != nil {
				return nil, err
			}
			execution.TeardownResources = execution.ResetBaseline.Resources()
		}
		execution.Platform = runtime.WithInitApproval(execution.Approval())
	}
	if mode == Reconcile && !service.Supplied {
		execution.orphanIngress, err = service.Resources().PrepareOrphanIngress(ctx, loaded)
		if errors.Is(err, resources.ErrOrphanIngressDeferred) {
			execution.OrphanIngressDeferred = true
		} else if err != nil {
			return nil, fmt.Errorf("inspect deselected public ingress: %w", err)
		}

	}
	if bootstrap == nil && mode == Reconcile && slices.Equal(baseline.Selection.Requested, loaded.Integrations.Requested) {
		execution.Platform, execution.IntegrationAdoption, err = AdoptIntegrations(ctx, baseline.Selection, execution.Platform)
		if err != nil {
			return nil, err
		}
		if runtime, ok := execution.Platform.(Platform); ok && loaded.Integrations.AllowsCodingTools {
			execution.IntegrationWarnings, err = runtime.IntegrationOwnershipNotices(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	execution.HostID, execution.HostIDPending, err = configsync.ResolveHostID(
		loaded.Context.Paths.ConfigHome, loaded.Environment,
	)
	if err != nil {
		return nil, err
	}
	if err := service.PrepareAdoption(ctx, execution, request, ordinary); err != nil {
		return nil, err
	}
	if mode == Configs {
		if err := execution.checkReleaseConfigOwnership(ctx, service); err != nil {
			return nil, err
		}
		converged, err := execution.Platform.ConfigsConverged(ctx)
		if err != nil {
			return nil, fmt.Errorf("inspect agent configuration: %w", err)
		}
		execution.ConfigsChanged = !converged
		return execution, nil
	}
	if err := execution.PrepareStageObservations(ctx, application.InitStages(loaded.Context), ordinary && service.BatchEligible(execution), service.Diagnostics); err != nil {
		return nil, err
	}
	if runtime, ok := execution.Platform.(Platform); ok {
		// An approved instance repair can temporarily boot an intentionally stopped
		// yard. Capture bounded conditional hooks before that prerequisite runs.
		unavailable := len(execution.Plan.Steps) != 0 && !execution.Plan.Steps[0].Converged
		temporaryPower := slices.ContainsFunc(execution.ApprovedPlan.Steps, func(step application.ReconcileStep) bool {
			return step.Stage.ID == ports.ReconcileStageInstance && !step.Converged
		})
		execution.HookPlan, err = runtime.PrepareProjectHooks(ctx, unavailable || mode == Reset, temporaryPower)
		if err != nil {
			return nil, err
		}
		store, err := state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
		if err != nil {
			return nil, err
		}
		execution.HookProjects, err = store.List(ctx)
		if err != nil {
			return nil, err
		}
		execution.HookPlan.CaptureOwnerProjects(execution.HookProjects)
		runtime = runtime.WithHookPlan(execution.HookPlan)
		if err := runtime.PrepareProjectMetadata(ctx); err != nil {
			return nil, err
		}
		execution.Platform = runtime
	}
	// While the Incus stage needs repair no runtime is observed now; every
	// recorded owner is planned for conditional retirement, which observes it
	// afresh after the repair.
	if len(execution.Plan.Steps) == 0 || execution.Plan.Steps[0].Converged {
		execution.PendingRecords, execution.refreshingRecords, err = execution.pendingRecordStates(ctx, service)
	} else if loaded.Context.AccessKind == domain.AccessLocal {
		execution.refreshingRecords, err = service.PendingRecords(loaded.Context)
	}
	if err != nil {
		return nil, err
	}
	if execution.HooksOnly() {
		execution.HooksApplicable, err = execution.ProjectHooksApplicable(ctx, service, true)
		if err != nil {
			return nil, err
		}
	}
	if execution.Plan.Pending() != 0 || bootstrap != nil {
		if err := execution.Platform.Preflight(ctx, mode == Reset); err != nil {
			return nil, fmt.Errorf("host preflight failed: %w", err)
		}
	}
	return execution, nil
}

func (execution *Execution) PrepareStageObservations(ctx context.Context, stages []application.ReconcileStage, batchReady bool, diagnostics io.Writer) error {
	runtime, nativeRuntime := execution.Platform.(Platform)
	runtimeStage := slices.IndexFunc(stages, func(stage application.ReconcileStage) bool { return stage.ID == ports.ReconcileStageProfileRuntimes })
	prepareRuntimeStage := nativeRuntime && execution.Mode != Reset && runtimeStage > 0 && runtimeStage == len(stages)-1 && stages[runtimeStage].Label != ""
	planningStages := stages
	if prepareRuntimeStage {
		planningStages = stages[:len(stages)-1]
	}
	// The network-policy stage is planned once: its observation, its
	// disclosure and its refusals. A conditional stage or a reset refuses
	// only a foreign port on the yard's bridge.
	observations := map[ports.ReconcileStageID]ports.ReconcileStageObservation{}
	var stageRefusal, bridgeRefusal error
	execution.networkStage, execution.NetworkStageErr = yardnetwork.StagePlan{}, nil
	if nativeRuntime && runtime.HasNetworkPolicy() {
		execution.networkStage, execution.NetworkStageErr = runtime.NetworkStage(ctx)
		if execution.NetworkStageErr == nil {
			converged, err := runtime.NetworkStageConverged(ctx, execution.networkStage)
			observations[ports.ReconcileStageNetworkPolicy] = ports.ReconcileStageObservation{Converged: converged && err == nil}
			stageRefusal, bridgeRefusal = err, execution.networkStage.Bridge
		}
	}
	stageErr := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("check init stage %q: %w", ports.ReconcileStageNetworkPolicy, err)
	}
	if execution.Mode == Reset {
		execution.Plan.Steps = make([]application.ReconcileStep, 0, len(stages))
		for _, stage := range stages {
			execution.Plan.Steps = append(execution.Plan.Steps, application.ReconcileStep{Stage: stage, Conditional: true})
		}
	} else {
		var err error
		var runner ports.ReconcileStageRunner = execution.Platform
		if batchReady {
			runner = NewStageObserver(ctx, runtime, execution.Loaded.Context, diagnostics, planningStages, observations)
		}
		execution.Plan, err = (application.Reconciler{Stages: planningStages, Runner: runner}).PlanObserved(ctx, observations)
		if err != nil {
			return domain.CollectRefusals(err, stageErr(bridgeRefusal))
		}
	}
	if slices.ContainsFunc(execution.Plan.Steps, func(step application.ReconcileStep) bool {
		return step.Stage.ID == ports.ReconcileStageNetworkPolicy && !step.Conditional
	}) {
		bridgeRefusal = stageRefusal
	}
	// Every other assessment still runs: init reports all its refusals.
	networkRefusal := stageErr(bridgeRefusal)
	execution.approvedFinalize = application.ReconcilePlan{Steps: []application.ReconcileStep{{Stage: application.FinalizeStage(), Conditional: true}}}
	if nativeRuntime {
		unavailable := len(execution.Plan.Steps) != 0 && !execution.Plan.Steps[0].Converged
		dependent := slices.ContainsFunc(execution.Plan.Steps, func(step application.ReconcileStep) bool {
			return step.Stage.ID == ports.ReconcileStageProvision && !step.Converged
		})
		var err error
		execution.RuntimePlan, err = runtime.PrepareProfileRuntimes(ctx, unavailable, execution.Mode == Reset, dependent)
		if err != nil {
			if prepareRuntimeStage && execution.Plan.Pending() == 0 {
				err = fmt.Errorf("check init stage %q: %w", ports.ReconcileStageProfileRuntimes, err)
			}
			return domain.CollectRefusals(networkRefusal, err)
		}
		if prepareRuntimeStage {
			step := application.ReconcileStep{Stage: stages[len(stages)-1], Conditional: execution.Plan.Pending() != 0}
			if !step.Conditional {
				step.Converged = runtime.PreparedProfileRuntimesConverged(execution.RuntimePlan)
			}
			execution.Plan.Steps = append(execution.Plan.Steps, step)
		}
		if err := execution.AssessExtrasDetach(ctx, runtime); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		if err := execution.assessRouteRemoval(ctx, runtime); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		if err := domain.CollectRefusals(networkRefusal, execution.RecordNetworkStage(runtime)); err != nil {
			return err
		}
		if err := domain.CollectRefusals(execution.AssessHostPackages(runtime), execution.AssessBridgeConversion(ctx, runtime)); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		execution.Platform = runtime.WithRuntimePlan(execution.RuntimePlan)
	}
	if networkRefusal != nil {
		return networkRefusal
	}
	execution.ApprovedPlan = application.ReconcilePlan{Steps: slices.Clone(execution.Plan.Steps)}
	return nil
}

func AdoptIntegrations(ctx context.Context, selection config.IntegrationSelection, platform ports.InitPlatform) (ports.InitPlatform, IntegrationAdoption, error) {
	runtime, ok := platform.(Platform)
	if !ok || !AdoptsIntegrations(selection) {
		return platform, IntegrationAdoption{}, nil
	}
	return runtime.PrepareLegacyIntegrationAdoption(ctx)
}

// profileRuntimeObserver observes one profile runtime afresh.
type profileRuntimeObserver interface {
	ProfileRuntimeObservation(ctx context.Context, activationID string) (ports.RuntimeObservation, error)
}

// pendingRecordStates sorts this yard's pending activation records by a fresh
// observation of their owner runtime: resolved owners are current or absent;
// refreshing owners are stale, so this init applies them and their
// record goes only if they then converge. A deferred owner (a stopped yard or an
// Incus this init still has to repair) was not observed; its record stays.
func (execution *Execution) pendingRecordStates(ctx context.Context, service *Service) (resolved, refreshing []string, err error) {
	if execution.Loaded.Context.AccessKind != domain.AccessLocal {
		return nil, nil, nil
	}
	owners, err := service.PendingRecords(execution.Loaded.Context)
	if err != nil || len(owners) == 0 {
		return nil, nil, err
	}
	observer, ok := execution.Platform.(profileRuntimeObserver)
	if !ok {
		return nil, nil, nil
	}
	var refusals []error
	for _, owner := range owners {
		observation, err := observer.ProfileRuntimeObservation(ctx, owner)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("observe profile runtime %s for its pending activation record: %w", owner, err))
			continue
		}
		switch observation.State {
		case ports.RuntimeStateCurrent, ports.RuntimeStateAbsent:
			resolved = append(resolved, owner)
		case ports.RuntimeStateStale:
			refreshing = append(refreshing, owner)
		}
	}
	// Every owner's failure is reported, not only the first.
	if err := domain.CollectRefusals(refusals...); err != nil {
		return nil, nil, err
	}
	return resolved, refreshing, nil
}

// resolvedPendingRecords are the records whose owner runtime a fresh
// observation shows current or absent.
func (execution *Execution) resolvedPendingRecords(ctx context.Context, service *Service) ([]string, error) {
	resolved, _, err := execution.pendingRecordStates(ctx, service)
	return resolved, err
}

func (execution *Execution) ProjectHooksApplicable(ctx context.Context, service *Service, allowNoWork bool) (bool, error) {
	if allowNoWork && execution.HookPlan != nil && execution.HookPlan.NoProjectHookWork() {
		return false, nil
	}
	return execution.Platform.ProjectHooksApplicable(ctx)
}

func (execution *Execution) RefreshAssessment(ctx context.Context, service *Service) error {
	if execution == nil {
		return errors.New("init execution is required")
	}
	if err := execution.checkRegistration(ctx, service, false); err != nil {
		return err
	}
	if err := execution.checkHookProjects(ctx); err != nil {
		return err
	}
	if err := execution.CheckNativePlans(ctx, true); err != nil {
		return err
	}
	if err := execution.ProfileSetup.Check(); err != nil {
		return err
	}
	if err := execution.checkIntegrationAdoption(ctx); err != nil {
		return err
	}
	hostID, pending, err := configsync.ResolveHostID(
		execution.Loaded.Context.Paths.ConfigHome, execution.Loaded.Environment,
	)
	if err != nil {
		return err
	}
	if hostID != execution.HostID {
		return fmt.Errorf("%w: owner HostID changed after planning", domain.ErrPlanStale)
	}
	execution.HostID = hostID
	execution.HostIDPending = pending
	switch execution.Mode {
	case Configs:
		converged, err := execution.Platform.ConfigsConverged(ctx)
		if err != nil {
			return fmt.Errorf("inspect agent configuration: %w", err)
		}
		execution.ConfigsChanged = !converged
	case Reconcile:
		stages := application.InitStages(execution.Loaded.Context)
		approved := execution.ApprovedPlan
		runtime, native := execution.Platform.(Platform)
		reuseRuntime := native && execution.RuntimePlan != nil && len(approved.Steps) == len(stages) &&
			stages[len(stages)-1].ID == ports.ReconcileStageProfileRuntimes &&
			approved.Steps[len(stages)-1].Stage == stages[len(stages)-1] &&
			!(approved.Steps[len(stages)-1].Converged && approved.Steps[len(stages)-1].Conditional)
		if reuseRuntime {
			stages = stages[:len(stages)-1]
			approved.Steps = approved.Steps[:len(approved.Steps)-1]
		}
		var runner ports.ReconcileStageRunner = execution.Platform
		boundary, _ := ctx.Value(boundaryKey{}).(*boundaryState)
		if service.BatchEligible(execution) && boundary != nil && boundary.active && boundary.execution == execution && execution.HooksOnly() &&
			slices.EqualFunc(approved.Steps, stages, func(step application.ReconcileStep, stage application.ReconcileStage) bool {
				return step.Stage == stage && step.Converged && !step.Conditional
			}) {
			runner = NewStageObserver(ctx, runtime, execution.Loaded.Context, service.Diagnostics, stages, nil)
		}
		plan, err := (application.Reconciler{
			Stages: stages, Runner: runner,
		}).RefreshApproved(ctx, approved)
		if err != nil {
			return err
		}
		if reuseRuntime {
			stage := application.InitStages(execution.Loaded.Context)[len(stages)]
			plan.Steps = append(plan.Steps, application.ReconcileStep{Stage: stage,
				Converged: plan.Pending() == 0 && runtime.CheckedProfileRuntimesConverged(execution.RuntimePlan), Conditional: plan.Pending() != 0})
		}
		execution.Plan = plan
		if execution.HooksOnly() {
			boundary, _ := ctx.Value(boundaryKey{}).(*boundaryState)
			locked := boundary != nil && boundary.active && boundary.execution == execution
			execution.HooksApplicable, err = execution.ProjectHooksApplicable(ctx, service, locked)
			if err != nil {
				return err
			}
		}
	case Reset:
	default:
		return errors.New("invalid init mode")
	}
	return nil
}

func (execution *Execution) CheckNativePlans(ctx context.Context, beforeWrites bool) error {
	runtime, ok := execution.Platform.(Platform)
	if !ok {
		return nil
	}

	if err := runtime.CheckProfileRuntimePlan(ctx); err != nil {
		return err
	}
	return runtime.CheckProjectHookPlan(ctx, beforeWrites)
}

func (execution *Execution) checkHookProjects(ctx context.Context) error {
	if execution.HookPlan == nil {
		return nil
	}
	store, err := state.OpenProjectsReadOnly(execution.Loaded.Context.Paths.StateDir)
	if err != nil {
		return err
	}
	records, err := store.List(ctx)
	if err != nil {
		return err
	}
	if appoperation.StateDigest(records) != appoperation.StateDigest(execution.HookProjects) {
		return fmt.Errorf("%w: captured project hook owner records changed", domain.ErrPlanStale)
	}
	return nil
}

func (execution *Execution) checkIntegrationAdoption(ctx context.Context) error {
	if execution.IntegrationAdoption.Fingerprint == "" {
		return nil
	}
	runtime, ok := execution.Platform.(Platform)
	if !ok {
		return errors.New("legacy integration adoption runtime is unavailable")
	}
	plan, err := runtime.LegacyIntegrations(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
	}
	if plan.Fingerprint != execution.IntegrationAdoption.Fingerprint {
		return fmt.Errorf("%w: legacy integration adoption changed after planning", domain.ErrPlanStale)
	}
	return nil
}

// Release activation must enroll legacy wiring before its config-only child can
// replace files. Ordinary explicit config refresh keeps its existing contract.
func (execution *Execution) checkReleaseConfigOwnership(ctx context.Context, service *Service) error {
	if !service.ReleaseChild {
		return nil
	}
	if runtime, ok := execution.Platform.(Platform); ok {
		if _, err := runtime.LegacyIntegrations(ctx); err != nil {
			return fmt.Errorf("cannot refresh release configs before integration ownership is established: %w", err)
		}
	}
	return nil
}

// checkInputs refuses changed owner configuration; a plan without a capture
// has none.
func (execution *Execution) checkInputs(ctx context.Context, locked bool) error {
	if execution.InputBaseline == nil {
		return nil
	}
	return execution.InputBaseline.Check(ctx, locked)
}
