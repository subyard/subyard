package cli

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
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func (service *setupService) prepareInitExecution(
	ctx context.Context,
	loaded config.Loaded,
	request initArguments,
	bootstrap *initBootstrap,
) (*initExecution, error) {
	if err := service.CheckOwner(ctx, loaded, request); err != nil {
		return nil, err
	}
	return service.prepareInitExecutionPlan(ctx, loaded, request, bootstrap, false)
}

func (service *setupService) prepareInitExecutionPlan(ctx context.Context, loaded config.Loaded, request initArguments, bootstrap *initBootstrap, ordinary bool) (*initExecution, error) {
	projectName := loaded.Context.IncusProject
	// Incus further restricts the lowercase names accepted by the setting catalog.
	if len(projectName) < 2 || len(projectName) > 64 || !domain.SafeName(projectName) || strings.ContainsRune(projectName, '_') || projectName[len(projectName)-1] == '-' {
		return nil, fmt.Errorf("invalid effective INCUS_PROJECT %q for yard %q: must use lowercase letters, digits or hyphens, start and end with a letter or digit, and be 2-64 bytes long; set a valid INCUS_PROJECT override", projectName, loaded.Context.YardName)
	}
	mode := request.mode
	baseline, err := captureInitIntegrationBaseline(loaded)
	if err != nil {
		return nil, err
	}
	var selection *initIntegrationSelection
	// The durable release transition owns restricted-role registration bytes and
	// paths until verification. Public init can adopt them after it completes.
	transitionOwnsRegistration := service.ReleaseChild && !loaded.Integrations.AllowsCodingTools
	if mode != initConfigs && !transitionOwnsRegistration {
		loaded, selection, err = service.prepareInitIntegrationSelection(ctx, loaded, bootstrap)
		if err != nil {
			return nil, err
		}
	}
	if mode != initConfigs {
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
	execution := &initExecution{
		requestedProfile: request.profile, loaded: loaded, mode: mode, bootstrap: bootstrap, platform: platform, powerYards: powerYards,
		integrationSelection: selection, integrationBaseline: baseline,
	}
	if execution.configConsent, err = service.ConfigConsent(request.consentFD); err != nil {
		return nil, err
	}
	if mode != initConfigs {
		execution.powerPaths, err = service.Catalog.PlanCommandPowerPathsWrite(loaded, service.BaseEnvironment)
		if err != nil {
			return nil, err
		}
	}
	if runtime, ok := execution.platform.(setup.Platform); ok {
		if mode == initReset {
			execution.resetBaseline, err = service.Teardown().PrepareReset(ctx, loaded)
			if err != nil {
				return nil, err
			}
			execution.teardownResources = execution.resetBaseline.Resources()
		}
		execution.platform = runtime.WithInitApproval(execution.approval())
	}
	if mode == initReconcile && !service.Supplied {
		execution.orphanIngress, err = service.Resources().PrepareOrphanIngress(ctx, loaded)
		if errors.Is(err, resources.ErrOrphanIngressDeferred) {
			execution.orphanIngressDeferred = true
		} else if err != nil {
			return nil, fmt.Errorf("inspect deselected public ingress: %w", err)
		}

	}
	if bootstrap == nil && mode == initReconcile && slices.Equal(baseline.Selection.Requested, loaded.Integrations.Requested) {
		execution.platform, execution.integrationAdoption, err = prepareSetupIntegrationAdoption(ctx, baseline.Selection, execution.platform)
		if err != nil {
			return nil, err
		}
		if runtime, ok := execution.platform.(setup.Platform); ok && loaded.Integrations.AllowsCodingTools {
			execution.integrationWarnings, err = runtime.IntegrationOwnershipNotices(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	execution.hostID, execution.hostIDPending, err = configsync.ResolveHostID(
		loaded.Context.Paths.ConfigHome, loaded.Environment,
	)
	if err != nil {
		return nil, err
	}
	if err := service.prepareYardAdoption(ctx, execution, request, ordinary); err != nil {
		return nil, err
	}
	if mode == initConfigs {
		if err := execution.checkReleaseConfigOwnership(ctx, service); err != nil {
			return nil, err
		}
		converged, err := execution.platform.ConfigsConverged(ctx)
		if err != nil {
			return nil, fmt.Errorf("inspect agent configuration: %w", err)
		}
		execution.configsChanged = !converged
		return execution, nil
	}
	if err := execution.prepareStageObservations(ctx, application.InitStages(loaded.Context), ordinary && service.initBatchEligible(execution), service.Diagnostics); err != nil {
		return nil, err
	}
	if runtime, ok := execution.platform.(setup.Platform); ok {
		// An approved instance repair can temporarily boot an intentionally stopped
		// yard. Capture bounded conditional hooks before that prerequisite runs.
		unavailable := len(execution.plan.Steps) != 0 && !execution.plan.Steps[0].Converged
		temporaryPower := slices.ContainsFunc(execution.approvedPlan.Steps, func(step application.ReconcileStep) bool {
			return step.Stage.ID == ports.ReconcileStageInstance && !step.Converged
		})
		execution.hookPlan, err = runtime.PrepareProjectHooks(ctx, unavailable || mode == initReset, temporaryPower)
		if err != nil {
			return nil, err
		}
		store, err := state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
		if err != nil {
			return nil, err
		}
		execution.hookProjects, err = store.List(ctx)
		if err != nil {
			return nil, err
		}
		execution.hookPlan.CaptureOwnerProjects(execution.hookProjects)
		runtime = runtime.WithHookPlan(execution.hookPlan)
		if err := runtime.PrepareProjectMetadata(ctx); err != nil {
			return nil, err
		}
		execution.platform = runtime
	}
	// While the Incus stage needs repair no runtime is observed now; every
	// recorded owner is planned for conditional retirement, which observes it
	// afresh after the repair.
	if len(execution.plan.Steps) == 0 || execution.plan.Steps[0].Converged {
		execution.pendingRecords, execution.refreshingRecords, err = execution.pendingRecordStates(ctx, service)
	} else if loaded.Context.AccessKind == domain.AccessLocal {
		execution.refreshingRecords, err = service.PendingRecords(loaded.Context)
	}
	if err != nil {
		return nil, err
	}
	if execution.hooksOnly() {
		execution.hooksApplicable, err = execution.projectHooksApplicable(ctx, service, true)
		if err != nil {
			return nil, err
		}
	}
	if execution.plan.Pending() != 0 || bootstrap != nil {
		if err := execution.platform.Preflight(ctx, mode == initReset); err != nil {
			return nil, fmt.Errorf("host preflight failed: %w", err)
		}
	}
	return execution, nil
}

func (execution *initExecution) prepareStageObservations(ctx context.Context, stages []application.ReconcileStage, batchReady bool, diagnostics io.Writer) error {
	runtime, nativeRuntime := execution.platform.(setup.Platform)
	runtimeStage := slices.IndexFunc(stages, func(stage application.ReconcileStage) bool { return stage.ID == ports.ReconcileStageProfileRuntimes })
	prepareRuntimeStage := nativeRuntime && execution.mode != initReset && runtimeStage > 0 && runtimeStage == len(stages)-1 && stages[runtimeStage].Label != ""
	planningStages := stages
	if prepareRuntimeStage {
		planningStages = stages[:len(stages)-1]
	}
	// The network-policy stage is planned once: its observation, its
	// disclosure and its refusals. A conditional stage or a reset refuses
	// only a foreign port on the yard's bridge.
	observations := map[ports.ReconcileStageID]ports.ReconcileStageObservation{}
	var stageRefusal, bridgeRefusal error
	execution.networkStage, execution.networkStageErr = yardnetwork.StagePlan{}, nil
	if nativeRuntime && runtime.HasNetworkPolicy() {
		execution.networkStage, execution.networkStageErr = runtime.NetworkStage(ctx)
		if execution.networkStageErr == nil {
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
	if execution.mode == initReset {
		execution.plan.Steps = make([]application.ReconcileStep, 0, len(stages))
		for _, stage := range stages {
			execution.plan.Steps = append(execution.plan.Steps, application.ReconcileStep{Stage: stage, Conditional: true})
		}
	} else {
		var err error
		var runner ports.ReconcileStageRunner = execution.platform
		if batchReady {
			runner = initReadyStageObserver(ctx, runtime, execution.loaded.Context, diagnostics, planningStages, observations)
		}
		execution.plan, err = (application.Reconciler{Stages: planningStages, Runner: runner}).PlanObserved(ctx, observations)
		if err != nil {
			return domain.CollectRefusals(err, stageErr(bridgeRefusal))
		}
	}
	if slices.ContainsFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
		return step.Stage.ID == ports.ReconcileStageNetworkPolicy && !step.Conditional
	}) {
		bridgeRefusal = stageRefusal
	}
	// Every other assessment still runs: init reports all its refusals.
	networkRefusal := stageErr(bridgeRefusal)
	execution.approvedFinalize = application.ReconcilePlan{Steps: []application.ReconcileStep{{Stage: application.FinalizeStage(), Conditional: true}}}
	if nativeRuntime {
		unavailable := len(execution.plan.Steps) != 0 && !execution.plan.Steps[0].Converged
		dependent := slices.ContainsFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
			return step.Stage.ID == ports.ReconcileStageProvision && !step.Converged
		})
		var err error
		execution.runtimePlan, err = runtime.PrepareProfileRuntimes(ctx, unavailable, execution.mode == initReset, dependent)
		if err != nil {
			if prepareRuntimeStage && execution.plan.Pending() == 0 {
				err = fmt.Errorf("check init stage %q: %w", ports.ReconcileStageProfileRuntimes, err)
			}
			return domain.CollectRefusals(networkRefusal, err)
		}
		if prepareRuntimeStage {
			step := application.ReconcileStep{Stage: stages[len(stages)-1], Conditional: execution.plan.Pending() != 0}
			if !step.Conditional {
				step.Converged = runtime.PreparedProfileRuntimesConverged(execution.runtimePlan)
			}
			execution.plan.Steps = append(execution.plan.Steps, step)
		}
		if err := execution.assessExtrasDetach(ctx, runtime); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		if err := execution.assessRouteRemoval(ctx, runtime); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		if err := domain.CollectRefusals(networkRefusal, execution.recordNetworkStage(runtime)); err != nil {
			return err
		}
		if err := domain.CollectRefusals(execution.assessHostPackages(runtime), execution.assessBridgeConversion(ctx, runtime)); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		execution.platform = runtime.WithRuntimePlan(execution.runtimePlan)
	}
	if networkRefusal != nil {
		return networkRefusal
	}
	execution.approvedPlan = application.ReconcilePlan{Steps: slices.Clone(execution.plan.Steps)}
	return nil
}

func prepareSetupIntegrationAdoption(ctx context.Context, selection config.IntegrationSelection, platform ports.InitPlatform) (ports.InitPlatform, setup.IntegrationAdoption, error) {
	runtime, ok := platform.(setup.Platform)
	if !ok || !setup.AdoptsIntegrations(selection) {
		return platform, setup.IntegrationAdoption{}, nil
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
func (execution *initExecution) pendingRecordStates(ctx context.Context, service *setupService) (resolved, refreshing []string, err error) {
	if execution.loaded.Context.AccessKind != domain.AccessLocal {
		return nil, nil, nil
	}
	owners, err := service.PendingRecords(execution.loaded.Context)
	if err != nil || len(owners) == 0 {
		return nil, nil, err
	}
	observer, ok := execution.platform.(profileRuntimeObserver)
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
func (execution *initExecution) resolvedPendingRecords(ctx context.Context, service *setupService) ([]string, error) {
	resolved, _, err := execution.pendingRecordStates(ctx, service)
	return resolved, err
}

func (execution *initExecution) projectHooksApplicable(ctx context.Context, service *setupService, allowNoWork bool) (bool, error) {
	if allowNoWork && execution.hookPlan != nil && execution.hookPlan.NoProjectHookWork() {
		return false, nil
	}
	return execution.platform.ProjectHooksApplicable(ctx)
}

func (execution *initExecution) refreshAssessment(ctx context.Context, service *setupService) error {
	if execution == nil {
		return errors.New("init execution is required")
	}
	if err := execution.checkRegistration(ctx, service, false); err != nil {
		return err
	}
	if err := execution.checkHookProjects(ctx); err != nil {
		return err
	}
	if err := execution.checkNativePlans(ctx, true); err != nil {
		return err
	}
	if err := execution.profileSetup.check(); err != nil {
		return err
	}
	if err := execution.checkIntegrationAdoption(ctx); err != nil {
		return err
	}
	hostID, pending, err := configsync.ResolveHostID(
		execution.loaded.Context.Paths.ConfigHome, execution.loaded.Environment,
	)
	if err != nil {
		return err
	}
	if hostID != execution.hostID {
		return fmt.Errorf("%w: owner HostID changed after planning", domain.ErrPlanStale)
	}
	execution.hostID = hostID
	execution.hostIDPending = pending
	switch execution.mode {
	case initConfigs:
		converged, err := execution.platform.ConfigsConverged(ctx)
		if err != nil {
			return fmt.Errorf("inspect agent configuration: %w", err)
		}
		execution.configsChanged = !converged
	case initReconcile:
		stages := application.InitStages(execution.loaded.Context)
		approved := execution.approvedPlan
		runtime, native := execution.platform.(setup.Platform)
		reuseRuntime := native && execution.runtimePlan != nil && len(approved.Steps) == len(stages) &&
			stages[len(stages)-1].ID == ports.ReconcileStageProfileRuntimes &&
			approved.Steps[len(stages)-1].Stage == stages[len(stages)-1] &&
			!(approved.Steps[len(stages)-1].Converged && approved.Steps[len(stages)-1].Conditional)
		if reuseRuntime {
			stages = stages[:len(stages)-1]
			approved.Steps = approved.Steps[:len(approved.Steps)-1]
		}
		var runner ports.ReconcileStageRunner = execution.platform
		boundary, _ := ctx.Value(initExecutionLockKey{}).(*initExecutionBoundary)
		if service.initBatchEligible(execution) && boundary != nil && boundary.active && boundary.execution == execution && execution.hooksOnly() &&
			slices.EqualFunc(approved.Steps, stages, func(step application.ReconcileStep, stage application.ReconcileStage) bool {
				return step.Stage == stage && step.Converged && !step.Conditional
			}) {
			runner = initReadyStageObserver(ctx, runtime, execution.loaded.Context, service.Diagnostics, stages, nil)
		}
		plan, err := (application.Reconciler{
			Stages: stages, Runner: runner,
		}).RefreshApproved(ctx, approved)
		if err != nil {
			return err
		}
		if reuseRuntime {
			stage := application.InitStages(execution.loaded.Context)[len(stages)]
			plan.Steps = append(plan.Steps, application.ReconcileStep{Stage: stage,
				Converged: plan.Pending() == 0 && runtime.CheckedProfileRuntimesConverged(execution.runtimePlan), Conditional: plan.Pending() != 0})
		}
		execution.plan = plan
		if execution.hooksOnly() {
			boundary, _ := ctx.Value(initExecutionLockKey{}).(*initExecutionBoundary)
			locked := boundary != nil && boundary.active && boundary.execution == execution
			execution.hooksApplicable, err = execution.projectHooksApplicable(ctx, service, locked)
			if err != nil {
				return err
			}
		}
	case initReset:
	default:
		return errors.New("invalid init mode")
	}
	return nil
}

func (execution *initExecution) checkNativePlans(ctx context.Context, beforeWrites bool) error {
	runtime, ok := execution.platform.(setup.Platform)
	if !ok {
		return nil
	}

	if err := runtime.CheckProfileRuntimePlan(ctx); err != nil {
		return err
	}
	return runtime.CheckProjectHookPlan(ctx, beforeWrites)
}

func (execution *initExecution) checkHookProjects(ctx context.Context) error {
	if execution.hookPlan == nil {
		return nil
	}
	store, err := state.OpenProjectsReadOnly(execution.loaded.Context.Paths.StateDir)
	if err != nil {
		return err
	}
	records, err := store.List(ctx)
	if err != nil {
		return err
	}
	if appoperation.StateDigest(records) != appoperation.StateDigest(execution.hookProjects) {
		return fmt.Errorf("%w: captured project hook owner records changed", domain.ErrPlanStale)
	}
	return nil
}

func (execution *initExecution) checkIntegrationAdoption(ctx context.Context) error {
	if execution.integrationAdoption.Fingerprint == "" {
		return nil
	}
	runtime, ok := execution.platform.(setup.Platform)
	if !ok {
		return errors.New("legacy integration adoption runtime is unavailable")
	}
	plan, err := runtime.LegacyIntegrations(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
	}
	if plan.Fingerprint != execution.integrationAdoption.Fingerprint {
		return fmt.Errorf("%w: legacy integration adoption changed after planning", domain.ErrPlanStale)
	}
	return nil
}

// Release activation must enroll legacy wiring before its config-only child can
// replace files. Ordinary explicit config refresh keeps its existing contract.
func (execution *initExecution) checkReleaseConfigOwnership(ctx context.Context, service *setupService) error {
	if !service.ReleaseChild {
		return nil
	}
	if runtime, ok := execution.platform.(setup.Platform); ok {
		if _, err := runtime.LegacyIntegrations(ctx); err != nil {
			return fmt.Errorf("cannot refresh release configs before integration ownership is established: %w", err)
		}
	}
	return nil
}

// checkInputs refuses changed owner configuration; a plan without a capture
// has none.
func (execution *initExecution) checkInputs(ctx context.Context, locked bool) error {
	if execution.inputBaseline == nil {
		return nil
	}
	return execution.inputBaseline.Check(ctx, locked)
}
