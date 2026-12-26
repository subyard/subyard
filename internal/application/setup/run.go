package setup

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
)

func (execution *Execution) Run(ctx context.Context, service *Service, output io.Writer) error {
	ctx, unlock, err := execution.Lock(ctx, service)
	if err != nil {
		return err
	}
	defer unlock()
	boundary, _ := ctx.Value(boundaryKey{}).(*boundaryState)
	assessed := boundary != nil && boundary.active && boundary.execution == execution && boundary.assessed
	if assessed {
		boundary.assessed = false
	}
	if err := execution.checkBeforeInitWritesWithAssessment(ctx, service, assessed); err != nil {
		return err
	}
	if !assessed && execution.HooksOnly() && len(execution.ApprovedPlan.Steps) != 0 {
		// A broader approval may have shrunk to hooks. Keep its newly
		// converged stages fresh when no same-lock assessment preceded run.
		approved := execution.Plan
		stages := make([]application.ReconcileStage, len(approved.Steps))
		for index, step := range approved.Steps {
			stages[index] = step.Stage
		}
		if err := (application.Reconciler{Stages: stages, Runner: execution.Platform}).CheckApproved(ctx, approved); err != nil {
			return err
		}
	}
	if execution.Adopting() {
		if err := execution.Adoption.Apply(ctx, service, execution); err != nil {
			return err
		}
	}
	if !service.Supplied && execution.Mode == Reconcile {
		if err := execution.RefreshOrphanIngress(ctx, service); err != nil {
			return err
		}
	}
	if execution.HooksOnly() {
		execution.RefreshProfiles(ctx, output)
		// Every stage, profile runtimes included, was verified current above. A
		// retirement that cannot observe its owner keeps the record and never
		// skips the hook retry; it is reported afterwards.
		retired := execution.retireResolvedPendingRecords(ctx, service)
		if err := execution.retryProjectHooks(ctx); err != nil {
			return errors.Join(err, retired)
		}
		return retired
	}
	if err := execution.IntegrationSelection.Check(ctx, service, execution); err != nil {
		return err
	}
	if execution.Mode == Reconcile {
		incusStage := application.InitStages(execution.Loaded.Context)[0]
		if err := (application.Reconciler{Stages: []application.ReconcileStage{incusStage},
			Runner: execution.Platform, Reporter: Reporter{Output: output}}).Apply(ctx, execution.approvedStages(incusStage)); err != nil {
			return err
		}
		// Planning may have deferred the owner check until this stage granted
		// access. Repeat it strictly before any instance stage or yard write.
		if err := service.CheckGrantedOwner(ctx, execution.Loaded); err != nil {
			return err
		}
		// The installer activates access in this process. Keep the approved
		// inputs and native plans, and reject drift before publishing yard state.
		if err := execution.CheckBeforeInitWrites(ctx, service); err != nil {
			return err
		}
		if err := (application.Reconciler{Stages: application.InitStages(execution.Loaded.Context), Runner: execution.Platform}).CheckApproved(ctx, execution.ApprovedPlan); err != nil {
			return err
		}
		if err := execution.IntegrationSelection.Check(ctx, service, execution); err != nil {
			return err
		}
		if err := execution.FinishDeferredOrphanIngress(ctx, service, output); err != nil {
			return err
		}
	}
	if !execution.OrphanIngressDeferred {
		if err := execution.orphanIngress.Apply(ctx, service.Resources(), execution.Loaded, execution.operationID); err != nil {
			return fmt.Errorf("close deselected public ingress: %w", err)
		}
	}
	if err := execution.IntegrationSelection.Apply(execution); err != nil {
		return err
	}
	if err := execution.PowerPaths.Apply(); err != nil {
		return err
	}
	if execution.Bootstrap != nil {
		if err := execution.PublishRegistration(ctx, service); err != nil {
			return fmt.Errorf("create named-yard definition: %w", err)
		}
	}
	hostID, err := configsync.EnsureHostID(
		execution.Loaded.Context.Paths.ConfigHome, execution.Loaded.Environment,
	)
	if err != nil {
		return fmt.Errorf("initialize owner HostID: %w", err)
	}
	fmt.Fprintf(output, "  [ ok ] owner HostID: %s\n", hostID)
	if hostID != execution.HostID {
		return fmt.Errorf("%w: owner HostID changed during initialization", domain.ErrPlanStale)
	}
	if err := service.EnsureYardID(ctx, execution.Loaded, false); err != nil {
		return fmt.Errorf("initialize stable yard ID: %w", err)
	}
	if err := execution.ProfileSetup.Apply(ctx, execution, output); err != nil {
		return err
	}
	if execution.Mode == Configs {
		if err := execution.checkReleaseConfigOwnership(ctx, service); err != nil {
			return err
		}
		// Consent comes from a config apply parent. Without one, init --configs,
		// like full init on a running, stopped or uninitialized yard, refreshes
		// under its own confirmation over the bytes it observes right before
		// writing.
		err := execution.Platform.RefreshConfigs(ctx, execution.configConsent)
		if err != nil {
			service.ReportRefusals(err)
		}
		return err
	}
	if execution.Mode == Reset {
		if service.LacksJQ() {
			// The teardown scripts need jq, which this stage installs.
			incusStage := application.InitStages(execution.Loaded.Context)[0]
			if err := (application.Reconciler{Stages: []application.ReconcileStage{incusStage},
				Runner: execution.Platform, Reporter: Reporter{Output: output}}).Apply(ctx, execution.approvedStages(incusStage)); err != nil {
				return err
			}
		}
		if execution.ResetBaseline != nil {
			if err := execution.ResetBaseline.Check(ctx, service.Teardown()); err != nil {
				return err
			}
		}
		if err := execution.Platform.Teardown(ctx); err != nil {
			return fmt.Errorf("teardown before reset: %w", err)
		}
		if execution.ResetBaseline != nil {
			if err := execution.ResetBaseline.Verify(ctx, service.Teardown()); err != nil {
				return fmt.Errorf("verify teardown before reset: %w", err)
			}
		}
	}
	reconciler := application.Reconciler{
		Stages: application.InitStages(execution.Loaded.Context), Runner: execution.Platform,
		Reporter: Reporter{Output: output},
	}
	approved := execution.ApprovedPlan
	if execution.Mode == Reconcile {
		reconciler.Stages = reconciler.Stages[1:]
		approved.Steps = approved.Steps[1:]
	}
	if err := reconciler.Apply(ctx, approved); err != nil {
		return err
	}
	if !service.Supplied {
		if err := service.EnsureYardID(ctx, execution.Loaded, true); err != nil {
			return fmt.Errorf("mark yard with its stable ID: %w", err)
		}
	}
	execution.RefreshProfiles(ctx, output)
	// A retirement that cannot observe its owner keeps the record but never skips
	// the hook retry or finalize (a stopped yard booted for repair must stop
	// again); it is reported after finalize.
	retired := execution.retireResolvedPendingRecords(ctx, service)
	if err := execution.retryProjectHooks(ctx); err != nil {
		return errors.Join(err, retired)
	}
	if execution.ProfileProvision == nil {
		if err := service.ProvisionHint(ctx, execution.Loaded, output); err != nil {
			return err
		}
	}
	if !service.ReleaseChild {
		if err := service.PublishIdentityHint(ctx, execution.Loaded); err != nil {
			return err
		}
	}
	finalizer := application.Reconciler{
		Stages: []application.ReconcileStage{application.FinalizeStage()},
		Runner: execution.Platform, Reporter: Reporter{Output: output},
	}
	if err := finalizer.Apply(ctx, execution.approvedFinalize); err != nil {
		return errors.Join(err, retired)
	}
	if execution.LegacyLeftover {
		retired = errors.Join(retired, teardown.RetireLegacyRecord(execution.Loaded.Context))
	}
	return retired
}

func (execution *Execution) RefreshOrphanIngress(ctx context.Context, service *Service) error {
	err := execution.orphanIngress.Refresh(ctx, service.Resources(), execution.Loaded)
	if execution.OrphanIngressDeferred && errors.Is(err, resources.ErrOrphanIngressDeferred) {
		return nil
	}
	return err
}

func (execution *Execution) FinishDeferredOrphanIngress(ctx context.Context, service *Service, output io.Writer) error {
	if !execution.OrphanIngressDeferred {
		return nil
	}
	if err := execution.orphanIngress.Refresh(ctx, service.Resources(), execution.Loaded); err != nil {
		if errors.Is(err, domain.ErrPlanStale) {
			return fmt.Errorf("%w: deselected public ingress was discovered after owner Incus access was restored; rerun init for a new assessment and approval", domain.ErrPlanStale)
		}
		return fmt.Errorf("inspect deselected public ingress after restoring owner Incus access: %w", err)
	}
	return nil
}

func (execution *Execution) CheckBeforeInitWrites(ctx context.Context, service *Service) error {
	return execution.checkBeforeInitWritesWithAssessment(ctx, service, false)
}

func (execution *Execution) checkBeforeInitWritesWithAssessment(ctx context.Context, service *Service, assessed bool) error {
	if err := execution.checkRegistration(ctx, service, false); err != nil {
		return err
	}
	if execution.Bootstrap != nil && execution.Bootstrap.Source != nil {
		if _, err := execution.Bootstrap.Source.Read(); err != nil {
			return fmt.Errorf("%w: profile preset changed", domain.ErrPlanStale)
		}
	}
	if assessed {
		// The hooks-only assessment ran under this same still-held yard lock.
		// No provisioning, privilege prompt or repair-lock wait intervened.
		return nil
	}
	if err := execution.Adoption.Check(ctx, service, execution); err != nil {
		return err
	}
	if err := execution.CheckNativePlans(ctx, true); err != nil {
		return err
	}
	if err := execution.checkHookProjects(ctx); err != nil {
		return err
	}
	if err := execution.checkInputs(ctx, false); err != nil {
		return err
	}
	if err := execution.CheckIntegrationBaseline(service); err != nil {
		return err
	}
	if err := execution.ProfileSetup.Check(); err != nil {
		return err
	}
	if err := execution.checkIntegrationAdoption(ctx); err != nil {
		return err
	}
	return nil
}

func (execution *Execution) retryProjectHooks(ctx context.Context) error {
	if err := execution.Platform.RunProjectHooks(ctx); err != nil {
		return fmt.Errorf("project hook verification failed; retry init: %w", err)
	}
	return nil
}

// RefreshProfiles runs after the profile stage on every init, converged or not,
// except init --configs. It is best effort: a failure is a warning and never
// changes the plan, readiness or the init result.
func (execution *Execution) RefreshProfiles(ctx context.Context, output io.Writer) {
	if execution.Mode == Configs {
		return
	}
	if err := execution.Platform.RefreshProfiles(ctx); err != nil {
		fmt.Fprintf(output, "  Warning: yard %s: profile refresh did not complete: %v\n", execution.Loaded.Context.YardName, err)
	}
}

// retireResolvedPendingRecords retires, on every converged init path, the
// records whose owner runtime this init observed converged; they must not match
// a later state again.
func (execution *Execution) retireResolvedPendingRecords(ctx context.Context, service *Service) error {
	owners, err := execution.resolvedPendingRecords(ctx, service)
	if err != nil {
		return fmt.Errorf("pending activation records were kept: %w", err)
	}
	var refusals []error
	for _, owner := range owners {
		if err := service.RetirePendingRecord(execution.Loaded.Context, owner); err != nil {
			refusals = append(refusals, fmt.Errorf("retire the pending activation record of %s: %w", owner, err))
		}
	}
	return domain.CollectRefusals(refusals...)
}

type runner struct {
	execution *Execution
	service   *Service
	output    io.Writer
}

func (adapter runner) Run(
	ctx context.Context,
	request domain.AdapterRequest,
	_ io.Reader,
) (domain.AdapterResult, string, error) {
	if request.Adapter != "init" || request.Action != "reconcile" || adapter.execution == nil {
		return domain.AdapterResult{}, "", errors.New("invalid init adapter request")
	}
	adapter.execution.operationID = request.OperationID
	if err := adapter.execution.Run(ctx, adapter.service, adapter.output); err != nil {
		return domain.AdapterResult{}, "", err
	}
	return domain.AdapterResult{
		Schema: 1, OperationID: request.OperationID, Status: "ok",
		Output: map[string]any{"pending": adapter.execution.Plan.Pending()},
	}, "", nil
}
