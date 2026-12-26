package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/domain"
)

func (prepared *preparedCommand) bindServiceOperation(ctx context.Context, selection *profiles.ServiceSelection) error {
	incus, _ := prepared.CLI.statusPorts()
	instance, err := incus.Instance(ctx, selection.Record.Project, selection.Record.Instance)
	if err != nil {
		return err
	}
	if !strings.EqualFold(instance.Status, "running") {
		return nil
	}
	binding, source, err := prepared.CLI.profileService().ObserveServiceBinding(ctx, selection)
	if err != nil {
		return err
	}
	if source == "" {
		return nil
	}
	prepared.exactState = appoperation.StateDigest(struct {
		Inputs, Source string
		Binding        profiles.ServiceBinding
	}{prepared.exactState, source, binding})
	steps, execute, refresh := prepared.steps, prepared.execute, prepared.refresh
	guard := func(ctx context.Context) error {
		current, currentSource, err := prepared.CLI.profileService().ObserveServiceBinding(ctx, selection)
		if err != nil {
			return err
		}
		if currentSource != source || appoperation.StateDigest(current) != appoperation.StateDigest(binding) {
			return errors.Join(domain.ErrPlanStale, errors.New("service operation scope changed"))
		}
		return nil
	}
	prepared.steps = func() []domain.OperationStep {
		result := steps()
		for index, fact := range binding.Facts {
			result = append(result, domain.OperationStep{ID: fmt.Sprintf("service-allocation-%d", index), Target: selection.Record.Service + "/" + selection.Record.Pool, Observed: fact, Desired: "only the captured service allocation may be drained", Decision: domain.StepConditional, Preconditions: []string{"profile allocation binding is unchanged"}, Verify: "compare the profile allocation digest before native effects", Consequence: fact})
		}
		return result
	}
	if refresh != nil {
		prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
			if err := guard(ctx); err != nil {
				return "", domain.ActionDelta{}, err
			}
			return refresh(ctx)
		}
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		if err := guard(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := prepared.CLI.profileService().ApplyServiceBinding(ctx, selection, source, binding.Binding, false); err != nil {
			return domain.AdapterResult{}, err
		}
		return execute(ctx, orchestrator, diagnostics)
	}
	return nil
}
