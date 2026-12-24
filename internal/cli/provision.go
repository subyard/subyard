package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
)

type provisionExecution struct {
	explicitProfile     string
	scope               config.SettingScope
	endpoint            *provisionEndpoint
	profiles            []string
	bindings            map[string]profile.ProvisionBinding
	changedProfiles     []string
	approvedProfiles    []application.ProvisionProfileStep
	approvedPowerCycle  bool
	startupSeeds        []resource.Definition
	startupSlots        []resource.Definition
	startupSeedDeferred bool
	requiresPowerCycle  bool
	list                bool
}

type provisionReporter struct{ output io.Writer }

func (reporter provisionReporter) ProfileStarted(name string) {
	fmt.Fprintf(reporter.output, "  [ .. ] provisioning %s\n", name)
}

func (reporter provisionReporter) ProfileCompleted(name string) {
	fmt.Fprintf(reporter.output, "  [ ok ] provisioned %s\n", name)
}

// provisionRequest is a provision invocation. scope is the settings level that
// records a newly enabled profile.
type provisionRequest struct {
	profile string
	list    bool
	scope   config.SettingScope
}

func parseProvisionArguments(arguments []string) (provisionRequest, error) {
	request := provisionRequest{scope: config.ScopeYard}
	scoped := false
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "-y", "--yes":
		case "-l", "--list":
			request.list = true
		case "--scope":
			if index++; scoped || index == len(arguments) || !grammar.ProfileScope(arguments[index]) {
				return request, errors.New("--scope accepts one of shared, host or yard")
			}
			scoped, request.scope = true, config.SettingScope(arguments[index])
		case "--git":
			return request, errors.New("provision saves a new profile in local settings; use config set ENVIRONMENT_PROFILES_ADD with --git to save it in Git")
		case "-h", "--help":
			return request, errors.New("help is not an executable provision operation")
		default:
			if strings.HasPrefix(argument, "-") {
				return request, fmt.Errorf("unknown option %q", argument)
			}
			if request.profile != "" {
				return request, errors.New("provision accepts at most one profile")
			}
			if !domain.SafeName(argument) {
				return request, fmt.Errorf("invalid profile %q", argument)
			}
			request.profile = argument
		}
	}
	if request.list && request.profile != "" {
		return request, errors.New("--list does not accept a profile")
	}
	if scoped && request.profile == "" {
		return request, errors.New("--scope requires a profile")
	}
	return request, nil
}

func (cli *CLI) prepareProvisionExecution(
	loaded config.Loaded,
	arguments []string,
	project *projects.Execution,
) (*provisionExecution, error) {
	request, err := parseProvisionArguments(arguments)
	if err != nil {
		return nil, domain.UsageError{Cause: err}
	}
	want := request.profile

	available, err := provisionableProfiles(cli.options.RepositoryRoot)
	if err != nil {
		return nil, err
	}
	if request.list {
		return &provisionExecution{profiles: available, list: true}, nil
	}
	byName := make(map[string]bool, len(available))
	for _, profile := range available {
		byName[profile] = true
	}
	selected := strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])
	if want != "" {
		selected = []string{want}
	}
	// Project inventory cannot expand the yard's active profile set.
	seen := make(map[string]bool, len(selected))
	profiles := make([]string, 0, len(selected))
	for _, name := range selected {
		scope, err := config.ProfileProvisionScope(filepath.Join(cli.options.RepositoryRoot, "config"), name)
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
				_, err := profile.ResolvePackage(cli.options.RepositoryRoot, name)
				if errors.Is(err, os.ErrNotExist) {
					return nil, domain.UsageError{Cause: fmt.Errorf("unknown environment profile %q", name)}
				}
				if err != nil {
					return nil, err
				}
			}
			continue
		}
		profiles = append(profiles, name)
	}
	bindings := make(map[string]profile.ProvisionBinding, len(profiles))
	for _, name := range profiles {
		pkg, err := profile.ResolvePackage(cli.options.RepositoryRoot, name)
		if err != nil {
			return nil, err
		}
		binding, err := config.ProfileProvisionBinding(pkg, loaded.Environment)
		if err != nil {
			return nil, err
		}
		bindings[name] = binding
	}
	return &provisionExecution{profiles: profiles, bindings: bindings, explicitProfile: want, scope: request.scope}, nil
}

func provisionableProfiles(root string) ([]string, error) {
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

func (execution *provisionExecution) policy(
	definition command.Definition,
	yard domain.Context,
) domain.CommandPolicy {
	profiles := execution.changedProfiles
	if execution.requiresPowerCycle {
		profiles = execution.profiles
	}
	consequences := []string{
		fmt.Sprintf("provision profiles [%s] in %s", strings.Join(profiles, ", "), yard.YardInstanceName),
		"temporarily start the yard if required and restore its desired power",
	}
	consequences = append(consequences, execution.endpoint.consequences()...)
	for _, definition := range execution.startupSeeds {
		consequences = append(consequences, "arm first-start activation of "+definition.Command+" after provisioning; no public ingress is opened yet")
	}
	return domain.CommandPolicy{
		Name: definition.Name, Effect: domain.CommandEffect(definition.Effect),
		RemotePolicy: domain.RemotePolicy(definition.Remote), Consequences: consequences,
	}
}

func (execution *provisionExecution) actionPlan(
	definition command.Definition,
	yard domain.Context,
) (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil || execution.list {
		return "", domain.ActionDelta{}, errors.New("provision execution is required")
	}
	changed := execution.requiresPowerCycle || len(execution.changedProfiles) != 0 || execution.endpoint != nil || len(execution.startupSeeds) != 0
	delta := domain.ActionDelta{Changed: changed}
	if changed {
		delta.Consequences = execution.policy(definition, yard).Consequences
	}
	return "yard.provision", delta, nil
}

// captureApproved freezes the first successful assessment; later observations
// update the live delta only, never broaden the approved profile decisions.
func (execution *provisionExecution) captureApproved(conditional bool) {
	if execution.approvedProfiles != nil {
		return
	}
	execution.approvedProfiles = make([]application.ProvisionProfileStep, 0, len(execution.profiles))
	for _, name := range execution.profiles {
		execution.approvedProfiles = append(execution.approvedProfiles, application.ProvisionProfileStep{
			Profile: name, Converged: !conditional && !slices.Contains(execution.changedProfiles, name), Conditional: conditional,
			Binding: execution.bindings[name],
		})
	}
	execution.approvedPowerCycle = execution.requiresPowerCycle || conditional
}

func (cli *CLI) observeProvisionExecution(
	ctx context.Context,
	loaded config.Loaded,
	definition command.Definition,
	execution *provisionExecution,
) (err error) {
	if execution == nil || execution.list {
		return errors.New("provision execution is required")
	}
	defer func() {
		if err == nil {
			if execution.startupSlots == nil {
				execution.startupSlots = []resource.Definition{}
				for _, resource := range cli.selectedStartupResources(loaded) {
					if slices.Contains(execution.profiles, resource.Profile) {
						execution.startupSlots = append(execution.startupSlots, resource)
					}
				}
			}
			execution.captureApproved(execution.requiresPowerCycle)
		}
	}()
	execution.changedProfiles = nil
	execution.requiresPowerCycle = false
	execution.startupSeeds = nil
	execution.startupSeedDeferred = false
	if err := execution.endpoint.check(ctx, cli); err != nil {
		return err
	}
	if len(execution.profiles) == 0 {
		return nil
	}
	incusPort, _ := cli.statusPorts()
	instance, err := incusPort.Instance(
		ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName,
	)
	if err != nil {
		return err
	}
	for _, definition := range cli.selectedStartupResources(loaded) {
		if !slices.Contains(execution.profiles, definition.Profile) {
			continue
		}
		eligible, err := startupSeedEligible(loaded, instance, definition)
		if err != nil {
			return err
		}
		if eligible {
			execution.startupSeeds = append(execution.startupSeeds, definition)
		}
	}
	if strings.EqualFold(instance.Status, "stopped") {
		execution.requiresPowerCycle = true
		execution.changedProfiles = append([]string(nil), execution.profiles...)
		return nil
	}
	if !strings.EqualFold(instance.Status, "running") {
		return fmt.Errorf("cannot assess provision while yard state is %q", instance.Status)
	}
	runner := cli.operationOrchestrator(
		cli.operationID(), loaded, nil, &definition,
	).Runner
	contextValues := structuredCommandContext(loaded)
	for _, profile := range execution.profiles {
		binding := execution.bindings[profile]
		if err := binding.Check(); err != nil {
			return fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
		}
		result, diagnostics, err := runner.Run(ctx, domain.AdapterRequest{
			Schema: domain.AdapterProtocolSchema, OperationID: cli.operationID(),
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
			execution.changedProfiles = append(execution.changedProfiles, profile)
		default:
			return fmt.Errorf("check provision profile %q: invalid check result", profile)
		}
	}
	return nil
}

func (execution *provisionExecution) printList(output io.Writer) {
	if len(execution.profiles) == 0 {
		fmt.Fprintln(output, "No provisionable profiles")
		return
	}
	fmt.Fprintln(output, "Provisionable profiles:")
	for _, profile := range execution.profiles {
		fmt.Fprintf(output, "  %s\n", profile)
	}
}

func (cli *CLI) executeProvision(
	ctx context.Context,
	orchestrator *application.Orchestrator,
	loaded config.Loaded,
	plan domain.OperationPlan,
	execution *provisionExecution,
	diagnostics io.Writer,
) (domain.AdapterResult, error) {
	if execution == nil || execution.list {
		return domain.AdapterResult{}, errors.New("provision execution is required")
	}
	if len(execution.profiles) == 0 {
		fmt.Fprintln(diagnostics, "  [ ok ] No profile provision hook selected")
		return domain.AdapterResult{
			Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Status: "ok",
			Output: map[string]any{"profiles": 0},
		}, nil
	}
	incusPort, _ := cli.statusPorts()
	instance, err := incusPort.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	contextValues := structuredCommandContext(loaded)
	contextValues["SUBYARD_DISPATCHER_PATH"] = cli.options.DispatcherPath
	if weight := instance.Config["user.subyard.vm_cpu_weight"]; weight != "" {
		contextValues["VM_CPU_WEIGHT"] = weight
	}
	if strings.EqualFold(instance.Status, "stopped") && cli.options.AdapterRunner == nil {
		if err := cli.prepareNetworkManagerPrivileges(
			ctx, diagnostics, cli.effectiveUID(), "provision",
		); err != nil {
			return domain.AdapterResult{}, err
		}
		if contextValues["VM_CPU_WEIGHT"] != "" {
			if err := cli.prepareSudoPrivileges(ctx, diagnostics, cli.effectiveUID(), "provision"); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		if cli.sudoPreauthorized() {
			contextValues["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
		}
	}
	power, err := cli.lifecyclePowerService()
	if err != nil {
		return domain.AdapterResult{}, err
	}
	var guardStart func(context.Context, func() error) error
	if service := cli.networkService([]domain.Context{loaded.Context}); service != nil {
		guardStart = func(ctx context.Context, start func() error) error {
			return service.WithStart(ctx, networkYard(loaded.Context), start)
		}
	}
	orchestrator.Runner = application.ProvisionRunner{
		Power: power, Physical: orchestrator.Runner, GuardStart: guardStart,
		Yard: loaded.Context, Profiles: execution.profiles, ApprovedProfiles: slices.Clone(execution.approvedProfiles),
		AllowTemporaryStart: execution.approvedPowerCycle, Reporter: provisionReporter{output: diagnostics},
	}
	request := domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID,
		Adapter: "provision", Action: "apply", Context: contextValues,
	}
	result, stderr, err := orchestrator.RunAdapter(ctx, plan, request, nil)
	writeAdapterDiagnostics(diagnostics, stderr)
	if err == nil && result.Status == "ok" {
		err = execution.endpoint.apply(ctx, cli)
		if err == nil && len(execution.startupSeeds) != 0 {
			unlock, lockErr := lockIntegrationYard(ctx, loaded)
			if lockErr != nil {
				return result, lockErr
			}
			defer unlock()
			for _, definition := range execution.startupSeeds {
				instance, readErr := incusPort.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
				if readErr != nil {
					err = readErr
					break
				}
				eligible, readErr := startupSeedEligible(loaded, instance, definition)
				if readErr != nil {
					err = readErr
					break
				}
				if !eligible {
					if execution.startupSeedDeferred {
						continue
					}
					err = domain.ErrPlanStale
					break
				}
				if err = cli.setStartupIntent(ctx, loaded, definition, "", startupPending); err != nil {
					break
				}
			}
		}
	}
	return result, err
}
