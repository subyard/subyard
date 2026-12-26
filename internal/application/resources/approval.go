package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
)

// approval is what a confirmed operation must still match.
type approval struct {
	baseline      config.Loaded
	native        resource.PrepareResult
	steps         []domain.OperationStep
	consequences  []string
	handlerDigest string
	configDigest  string
}

func settingsDigest(loaded config.Loaded) string {
	settings := make(map[string]string, len(loaded.Settings))
	for name, trace := range loaded.Settings {
		settings[name] = trace.EffectiveValue
	}
	return appoperation.StateDigest(struct {
		Context  domain.Context
		Settings map[string]string
	}{loaded.Context, settings})
}

// Approve binds the operation to its native plan, which the operator confirms.
// baseline is the configuration before the bootstrap.
func (operation *Operation) Approve(baseline config.Loaded) error {
	handler, err := os.ReadFile(operation.Definition.HandlerPath())
	if err != nil {
		return err
	}
	operation.exact = &approval{baseline: baseline, native: operation.Native, steps: operation.Steps(),
		consequences:  operation.Assessment().Consequences,
		handlerDigest: appoperation.StateDigest(handler), configDigest: settingsDigest(baseline)}
	return nil
}

// StateBinding identifies the approved operation.
func (operation *Operation) StateBinding() string {
	exact, bootstrap := operation.exact, ""
	if operation.Bootstrap != nil {
		bootstrap = operation.Bootstrap.StateBinding()
	}
	return appoperation.StateDigest(struct {
		Binding, Handler, Configuration, Bootstrap string
		Steps                                      []domain.OperationStep
	}{exact.native.Binding, exact.handlerDigest, exact.configDigest, bootstrap, exact.steps})
}

// ActionPlan is what the approved operation changes now.
func (operation *Operation) ActionPlan() (domain.ActionID, domain.ActionDelta) {
	assessment := operation.Assessment()
	return assessment.Action, domain.ActionDelta{Changed: assessment.Changed, Consequences: slices.Clone(operation.exact.consequences)}
}

// Assessment is the present assessment of the whole operation.
func (operation *Operation) Assessment() domain.ActionAssessment {
	assessment := operation.bootstrapped(operation.Native.Assessment.Clone())
	assessment = operation.Intent.Augment(assessment)
	return operation.Ingress.Augment(assessment)
}

// Steps are the present steps of the whole operation.
func (operation *Operation) Steps() []domain.OperationStep {
	var steps []domain.OperationStep
	if bootstrap := operation.Bootstrap; bootstrap != nil {
		steps = append(steps, bootstrap.Steps()...)
	}

	for _, step := range domain.CloneOperationSteps(operation.Native.Steps) {
		step.ID = "native." + step.ID
		for index, dependency := range step.DependsOn {
			step.DependsOn[index] = "native." + dependency
		}
		if len(steps) != 0 && len(step.DependsOn) == 0 && operation.Bootstrap != nil {
			step.DependsOn = []string{steps[len(steps)-1].ID}
		}
		steps = append(steps, step)
	}
	if ingress := operation.Ingress; ingress != nil {
		decision := domain.StepSkip
		if ingress.Preview.After.Changed {
			decision = domain.StepApply
		}
		step := domain.OperationStep{ID: "owner.ingress", Target: "yard " + ingress.Preview.Target.Name + " resource ingress",
			Observed: "fingerprint:" + ingress.Preview.Before.Fingerprint, Desired: "fingerprint:" + ingress.Preview.After.Fingerprint,
			Decision: decision, Preconditions: []string{"owner ingress configuration and exact network snapshot match their captured baselines"},
			Verify: "check the owned route, isolation policy and guest readiness", Consequence: "converge the exact owned public UDP ingress"}
		if len(steps) != 0 {
			step.DependsOn = []string{steps[len(steps)-1].ID}
		}
		steps = append(steps, step)
	}
	if intent := operation.Intent; intent != nil {
		decision := domain.StepSkip
		if intent.Before != intent.After {
			decision = domain.StepApply
		}
		observed := intent.Before
		if observed == "" {
			observed = "absent"
		}
		step := domain.OperationStep{ID: "owner.startup-intent", Target: "yard " + intent.Loaded.Context.YardName + " resource " + operation.Definition.Command,
			Observed: observed, Desired: intent.After, Decision: decision,
			Preconditions: []string{"the selected dedicated VM and captured desired-startup intent are unchanged"},
			Verify:        "read the persisted desired-startup intent", Consequence: "record resource startup intent as " + intent.After}
		if len(steps) != 0 {
			step.DependsOn = []string{steps[len(steps)-1].ID}
		}
		steps = append(steps, step)
	}
	return steps
}

func (operation *Operation) refresh(ctx context.Context) error {
	exact := operation.exact
	handler, err := os.ReadFile(operation.Definition.HandlerPath())
	if err != nil {
		return err
	}
	if appoperation.StateDigest(handler) != exact.handlerDigest {
		return fmt.Errorf("%w: resource handler changed after preparation", domain.ErrPlanStale)
	}
	service := operation.Service()
	freshLoaded, err := config.Load(config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot,
		OperatorHome: exact.baseline.Context.Paths.OperatorHome, YardName: exact.baseline.Context.YardName, Environment: service.BaseEnvironment})
	if err != nil {
		return err
	}
	if settingsDigest(freshLoaded) != exact.configDigest {
		return fmt.Errorf("%w: resource owner context or configuration changed", domain.ErrPlanStale)
	}
	if operation.Verb == operation.Definition.Shutdown {
		installed := service.ShutdownContext(ctx, exact.baseline, operation.Definition, operation.Verb)
		if installed.Context.DevUser != operation.Loaded.Context.DevUser || installed.Context.DevUID != operation.Loaded.Context.DevUID {
			return fmt.Errorf("%w: installed resource account changed", domain.ErrPlanStale)
		}
	}
	if err := operation.refreshBootstrap(ctx); err != nil {
		return err
	}
	if intent := operation.Intent; intent != nil {
		fresh, err := service.PrepareStartupIntent(ctx, operation.Loaded, operation.Definition, operation.Verb)
		if err != nil {
			return err
		}
		if fresh == nil || fresh.After != intent.After || (fresh.Before != intent.Before && fresh.Before != intent.After) {
			return fmt.Errorf("%w: desired startup intent changed", domain.ErrPlanStale)
		}
		operation.Intent = fresh
	}
	if err := operation.Ingress.Refresh(ctx, service); err != nil {
		return err
	}
	if err := operation.refreshNative(ctx); err != nil {
		return err
	}
	return domain.CheckOperationSteps(exact.steps, operation.Steps())
}

// inspect asks the handler, in a read-only mode, how an earlier plan stands now.
func (operation *Operation) inspect(ctx context.Context, mode string, plan resource.PrepareResult) (resource.PrepareResult, error) {
	steps, err := json.Marshal(plan.Steps)
	if err != nil {
		return resource.PrepareResult{}, err
	}
	service := operation.Service()
	output, err := service.PrepareMode(ctx, operation.Loaded, operation.Definition, operation.Arguments, mode, PrepareTimeout,
		map[string]string{"SUBYARD_RESOURCE_BINDING": plan.Binding, "SUBYARD_RESOURCE_STEPS": string(steps)})
	if err != nil {
		return resource.PrepareResult{}, err
	}
	return service.Registry.PrepareResult(service.Actions, operation.Definition.Command, operation.Verb, output)
}

func (operation *Operation) refreshNative(ctx context.Context) error {
	approved := operation.exact.native
	fresh, err := operation.inspect(ctx, "prepare", approved)
	if err != nil {
		return err
	}
	if fresh.Schema != resource.PrepareAssessmentSchemaV2 || fresh.Assessment.Action != approved.Assessment.Action || fresh.Binding != approved.Binding {
		return fmt.Errorf("%w: native resource action or target binding changed", domain.ErrPlanStale)
	}
	if err := domain.CheckOperationSteps(approved.Steps, fresh.Steps); err != nil {
		return err
	}
	for _, consequence := range fresh.Assessment.Consequences {
		if !slices.Contains(approved.Assessment.Consequences, consequence) {
			return fmt.Errorf("%w: native resource consequences expanded", domain.ErrPlanStale)
		}
	}
	operation.Native = fresh
	return nil
}

// verifyNative proves with the handler that the approved plan is converged.
func (operation *Operation) verifyNative(ctx context.Context, approved resource.PrepareResult) error {
	verified, err := operation.inspect(ctx, "verify", operation.Native)
	if err != nil {
		return fmt.Errorf("verify resource postcondition: %w", err)
	}
	if verified.Schema != resource.PrepareAssessmentSchemaV2 || verified.Assessment.Action != approved.Assessment.Action ||
		verified.Binding != approved.Binding || verified.Assessment.Changed {
		return fmt.Errorf("resource native verifier did not report the approved converged postcondition")
	}
	if err := domain.CheckOperationSteps(approved.Steps, verified.Steps); err != nil {
		return fmt.Errorf("verify resource postcondition: %w", err)
	}
	for _, step := range verified.Steps {
		if step.Decision != domain.StepSkip || step.Observed != step.Desired {
			return fmt.Errorf("resource native verifier did not prove step %q converged", step.ID)
		}
	}
	return nil
}

func (operation *Operation) runExact(ctx context.Context, request domain.AdapterRequest) (domain.AdapterResult, string, error) {
	result := domain.AdapterResult{Schema: 1, OperationID: request.OperationID, Status: "error"}
	unlock, err := operation.Service().Hold(ctx, operation.Loaded)
	if err != nil {
		return result, "", err
	}
	defer func() { unlock() }()
	if err := operation.refresh(ctx); err != nil {
		return result, "", err
	}
	if !operation.Assessment().Changed {
		if err := operation.verifyNative(ctx, operation.exact.native); err != nil {
			return result, "", err
		}
		result.Status = "ok"
		return result, "", nil
	}
	authorizeIngress := func() error {
		return operation.Service().AuthorizeIngress(ctx, operation.Definition, operation.Ingress)
	}
	if operation.Bootstrap != nil {
		if err := authorizeIngress(); err != nil {
			return result, "", err
		}
		// Bootstrap owns its native initialization lock and captured CAS guards.
		// Avoid holding that same lock recursively while it converges prerequisites.
		unlock()
		unlock = func() {}
		if err := operation.Bootstrap.Apply(ctx); err != nil {
			return result, "", err
		}
		unlock, err = operation.Service().Hold(ctx, operation.Loaded)
		if err != nil {
			unlock = func() {}
			return result, "", err
		}
		// Intentional bootstrap publication changed configuration. Retain the
		// approved resource target, then inspect its now-readable native facts.
		if err := operation.refreshNative(ctx); err != nil {
			return result, "", err
		}
	}
	// Bootstrap may have taken longer than the authorization lasts.
	if err := authorizeIngress(); err != nil {
		return result, "", err
	}
	// The native apply path still owns ingress rollback and startup publication.
	apply := *operation
	apply.Bootstrap, apply.exact = nil, nil
	apply.verify, apply.skipHandler = &operation.exact.native, !operation.Native.Assessment.Changed
	return apply.Run(ctx, request, nil)
}
