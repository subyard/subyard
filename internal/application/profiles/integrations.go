package profiles

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// IntegrationPlan is what reconciling the integrations of one yard changes.
type IntegrationPlan struct {
	Changed bool
	// Scope is empty for a plan without exact steps.
	Scope                  string
	Consequences, Warnings []string
	StateBinding           func() string
	OperationSteps         func(target string) []domain.OperationStep
	// Check refuses a yard that no longer matches the plan.
	Check, Apply func(context.Context) error
}

// Integration is one prepared change of a yard's integration selection.
type Integration struct {
	Plan              IntegrationPlan
	Consequences      []string
	loaded, candidate config.Loaded
	requested         []string
	write             *config.YardIntegrationWrite
}

// PrepareIntegration plans enabling or disabling one integration of a running yard.
func (service *Service) PrepareIntegration(ctx context.Context, selected config.Loaded, id string, enable bool) (*Integration, error) {
	// This precondition deliberately also precedes no-op selection and source checks.
	if err := service.requireRunningYard(ctx, selected); err != nil {
		return nil, err
	}
	loaded, err := service.persistentIntegrationContext(selected)
	if err != nil {
		return nil, err
	}
	if err = config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
		return nil, err
	}
	// A retired ID can only be removed from an authored selection.
	retired := loaded.Catalog.RetiredIntegration(id)
	if retired && enable {
		return nil, loaded.Catalog.CheckSelectableIntegrations([]string{id})
	}
	if !retired {
		if _, err = config.ResolveIntegrationSelection(loaded.Environment, []string{id}); err != nil {
			return nil, err
		}
	}
	if !loaded.Integrations.Present {
		return nil, errors.New("existing yard has no trustworthy requested integration set; explicitly set CODING_TOOL_INTEGRATIONS with config set --scope yard first")
	}
	requested := slices.Clone(loaded.Integrations.Requested)
	if !loaded.Integrations.AllowsCodingTools {
		requested = []string{}
	}
	if enable {
		if !loaded.Integrations.AllowsCodingTools {
			return nil, errors.New("yard role forbids coding tool integrations")
		}
		if !slices.Contains(requested, id) {
			requested = append(requested, id)
		}
	} else {
		requested = slices.DeleteFunc(requested, func(other string) bool { return other == id })
		selection, err := config.ResolveIntegrationSelection(loaded.Environment, requested)
		if err != nil {
			return nil, err
		}
		if dependents := selection.DependencyReasons[id]; len(dependents) > 0 {
			return nil, fmt.Errorf("cannot disable %s: required by %s; disable dependents explicitly first", id, strings.Join(dependents, ", "))
		}
	}
	candidate, err := service.integrationContext(loaded, map[string]string{"CODING_TOOL_INTEGRATIONS": strings.Join(requested, " ")})
	if err != nil {
		return nil, err
	}
	write, err := config.PlanYardIntegrationWrite(loaded, requested)
	if err != nil {
		return nil, err
	}
	plan, err := service.PlanIntegrations(ctx, candidate)
	if err != nil {
		return nil, err
	}
	consequences := slices.Clone(plan.Consequences)
	if write.Changed() {
		consequences = append([]string{"Store requested integrations for yard " + loaded.Context.YardName + ": " + strings.Join(requested, " ")}, consequences...)
	}
	if len(consequences) == 0 && plan.Changed {
		consequences = []string{"Reconcile integrations in yard " + loaded.Context.YardName}
	}
	return &Integration{Plan: plan, Consequences: consequences, loaded: loaded, candidate: candidate, requested: requested, write: write}, nil
}

// Changed says that the selection or the yard changes.
func (integration *Integration) Changed() bool {
	return integration.write.Changed() || integration.Plan.Changed
}

// StateBinding identifies the approved change.
func (integration *Integration) StateBinding() string {
	return appoperation.StateDigest(struct {
		Runtime string
		Write   *config.YardIntegrationWrite
	}{integration.Plan.StateBinding(), integration.write})
}

// OperationSteps are the steps of the integration plan.
func (integration *Integration) OperationSteps() []domain.OperationStep {
	yard := integration.loaded.Context
	consequence := "store requested integrations for yard " + yard.YardName + ": "
	if len(integration.requested) == 0 {
		consequence += "none"
	} else {
		consequence += strings.Join(integration.requested, " ")
	}
	decision, observed := domain.StepSkip, "converged"
	if integration.write.Changed() {
		decision, observed = domain.StepApply, "captured persistent registration"
	}
	steps := []domain.OperationStep{{ID: "integration.selection", Target: integration.write.Path, Observed: observed, Desired: "requested integrations [" + strings.Join(integration.requested, ", ") + "]", Decision: decision,
		Preconditions: []string{"canonical registration, role and persistent configuration remain valid"}, Verify: "read the canonical requested integration selection", Consequence: consequence}}
	steps = append(steps, integration.Plan.OperationSteps(yard.IncusProject+"/"+yard.YardInstanceName)...)
	steps[1].DependsOn = []string{steps[0].ID}
	return steps
}

// ApplyIntegration saves the approved selection and reconciles the yard with it.
func (service *Service) ApplyIntegration(ctx context.Context, integration *Integration) error {
	loaded, candidate := integration.loaded, integration.candidate
	unlock, err := service.Hold(ctx, loaded)
	if err != nil {
		return err
	}
	defer unlock()
	if err = service.requireRunningYard(ctx, loaded); err != nil {
		return err
	}
	if err = config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
		return err
	}
	current, err := service.persistentIntegrationContext(loaded)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current.Environment, loaded.Environment) {
		return fmt.Errorf("%w: integration settings changed", domain.ErrPlanStale)
	}
	if err := integration.Plan.Check(ctx); err != nil {
		return err
	}
	if err = integration.write.Apply(); err != nil {
		return fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
	}
	if err = integration.Plan.Apply(ctx); err != nil {
		return fmt.Errorf("desired integrations saved; runtime remains pending: %w", err)
	}
	final, err := service.persistentIntegrationContext(candidate)
	if err != nil || IntegrationFingerprint(final) != IntegrationFingerprint(candidate) {
		return fmt.Errorf("%w: configuration changed during integration reconciliation; inspect status and retry", domain.ErrPlanStale)
	}
	return nil
}

func (service *Service) requireRunningYard(ctx context.Context, loaded config.Loaded) error {
	instance, err := service.Incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil {
		return fmt.Errorf("integration requires an existing running yard: %w", err)
	}
	if !strings.EqualFold(instance.Status, "running") {
		return fmt.Errorf("yard %q is %s; integration changes require a running yard (start it explicitly)", loaded.Context.YardName, instance.Status)
	}
	return nil
}

// integrationContext loads the settings as they are saved: the command
// environment is not an authored request. selection replaces the saved one.
func (service *Service) integrationContext(loaded config.Loaded, selection map[string]string) (config.Loaded, error) {
	environment := maps.Clone(service.BaseEnvironment)
	for _, name := range []string{"AGENTS", "CODING_TOOL_INTEGRATIONS", "SUBYARD_CONFIG_LOADED", "SUBYARD_ENGINE_CONTEXT"} {
		delete(environment, name)
	}
	maps.Copy(environment, selection)
	environment["SUBYARD_CONFIG_HOME"] = loaded.Context.Paths.ConfigHome
	environment["SUBYARD_HOME"] = loaded.Context.Paths.DataHome
	return config.Load(config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot, OperatorHome: loaded.Context.Paths.OperatorHome, YardName: loaded.Context.YardName, Environment: environment})
}

func (service *Service) persistentIntegrationContext(loaded config.Loaded) (config.Loaded, error) {
	persistent, err := service.integrationContext(loaded, nil)
	if err != nil {
		return persistent, err
	}
	if !slices.Equal(loaded.Integrations.Requested, persistent.Integrations.Requested) || loaded.Integrations.AllowsCodingTools != persistent.Integrations.AllowsCodingTools {
		return persistent, errors.New("temporary integration selection differs from persistent settings; remove the command override before changing integrations")
	}
	return persistent, nil
}

// IntegrationFingerprint identifies the public settings and selection of a yard.
// Sync and host-wide authoring can change inputs outside the per-yard lock.
// Compare public settings after apply before claiming that the saved intent is ready.
func IntegrationFingerprint(loaded config.Loaded) string {
	values := map[string]string{}
	for name, value := range loaded.Environment {
		if _, known := loaded.Catalog.LookupSetting(name); known || name == "INTEGRATION_HOST_LINKS" {
			values[name] = value
		}
	}
	return appoperation.StateDigest(struct {
		Values    map[string]string
		Requested []string
		Allowed   bool
	}{values, loaded.Integrations.Requested, loaded.Integrations.AllowsCodingTools})
}
