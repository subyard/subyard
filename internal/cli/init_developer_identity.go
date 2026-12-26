package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Subyard/Subyard/internal/state"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
)

// identityInit is an init of a registered yard whose account may differ from
// the configured one.
type identityInit struct {
	loaded  config.Loaded
	request initArguments
	// ordinary prepares the init itself, and continued the one that follows an
	// account prerequisite without asking again.
	ordinary, continued func(context.Context) (*initOperation, error)
	// admit refuses to resume a pending rename with changed inputs.
	admit func(context.Context) error
}

// prepareIdentityRename is a private prerequisite of the same approved
// init operation. It never creates a second confirmation or authorizes a child
// operation. Ordinary observations are discarded and rebuilt after the rename.
// A nil operation says that no account is to be renamed.
func (service *setupService) prepareIdentityRename(ctx context.Context, init identityInit) (*initOperation, error) {
	loaded, request := init.loaded, init.request
	if service.Supplied || service.ReleaseChild {
		return nil, nil
	}
	runtime := service.Open(loaded, nil).(setup.Platform)
	if identityInspectionWithoutIncus(ctx, runtime, loaded.Context) {
		return nil, nil
	}
	markerPath := config.DeveloperIdentityMarkerPath(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
	if _, err := os.Lstat(loaded.Context.Paths.ConfigHome); os.IsNotExist(err) {
		return nil, nil
	}
	markerBefore, err := config.ReadPersistentFileSnapshot(loaded.Context.Paths.ConfigHome, markerPath)
	if err != nil {
		return nil, err
	}
	plain := request.mode == initReconcile && request.profile == "" && !request.adopt
	if !plain && !markerBefore.Exists {
		// Only plain init renames. Other modes keep their own account handling
		// and must not depend on reading the guest; a pending rename still fences them.
		return nil, nil
	}
	var identity setup.IdentityPlan
	if markerBefore.Exists {
		var marker config.DeveloperIdentityMarker
		if err := json.Unmarshal(markerBefore.Content, &marker); err != nil {
			return nil, err
		}
		identity, err = runtime.PrepareDeveloperIdentityProof(ctx, marker.Proof, marker.Identity)
	} else {
		identity, err = runtime.PrepareDeveloperIdentity(ctx)
	}
	if err != nil {
		return nil, err
	}
	if identity == nil {
		if !markerBefore.Exists {
			return nil, nil
		}
		if err := init.admit(ctx); err != nil {
			return nil, err
		}
		var completed config.DeveloperIdentityMarker
		if err := json.Unmarshal(markerBefore.Content, &completed); err != nil {
			return nil, err
		}
		if err := runtime.VerifyCompletedDeveloperIdentity(ctx, completed.Proof, completed.Identity); err != nil {
			return nil, err
		}
		ordinary, err := init.ordinary(ctx)
		if err != nil {
			return nil, err
		}
		run := ordinary.execute
		ordinary.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
			if err := runtime.VerifyCompletedDeveloperIdentity(ctx, completed.Proof, completed.Identity); err != nil {
				return domain.AdapterResult{}, err
			}
			if err := service.PublishIdentityHint(ctx, loaded); err != nil {
				return domain.AdapterResult{}, err
			}
			if err := config.RemovePersistentFileSnapshot(loaded.Context.Paths.ConfigHome, markerPath, markerBefore); err != nil {
				return domain.AdapterResult{}, err
			}
			return run(ctx, orchestrator, diagnostics)
		}
		return ordinary, nil
	}
	if !plain {
		return nil, fmt.Errorf("developer identity transition requires plain init")
	}
	peers, err := service.Peers(loaded, false)
	if err != nil {
		return nil, err
	}
	inputs, err := service.CaptureInputs(loaded, "", peers)
	if err != nil {
		return nil, err
	}
	store, err := state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
	if err != nil {
		return nil, err
	}
	projects, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	execution, hookRuntime, err := service.deferredInitExecution(ctx, loaded, request, runtime, peers, projects, false)
	if err != nil {
		return nil, err
	}
	if loaded.Integrations.AllowsCodingTools {
		execution.integrationWarnings, err = identity.IntegrationOwnershipNotices(ctx)
		if err != nil {
			return nil, err
		}
	}
	steps := execution.operationSteps()
	target := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
	steps = identityPrerequisiteSteps(steps, target, identity.Description())
	binding := identity.Binding()
	releaseBinding, err := identityReleaseBinding(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	marker := config.DeveloperIdentityMarker{Schema: 1, Yard: loaded.Context.YardName, Inputs: inputs.Binding(), Identity: binding, Release: releaseBinding, Proof: identity.CompletionProof()}
	markerContent, err := json.Marshal(marker)
	if err != nil {
		return nil, err
	}
	if markerBefore.Exists {
		var existing config.DeveloperIdentityMarker
		if json.Unmarshal(markerBefore.Content, &existing) != nil || existing != marker {
			return nil, fmt.Errorf("%w: pending developer identity marker changed", domain.ErrPlanStale)
		}
	}
	check := func(ctx context.Context) error {
		if err := inputs.Check(ctx, false); err != nil {
			return err
		}
		current, err := store.List(ctx)
		if err != nil {
			return err
		}
		if appoperation.StateDigest(current) != appoperation.StateDigest(projects) {
			return fmt.Errorf("%w: identity continuation projects changed", domain.ErrPlanStale)
		}
		release, err := identityReleaseBinding(loaded.Context.Paths.ConfigHome)
		if err != nil {
			return err
		}
		if release != releaseBinding {
			return fmt.Errorf("%w: completed release changed", domain.ErrPlanStale)
		}
		return nil
	}
	operation := &initOperation{hookPlan: execution.hookPlan}
	operation.exactState = appoperation.StateDigest([]string{binding, inputs.Binding(), appoperation.StateDigest(projects), execution.adoption.binding(), strconv.FormatBool(execution.legacyLeftover)})
	operation.steps = func() []domain.OperationStep { return domain.CloneOperationSteps(steps) }
	operation.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return "yard.init.reconcile", domain.ActionDelta{Changed: true, Consequences: append([]string{identity.Description(), "reconcile captured init stages, profile runtimes and project hooks after the identity prerequisite"}, execution.consequences()...)}, nil
	}
	operation.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := check(ctx); err != nil {
			return "", domain.ActionDelta{}, err
		}
		if err := execution.adoption.check(ctx, service, execution); err != nil {
			return "", domain.ActionDelta{}, err
		}
		if err := hookRuntime.CheckProjectHookPlan(ctx, true); err != nil {
			return "", domain.ActionDelta{}, err
		}
		current, err := runtime.PrepareDeveloperIdentityProof(ctx, identity.CompletionProof(), binding)
		if err != nil {
			return "", domain.ActionDelta{}, err
		}
		if current == nil || current.Binding() != binding {
			return "", domain.ActionDelta{}, domain.ErrPlanStale
		}
		return operation.assess(ctx)
	}
	operation.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		if err := check(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := execution.adoption.check(ctx, service, execution); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := hookRuntime.CheckProjectHookPlan(ctx, true); err != nil {
			return domain.AdapterResult{}, err
		}
		if !markerBefore.Exists {
			markerBefore, err = createDeveloperIdentityMarker(loaded.Context.Paths.ConfigHome, markerPath, markerBefore, markerContent)
			if err != nil {
				return domain.AdapterResult{}, err
			}
		}
		if err := runtime.AdvanceDeveloperIdentity(ctx, identity); err != nil {
			return domain.AdapterResult{}, err
		}
		current, err := runtime.PrepareDeveloperIdentity(ctx, true)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if current == nil || current.Binding() != binding {
			return domain.AdapterResult{}, fmt.Errorf("%w: native identity continuation changed", domain.ErrPlanStale)
		}
		if err := check(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		// Identity readiness is its own committed boundary. A later ordinary
		// hook failure must not strand an otherwise usable renamed account.
		if err := service.PublishIdentityHint(ctx, loaded); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := runtime.FinishDeveloperIdentity(ctx, identity); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := config.RemovePersistentFileSnapshot(loaded.Context.Paths.ConfigHome, markerPath, markerBefore); err != nil {
			return domain.AdapterResult{}, err
		}
		fresh, err := init.continued(ctx)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if err := identityContinuationScope(steps, fresh.steps()); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := execution.hookPlan.CheckContinuationScope(fresh.hookPlan); err != nil {
			return domain.AdapterResult{}, err
		}
		return fresh.execute(ctx, orchestrator, diagnostics)
	}
	return operation, nil
}

// deferredInitExecution describes the ordinary init that continues an identity
// prerequisite. Its consent already covers the registration of a recorded yard;
// observations that need the final account stay conditional.
func (service *setupService) deferredInitExecution(ctx context.Context, loaded config.Loaded, request initArguments, runtime setup.Platform, peers []domain.Context, projects []domain.ProjectRecord, stopped bool) (*initExecution, setup.Platform, error) {
	execution := &initExecution{loaded: loaded, mode: initReconcile, platform: runtime, powerYards: peers}
	var err error
	if execution.runtimePlan, err = runtime.DeferredIdentityRuntimes(); err != nil {
		return nil, runtime, err
	}
	if execution.hostID, execution.hostIDPending, err = configsync.ResolveHostID(loaded.Context.Paths.ConfigHome, loaded.Environment); err != nil {
		return nil, runtime, err
	}
	if err = service.prepareYardAdoption(ctx, execution, request, true); err != nil {
		return nil, runtime, err
	}
	if execution.hookPlan, err = runtime.PrepareProjectHooks(ctx, false, stopped); err != nil {
		return nil, runtime, err
	}
	execution.hookPlan.CaptureOwnerProjects(projects)
	runtime = runtime.WithHookPlan(execution.hookPlan)
	if err = runtime.PrepareProjectMetadata(ctx); err != nil {
		return nil, runtime, err
	}
	for _, stage := range application.InitStages(loaded.Context) {
		execution.plan.Steps = append(execution.plan.Steps, application.ReconcileStep{Stage: stage, Conditional: true})
	}
	return execution, runtime, nil
}

func createDeveloperIdentityMarker(root, path string, before config.PersistentFileSnapshot, content []byte) (config.PersistentFileSnapshot, error) {
	if before.Exists {
		return config.PersistentFileSnapshot{}, fmt.Errorf("developer identity marker creation requires an absent target")
	}
	if err := config.CompareAndSwapLocalSettingsFile(root, path, before, content); err != nil {
		return config.PersistentFileSnapshot{}, err
	}
	return config.ReadPersistentFileSnapshot(root, path)
}

func identityPrerequisiteSteps(steps []domain.OperationStep, target, description string) []domain.OperationStep {
	steps = append([]domain.OperationStep{{ID: "init.developer-identity", Target: target, Observed: "captured account, home and profile owner identity", Desired: description, Decision: domain.StepApply, Verify: "protected identity journal and owner receipts agree", Consequence: description}}, steps...)
	for index := 1; index < len(steps); index++ {
		steps[index].DependsOn = []string{"init.developer-identity"}
	}
	return steps
}

func identityContinuationScope(approved, current []domain.OperationStep) error {
	for _, step := range current {
		if !slices.ContainsFunc(approved, func(before domain.OperationStep) bool { return before.ID == step.ID && before.Target == step.Target }) {
			return fmt.Errorf("%w: identity continuation acquired step %s", domain.ErrPlanStale, step.ID)
		}
	}
	return nil
}
