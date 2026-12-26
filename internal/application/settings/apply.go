package settings

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
)

type ApplyPlan struct {
	Approved []Assessment
	current  []Assessment
	Selector TargetSelector
	// inProcess applies in this process under the barrier the command holds,
	// with the migration child's ownership semantics: for a repair, and for
	// consumers refreshed after a publication left the release not ready.
	InProcess bool
}

// PrepareApply plans a refresh of targets that carries the guest tokens
// it shows, so each write replaces only the bytes it was planned on.
func (service *Service) PrepareApply(ctx context.Context, targets []Target, selector TargetSelector) (*ApplyPlan, error) {
	if len(targets) == 0 {
		return nil, errors.New("config apply: no local yards selected")
	}
	if err := service.CheckNative(targets[0].Loaded, len(targets) > 1, nil); err != nil {
		return nil, err
	}
	if err := ValidateTree(targets[0].Loaded.Context.Paths.ConfigHome); err != nil {
		return nil, err
	}
	execution := &ApplyPlan{Selector: selector}
	for _, target := range targets {
		if target.Loaded.Context.AccessKind == domain.AccessRemote {
			return nil, fmt.Errorf("config apply does not implicitly operate on remote yard %s", target.Name)
		}
		// A yard that cannot be assessed, or with a file a refresh cannot
		// replace, is refused alone, with its files and next step; the plan
		// refreshes the others.
		assessment, err := service.Assess(ctx, target, true)
		if err != nil {
			assessment = Assessment{Target: target, Refusal: service.Finding(err, target.Name, "materialized config", "config status", "inspect", target.Loaded.Context.Paths.ConfigHome)}
		} else if refused := guestconfig.Refusals(target.Name, assessment.Files); len(refused) != 0 {
			assessment.Refusal = service.Finding(domain.CollectRefusals(refused...), target.Name, "materialized config", "config status", "apply", target.Loaded.Context.Paths.ConfigHome)
		}
		execution.Approved = append(execution.Approved, assessment)
	}
	execution.current = slices.Clone(execution.Approved)
	return execution, nil
}

func (execution *ApplyPlan) Changed() bool {
	// A yard the plan refuses is reported, not refreshed.
	for index, item := range execution.current {
		if item.Changed && execution.Approved[index].Refusal == nil {
			return true
		}
	}
	return false
}

// steps are the approved plan's: the refresh writes with the approved consent.
func (execution *ApplyPlan) Steps() []domain.OperationStep {
	var steps []domain.OperationStep
	for _, assessment := range execution.Approved {
		decision, observed := domain.StepSkip, assessment.State+"; fingerprint:"+assessment.MaterializedFingerprint
		if assessment.Changed {
			decision = domain.StepApply
		}
		if assessment.Refusal != nil {
			decision, observed = domain.StepSkip, "refused: "+assessment.Refusal.Error()
		}
		steps = append(steps, domain.OperationStep{ID: "config.apply." + assessment.Target.Name, Target: "local yard " + assessment.Target.Name,
			Observed: observed, Desired: "fingerprint:" + assessment.DesiredFingerprint,
			Decision: decision, Preconditions: []string{"the selected local target set, desired configuration and yard instance are unchanged", "each guest config file still holds the bytes observed here, or has converged"},
			Verify: "check native materialized file settings against the approved desired fingerprint", Consequence: "refresh materialized agent configs in local running yard " + assessment.Target.Name})
	}
	return steps
}

func (service *Service) RefreshApply(ctx context.Context, execution *ApplyPlan) error {
	if execution.Selector == nil {
		return errors.New("config apply: target selector is required")
	}
	targets, err := execution.Selector()
	if err != nil {
		return fmt.Errorf("revalidate targets: %w", err)
	}
	if !SameTargets(execution.Approved, targets) {
		return fmt.Errorf("%w: selected local yard set changed after confirmation", domain.ErrPlanStale)
	}
	if err := service.CheckNative(targets[0].Loaded, len(targets) > 1, nil); err != nil {
		return err
	}
	if err := ValidateTree(targets[0].Loaded.Context.Paths.ConfigHome); err != nil {
		return err
	}
	byName := make(map[string]Assessment, len(targets))
	failures := make(map[string]error, len(targets))
	for _, target := range targets {
		byName[target.Name], failures[target.Name] = service.Assess(ctx, target, true)
	}
	// Guest bytes are compared in the guest, by the exec that replaces them:
	// only the host-side target, desired configuration and instance recheck
	// here. A yard the plan refused is reported as planned; a yard that can
	// no longer be assessed is refused alone and the others proceed.
	var current []Assessment
	for _, initial := range execution.Approved {
		fresh, name := byName[initial.Target.Name], initial.Target.Name
		switch {
		case initial.Refusal != nil:
			current = append(current, initial)
			continue
		case failures[name] != nil:
			current = append(current, Assessment{Target: initial.Target, Refusal: service.Finding(failures[name], name, "materialized config", "config status", "verify", initial.Target.Loaded.Context.Paths.ConfigHome)})
			continue
		}
		if initial.DesiredFingerprint != fresh.DesiredFingerprint {
			return fmt.Errorf("%w: yard %s: desired configuration or target changed after confirmation", domain.ErrPlanStale, initial.Target.Name)
		}
		if !initial.Changed && fresh.Changed {
			return fmt.Errorf("%w: yard %s: materialized configuration drifted after a confirmed no-op", domain.ErrPlanStale, initial.Target.Name)
		}
		if initial.Changed && fresh.Changed && initial.Running && initial.Instance != fresh.Instance {
			return fmt.Errorf("%w: yard %s: the yard instance changed after confirmation", domain.ErrPlanStale, initial.Target.Name)
		}
		current = append(current, fresh)
	}
	execution.current = current
	return nil
}

func (service *Service) Apply(ctx context.Context, execution *ApplyPlan, approvedSteps []domain.OperationStep, output io.Writer) error {
	if err := service.RefreshApply(ctx, execution); err != nil {
		return err
	}
	if err := domain.CheckOperationSteps(approvedSteps, execution.Steps()); err != nil {
		return err
	}
	var targets []Assessment
	// Yards refresh in order, each with its own consent; one yard's refusal,
	// at plan time or by its writes, does not stop the next.
	var refusals []error
	for index, assessment := range execution.current {
		switch approved := execution.Approved[index]; {
		case approved.Refusal != nil:
			refusals = append(refusals, approved.Refusal)
		case assessment.Refusal != nil:
			refusals = append(refusals, assessment.Refusal)
		case approved.Changed && assessment.Changed:
			targets = append(targets, approved)
		case approved.Changed:
			fmt.Fprintf(output, "yard %s materialized-config: %s after confirmation; skipped\n", assessment.Target.Name, assessment.State)
		}
	}
	applier := service.Applier(execution.InProcess, output)
	var refreshed []Target
	for _, approved := range targets {
		target := approved.Target
		if err := applier.ApplyConfig(ctx, target.Name, approved.Consent()); err != nil {
			refusals = append(refusals, service.ApplyFailure(approved, err))
			continue
		}
		refreshed = append(refreshed, target)
	}
	if len(refreshed) != 0 {
		expected := make(map[string]string, len(execution.Approved))
		for _, target := range execution.Approved {
			expected[target.Target.Name] = target.DesiredFingerprint
		}
		if err := service.VerifyApply(ctx, refreshed, expected, output); err != nil {
			refusals = append(refusals, fmt.Errorf("config apply verification: %w", err))
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return err
	}
	if len(targets) == 0 && len(refusals) == 0 {
		if slices.ContainsFunc(execution.Approved, func(item Assessment) bool { return item.Changed }) {
			fmt.Fprintln(output, "config apply: drift converged after confirmation; nothing to refresh")
		} else {
			fmt.Fprintln(output, "config apply: no running local yards to refresh")
		}
	}
	return nil
}

// ApplyFailure is a refused refresh of one yard with its one next step.
// Only the writer renders a file refusal's step: when cause consists only of
// file refusals, as a relayed report does, the first one names it, a changed
// file included. Otherwise the refresh child runs again and plans over what
// the guest has then.
func (service *Service) ApplyFailure(approved Assessment, cause error) error {
	name := approved.Target.Name
	next := "run " + domain.RenderAction(domain.Action{Verb: domain.VerbInit, Yard: name}) + " --configs"
	if refusals, ok := guestconfig.FileRefusals(cause); ok {
		_, next = refusals[0].ActivationDiagnostic()
	}
	return ApplyRefusal{service.Finding(cause, name, "materialized config", "config status", "apply", approved.Target.Loaded.Context.Paths.ConfigHome), next}
}

// ApplyRefusal is a refused yard refresh and its one next step.
type ApplyRefusal struct {
	finding error
	next    string
}

func (refusal ApplyRefusal) Error() string {
	return refusal.finding.Error() + "; next: " + refusal.next
}

func (refusal ApplyRefusal) Unwrap() error { return refusal.finding }

func (refusal ApplyRefusal) ActivationDiagnostic() (string, string) {
	var message string
	var finding interface{ ActivationDiagnostic() (string, string) }
	if errors.As(refusal.finding, &finding) {
		message, _ = finding.ActivationDiagnostic()
	}
	return message, refusal.next
}
