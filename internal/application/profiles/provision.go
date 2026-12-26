package profiles

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Provision is one planned provision of profiles in a yard.
type Provision struct {
	ExplicitProfile     string
	Scope               config.SettingScope
	Endpoint            *ProvisionEndpoint
	Profiles            []string
	bindings            map[string]profile.ProvisionBinding
	ChangedProfiles     []string
	approvedProfiles    []application.ProvisionProfileStep
	approvedPowerCycle  bool
	StartupSeeds        []resource.Definition
	StartupSlots        []resource.Definition
	StartupSeedDeferred bool
	RequiresPowerCycle  bool
	List                bool
}

// PrepareProvision selects the profiles to provision: the named one, or those
// of the yard.
func (service *Service) PrepareProvision(loaded config.Loaded, want string, scope config.SettingScope) (*Provision, error) {
	available, err := Provisionable(service.RepositoryRoot)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]bool, len(available))
	for _, name := range available {
		byName[name] = true
	}
	selected := strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])
	if want != "" {
		selected = []string{want}
	}
	// Project inventory cannot expand the yard's active profile set.
	seen := make(map[string]bool, len(selected))
	names := make([]string, 0, len(selected))
	for _, name := range selected {
		scope, err := config.ProfileProvisionScope(filepath.Join(service.RepositoryRoot, "config"), name)
		if err != nil {
			return nil, err
		}
		if scope == "dedicated" && (loaded.Environment["EXCLUSIVE_ENVIRONMENT_PROFILE"] != name ||
			!slices.Contains(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"]), name)) {
			if want == name {
				return nil, fmt.Errorf("profile %q requires the selected dedicated-yard preset", name)
			}
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		if !byName[name] {
			if want != "" {
				_, err := profile.ResolvePackage(service.RepositoryRoot, name)
				if errors.Is(err, os.ErrNotExist) {
					return nil, domain.UsageError{Cause: fmt.Errorf("unknown environment profile %q", name)}
				}
				if err != nil {
					return nil, err
				}
			}
			continue
		}
		names = append(names, name)
	}
	bindings := make(map[string]profile.ProvisionBinding, len(names))
	for _, name := range names {
		pkg, err := profile.ResolvePackage(service.RepositoryRoot, name)
		if err != nil {
			return nil, err
		}
		binding, err := config.ProfileProvisionBinding(pkg, loaded.Environment)
		if err != nil {
			return nil, err
		}
		bindings[name] = binding
	}
	return &Provision{Profiles: names, bindings: bindings, ExplicitProfile: want, Scope: cmp.Or(scope, config.ScopeYard)}, nil
}

// Provisionable are the installed profiles with an installation hook.
func Provisionable(root string) ([]string, error) {
	packages, err := profile.Packages(root)
	if err != nil {
		return nil, err
	}
	profiles := make([]string, 0, len(packages))
	for _, pkg := range packages {
		if pkg.Provision == nil {
			continue
		}
		if _, err := pkg.BindProvision(); err != nil {
			return nil, err
		}
		profiles = append(profiles, pkg.Name)
	}
	return profiles, nil
}

// Policy is the provision as the operator confirms it.
func (execution *Provision) Policy(
	definition command.Definition,
	yard domain.Context,
) domain.CommandPolicy {
	profiles := execution.ChangedProfiles
	if execution.RequiresPowerCycle {
		profiles = execution.Profiles
	}
	consequences := []string{
		fmt.Sprintf("provision profiles [%s] in %s", strings.Join(profiles, ", "), yard.YardInstanceName),
		"temporarily start the yard if required and restore its desired power",
	}
	consequences = append(consequences, execution.Endpoint.Consequences()...)
	for _, definition := range execution.StartupSeeds {
		consequences = append(consequences, "arm first-start activation of "+definition.Command+" after provisioning; no public ingress is opened yet")
	}
	return domain.CommandPolicy{
		Name: definition.Name, Effect: domain.CommandEffect(definition.Effect),
		RemotePolicy: domain.RemotePolicy(definition.Remote), Consequences: consequences,
	}
}

// ActionPlan is what the provision changes now.
func (execution *Provision) ActionPlan(
	definition command.Definition,
	yard domain.Context,
) (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil || execution.List {
		return "", domain.ActionDelta{}, errors.New("provision execution is required")
	}
	changed := execution.RequiresPowerCycle || len(execution.ChangedProfiles) != 0 || execution.Endpoint != nil || len(execution.StartupSeeds) != 0
	delta := domain.ActionDelta{Changed: changed}
	if changed {
		delta.Consequences = execution.Policy(definition, yard).Consequences
	}
	return "yard.provision", delta, nil
}

// CaptureApproved freezes the first successful assessment; later observations
// update the live delta only, never broaden the approved profile decisions.
func (execution *Provision) CaptureApproved(conditional bool) {
	if execution.approvedProfiles != nil {
		return
	}
	execution.approvedProfiles = make([]application.ProvisionProfileStep, 0, len(execution.Profiles))
	for _, name := range execution.Profiles {
		execution.approvedProfiles = append(execution.approvedProfiles, application.ProvisionProfileStep{
			Profile: name, Converged: !conditional && !slices.Contains(execution.ChangedProfiles, name), Conditional: conditional,
			Binding: execution.bindings[name],
		})
	}
	execution.approvedPowerCycle = execution.RequiresPowerCycle || conditional
}

// ObserveProvision assesses what is left to provision.
func (service *Service) ObserveProvision(
	ctx context.Context,
	loaded config.Loaded,
	definition command.Definition,
	execution *Provision,
) (err error) {
	if execution == nil || execution.List {
		return errors.New("provision execution is required")
	}
	defer func() {
		if err == nil {
			if execution.StartupSlots == nil {
				execution.StartupSlots = []resource.Definition{}
				for _, resource := range service.SelectedStartup(loaded) {
					if slices.Contains(execution.Profiles, resource.Profile) {
						execution.StartupSlots = append(execution.StartupSlots, resource)
					}
				}
			}
			execution.CaptureApproved(execution.RequiresPowerCycle)
		}
	}()
	execution.ChangedProfiles = nil
	execution.RequiresPowerCycle = false
	execution.StartupSeeds = nil
	execution.StartupSeedDeferred = false
	if err := execution.Endpoint.Check(ctx, service); err != nil {
		return err
	}
	if len(execution.Profiles) == 0 {
		return nil
	}
	instance, err := service.Incus.Instance(
		ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName,
	)
	if err != nil {
		return err
	}
	for _, definition := range service.SelectedStartup(loaded) {
		if !slices.Contains(execution.Profiles, definition.Profile) {
			continue
		}
		eligible, err := resources.StartupSeedEligible(loaded, instance, definition)
		if err != nil {
			return err
		}
		if eligible {
			execution.StartupSeeds = append(execution.StartupSeeds, definition)
		}
	}
	if strings.EqualFold(instance.Status, "stopped") {
		execution.RequiresPowerCycle = true
		execution.ChangedProfiles = append([]string(nil), execution.Profiles...)
		return nil
	}
	if !strings.EqualFold(instance.Status, "running") {
		return fmt.Errorf("cannot assess provision while yard state is %q", instance.Status)
	}
	runner := service.CheckRunner(loaded, definition)
	contextValues := service.CommandContext(loaded)
	for _, profile := range execution.Profiles {
		binding := execution.bindings[profile]
		if err := binding.Check(); err != nil {
			return fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
		}
		result, diagnostics, err := runner.Run(ctx, domain.AdapterRequest{
			Schema: domain.AdapterProtocolSchema, OperationID: service.OperationID,
			Adapter: "provision", Action: "profile-check",
			Arguments: []string{"--check", profile}, Context: contextValues,
			Input: map[string]any{"profileBinding": binding},
		}, nil)
		if err != nil {
			return fmt.Errorf("check provision profile %q: %w", profile, err)
		}
		if result.Status != "ok" {
			return fmt.Errorf("check provision profile %q: adapter returned %s", profile, result.Status)
		}
		switch strings.TrimSpace(diagnostics) {
		case "converged":
		case "changed":
			execution.ChangedProfiles = append(execution.ChangedProfiles, profile)
		default:
			return fmt.Errorf("check provision profile %q: invalid check result", profile)
		}
	}
	return nil
}

// ProvisionReporter shows the progress of a provision as it happens.
type ProvisionReporter interface {
	application.ProvisionReporter
	NothingSelected()
	// Diagnostics is the adapter's own output.
	Diagnostics(string)
}

// Provision carries out the confirmed provision.
func (service *Service) Provision(
	ctx context.Context,
	orchestrator *application.Orchestrator,
	loaded config.Loaded,
	plan domain.OperationPlan,
	execution *Provision,
	reporter ProvisionReporter,
) (domain.AdapterResult, error) {
	if execution == nil || execution.List {
		return domain.AdapterResult{}, errors.New("provision execution is required")
	}
	if len(execution.Profiles) == 0 {
		reporter.NothingSelected()
		return domain.AdapterResult{
			Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Status: "ok",
			Output: map[string]any{"profiles": 0},
		}, nil
	}
	instance, err := service.Incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	contextValues := service.CommandContext(loaded)
	contextValues["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
	if weight := instance.Config["user.subyard.vm_cpu_weight"]; weight != "" {
		contextValues["VM_CPU_WEIGHT"] = weight
	}
	preauthorized, err := service.AuthorizeStart(ctx, loaded, instance)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if preauthorized {
		contextValues["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	}
	power, err := service.Power()
	if err != nil {
		return domain.AdapterResult{}, err
	}
	var guardStart func(context.Context, func() error) error
	if network := service.Network([]domain.Context{loaded.Context}); network != nil {
		guardStart = func(ctx context.Context, start func() error) error {
			return network.WithStart(ctx, yardnetwork.ContextYard(loaded.Context), start)
		}
	}
	orchestrator.Runner = application.ProvisionRunner{
		Power: power, Physical: orchestrator.Runner, GuardStart: guardStart,
		Yard: loaded.Context, Profiles: execution.Profiles, ApprovedProfiles: slices.Clone(execution.approvedProfiles),
		AllowTemporaryStart: execution.approvedPowerCycle, Reporter: reporter,
	}
	request := domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID,
		Adapter: "provision", Action: "apply", Context: contextValues,
	}
	result, stderr, err := orchestrator.RunAdapter(ctx, plan, request, nil)
	reporter.Diagnostics(stderr)
	if err == nil && result.Status == "ok" {
		err = execution.Endpoint.Apply(ctx, service)
		if err == nil && len(execution.StartupSeeds) != 0 {
			unlock, lockErr := service.Hold(ctx, loaded)
			if lockErr != nil {
				return result, lockErr
			}
			defer unlock()
			for _, definition := range execution.StartupSeeds {
				instance, readErr := service.Incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
				if readErr != nil {
					err = readErr
					break
				}
				eligible, readErr := resources.StartupSeedEligible(loaded, instance, definition)
				if readErr != nil {
					err = readErr
					break
				}
				if !eligible {
					if execution.StartupSeedDeferred {
						continue
					}
					err = domain.ErrPlanStale
					break
				}
				if err = service.SetStartupIntent(ctx, loaded, definition, "", resources.StartupPending); err != nil {
					break
				}
			}
		}
	}
	return result, err
}

// OperationSteps are the steps of the provision plan.
func (execution *Provision) OperationSteps(loaded config.Loaded) []domain.OperationStep {
	if execution == nil {
		return nil
	}
	target := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
	steps := []domain.OperationStep{}
	if execution.Endpoint != nil {
		steps = append(steps, domain.OperationStep{ID: "provision.endpoint", Target: execution.Endpoint.Path, Observed: "captured protected registration",
			Desired: fmt.Sprint(execution.Endpoint.Values), Decision: domain.StepApply,
			Preconditions: []string{"captured source, owner interface and address remain valid"}, Verify: "read exact published endpoint settings and validate mode",
			Consequence: strings.Join(execution.Endpoint.Consequences(), "; ")})
	}
	decision, observed := domain.StepState(!execution.RequiresPowerCycle, false)
	steps = append(steps, domain.OperationStep{ID: "provision.power", Target: target, Observed: observed, Desired: "temporarily running; restore captured desired power",
		Decision: decision, Preconditions: []string{"native power and start safety guards pass"}, Verify: "native power restoration verified", Consequence: "temporarily start the yard if required and restore its desired power"})
	for _, profile := range execution.Profiles {
		conditional := execution.RequiresPowerCycle
		decision, observed := domain.StepState(!slices.Contains(execution.ChangedProfiles, profile), conditional)
		steps = append(steps, domain.OperationStep{ID: "provision.profile." + profile, Target: target + ":profile " + profile,
			Observed: observed, Desired: "converged profile " + profile, Decision: decision,
			Preconditions: []string{"captured profile selection and native profile-check contract are unchanged"}, DependsOn: []string{"provision.power"},
			Verify: "native profile check returns converged", Consequence: "provision profile " + profile})
	}
	for _, definition := range execution.StartupSlots {
		eligible := slices.ContainsFunc(execution.StartupSeeds, func(seed resource.Definition) bool { return seed.Command == definition.Command })
		decision, observed := domain.StepState(!eligible, execution.StartupSeedDeferred)
		steps = append(steps, domain.OperationStep{ID: "provision.startup." + definition.Name, Target: target + ":" + resources.StartupIntentKey(definition),
			Observed: observed, Desired: "pending first-start resource activation", Decision: decision,
			Preconditions: []string{"native startup seed ownership is clean; no public ingress is opened"}, DependsOn: []string{"provision.profile." + definition.Profile},
			Verify: "read native startup intent pending or already enabled", Consequence: "arm first-start activation of " + definition.Command})
	}
	return steps
}

// StateBinding identifies the approved provision.
func (execution *Provision) StateBinding() string {
	if execution == nil {
		return ""
	}
	type endpoint struct {
		Path      string
		Before    config.PersistentFileSnapshot
		Content   []byte
		Values    map[string]string
		Contracts any
	}
	var saved *endpoint
	if execution.Endpoint != nil {
		saved = &endpoint{execution.Endpoint.Path, execution.Endpoint.Before, execution.Endpoint.Content, execution.Endpoint.Values, execution.Endpoint.contracts}
	}
	return appoperation.StateDigest(struct {
		Profiles any
		Power    bool
		Endpoint *endpoint
		Seeds    any
	}{execution.approvedProfiles, execution.approvedPowerCycle, saved, execution.StartupSeeds})
}
