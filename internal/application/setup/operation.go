package setup

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
)

// Operation is a prepared init: the state its plan binds, its steps and
// its effects.
type Operation struct {
	Execution       *Execution // nil for an account rename
	HookPlan        HookPlan
	ExactState      string
	Steps           func() []domain.OperationStep
	Assess, Refresh func(context.Context) (domain.ActionID, domain.ActionDelta, error)
	Execute         func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error)
}

func (execution *Execution) ExactState() string {
	return appoperation.StateDigest(struct {
		Baseline *integrationBaseline
		Adoption string
		Inputs   string
		Captured string
	}{execution.IntegrationBaseline, execution.IntegrationAdoption.Binding, execution.InputBaseline.Binding(), execution.StateBinding()})
}

// Refresh repeats the assessment of a confirmed init.
func (execution *Execution) Refresh(ctx context.Context, service *Service, approved *domain.ActionAssessment) (domain.ActionID, domain.ActionDelta, error) {
	if err := execution.Adoption.Check(ctx, service, execution); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := execution.checkInputs(ctx, false); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := execution.CheckIntegrationBaseline(service); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := execution.IntegrationSelection.Check(ctx, service, execution); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if !service.Supplied && execution.Mode == Reconcile {
		if err := execution.RefreshOrphanIngress(ctx, service); err != nil {
			return "", domain.ActionDelta{}, err
		}
	}
	if err := execution.RefreshAssessment(ctx, service); err != nil {
		return "", domain.ActionDelta{}, err
	}
	if err := service.ObserveProvision(ctx, execution); err != nil {
		return "", domain.ActionDelta{}, err
	}
	// Another init can finish provisioning while this broader action awaits approval.
	// Keep its authorized upper bound; execution now performs only the bounded hook retry.
	if execution.HooksOnly() && approved.Action == "yard.init.reconcile" {
		// Resolved pending records still need this init's retirement.
		records, err := execution.resolvedPendingRecords(ctx, service)
		if err != nil {
			return "", domain.ActionDelta{}, err
		}
		execution.PendingRecords = records
		return "yard.init.reconcile", domain.ActionDelta{
			Changed: execution.HooksApplicable || len(execution.PendingRecords) != 0, Consequences: slices.Clone(approved.Consequences),
		}, nil
	}
	return execution.ActionPlan()
}

// Apply runs a confirmed init of the named command.
func (execution *Execution) Apply(ctx context.Context, service *Service, orchestrator *application.Orchestrator, plan domain.OperationPlan, name string, diagnostics io.Writer) (result domain.AdapterResult, runErr error) {
	defer func() {
		if runErr != nil && execution.Adopting() && execution.Adoption.published {
			runErr = fmt.Errorf("yard registration is complete; initialization did not finish; rerun yard init: %w", runErr)
		}
	}()
	if err := execution.AuthorizeRoot(ctx, service, diagnostics, name); err != nil {
		return domain.AdapterResult{}, err
	}
	orchestrator.Runner = runner{execution: execution, service: service, output: diagnostics}
	result, _, err := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Adapter: "init", Action: "reconcile",
	}, nil)
	if err == nil && execution.profileProvisionChanged() {
		result, err = service.RunProvision(ctx, execution, orchestrator, plan, diagnostics)
	}
	if err == nil && !service.ReleaseChild {
		err = service.VerifyRelease(ctx, execution.Loaded.Context.YardName, diagnostics)
	}
	if err == nil && !service.ReleaseChild {
		err = service.PublishIdentityHint(ctx, execution.Loaded)
	}
	if err == nil && execution.Mode != Configs && !execution.HooksOnly() {
		fmt.Fprintln(diagnostics, "  [ ok ] Subyard initialized")
	}
	return result, err
}
