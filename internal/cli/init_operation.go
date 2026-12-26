package cli

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/domain"
)

// initOperation is a prepared init: the state its plan binds, its steps and
// its effects.
type initOperation struct {
	execution       *initExecution // nil for an account rename
	hookPlan        setup.HookPlan
	exactState      string
	steps           func() []domain.OperationStep
	assess, refresh func(context.Context) (domain.ActionID, domain.ActionDelta, error)
	execute         func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error)
}

func (execution *initExecution) exactState() string {
	return appoperation.StateDigest(struct {
		Baseline *initIntegrationBaseline
		Adoption string
		Inputs   string
		Captured string
	}{execution.integrationBaseline, execution.integrationAdoption.Binding, execution.inputBaseline.Binding(), execution.stateBinding()})
}

// refresh repeats the assessment of a confirmed init.
func (execution *initExecution) refresh(ctx context.Context, service *setupService, approved *domain.ActionAssessment) (domain.ActionID, domain.ActionDelta, error) {
	if err := execution.adoption.check(ctx, service, execution); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := execution.checkInputs(ctx, false); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := execution.checkIntegrationBaseline(service); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := execution.integrationSelection.check(ctx, service, execution); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if !service.Supplied && execution.mode == initReconcile {
		if err := execution.refreshOrphanIngress(ctx, service); err != nil {
			return "", domain.ActionDelta{}, err
		}
	}
	if err := execution.refreshAssessment(ctx, service); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := service.observeInitProfileProvision(ctx, execution); err != nil {
		return "", domain.ActionDelta{}, err
	}
	// Another init can finish provisioning while this broader action awaits approval.
	// Keep its authorized upper bound; execution now performs only the bounded hook retry.
	if execution.hooksOnly() && approved.Action == "yard.init.reconcile" {
		// Resolved pending records still need this init's retirement.
		records, err := execution.resolvedPendingRecords(ctx, service)
		if err != nil {
			return "", domain.ActionDelta{}, err
		}
		execution.pendingRecords = records
		return "yard.init.reconcile", domain.ActionDelta{
			Changed: execution.hooksApplicable || len(execution.pendingRecords) != 0, Consequences: slices.Clone(approved.Consequences),
		}, nil
	}
	return execution.actionPlan()
}

// apply runs a confirmed init of the named command.
func (execution *initExecution) apply(ctx context.Context, service *setupService, orchestrator *application.Orchestrator, plan domain.OperationPlan, name string, diagnostics io.Writer) (result domain.AdapterResult, runErr error) {
	defer func() {
		if runErr != nil && execution.adopting() && execution.adoption.published {
			runErr = fmt.Errorf("yard registration is complete; initialization did not finish; rerun yard init: %w", runErr)
		}
	}()
	if err := execution.authorizeRoot(ctx, service, diagnostics, name); err != nil {
		return domain.AdapterResult{}, err
	}
	orchestrator.Runner = initAdapter{execution: execution, service: service, output: diagnostics}
	result, _, err := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Adapter: "init", Action: "reconcile",
	}, nil)
	if err == nil && execution.profileProvisionChanged() {
		result, err = service.executeInitProfileProvision(ctx, execution, orchestrator, plan, diagnostics)
	}
	if err == nil && !service.ReleaseChild {
		err = service.VerifyRelease(ctx, execution.loaded.Context.YardName, diagnostics)
	}
	if err == nil && !service.ReleaseChild {
		err = service.PublishIdentityHint(ctx, execution.loaded)
	}
	if err == nil && execution.mode != initConfigs && !execution.hooksOnly() {
		fmt.Fprintln(diagnostics, "  [ ok ] Subyard initialized")
	}
	return result, err
}
