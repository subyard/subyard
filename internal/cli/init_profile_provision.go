package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
)

func (cli *CLI) initProfileEndpointSetting(preset config.Loaded, name string) bool {
	for _, contract := range cli.resources.ProxyContracts(strings.Fields(preset.Environment["ENVIRONMENT_PROFILES"])) {
		if contract.IsOwnerIPv4Ingress() && (name == contract.AdvertiseHostSetting || name == contract.OwnerInterfaceSetting || name == contract.HostPortSetting) {
			return true
		}
	}
	return false
}

func (execution *initExecution) profileProvisionChanged() bool {
	p := execution.profileProvision
	return p != nil && (p.Endpoint != nil || p.RequiresPowerCycle || len(p.ChangedProfiles) != 0 || len(p.StartupSeeds) != 0)
}

func (execution *initExecution) profileProvisionConsequences() []string {
	if !execution.profileProvisionChanged() {
		return nil
	}
	return execution.profileProvision.Policy(command.Definition{}, execution.loaded.Context).Consequences
}

func (cli *CLI) prepareInitProfileProvision(ctx context.Context, initial config.Loaded, execution *initExecution, arguments []string) error {
	request, err := parseInitArguments(arguments)
	if err != nil || request.profile == "" {
		return err
	}
	available, err := profiles.Provisionable(cli.options.RepositoryRoot)
	if err != nil {
		return err
	}
	// A preset may configure an environment without owning an installation hook.
	if !slices.Contains(available, request.profile) {
		return nil
	}
	execution.profileProvision, err = cli.prepareProvisionExecution(execution.loaded, []string{request.profile}, nil)
	if err != nil {
		return err
	}
	readAddresses := cli.provisionEndpointAddresses
	if readAddresses == nil {
		readAddresses = hostruntime.OwnerIPv4Addresses
	}
	var draft *profiles.SettingsDraft
	if execution.bootstrap != nil {
		draft = &profiles.SettingsDraft{SourcePath: execution.bootstrap.sourcePath, Content: execution.bootstrap.content}
	}
	var notes []string
	execution.profileProvision.Endpoint, notes, err = cli.profileService().PrepareProvisionEndpoint(initial, execution.profileProvision.Profiles, readAddresses, draft)
	if err != nil {
		return err
	}
	for _, note := range notes {
		fmt.Fprintln(cli.options.Stderr, note)
	}
	if endpoint := execution.profileProvision.Endpoint; endpoint != nil && execution.bootstrap != nil {
		execution.bootstrap.content = endpoint.Content
	}
	return cli.observeInitProfileProvision(ctx, execution)
}

func (cli *CLI) observeInitProfileProvision(ctx context.Context, execution *initExecution) (err error) {
	p := execution.profileProvision
	if p == nil {
		return nil
	}
	if p.StartupSlots == nil {
		p.StartupSlots = []resource.Definition{}
		for _, definition := range cli.resourceService().SelectedStartup(execution.loaded) {
			if slices.Contains(p.Profiles, definition.Profile) {
				p.StartupSlots = append(p.StartupSlots, definition)
			}
		}
	}
	pending := execution.bootstrap != nil
	for _, step := range execution.plan.Steps {
		if !step.Converged && (step.Stage.ID == ports.ReconcileStageIncus || step.Stage.ID == ports.ReconcileStageProject || step.Stage.ID == ports.ReconcileStageInstance || step.Stage.ID == ports.ReconcileStageProvision) {
			pending = true
		}
	}
	// A partially initialized host may not have Incus access yet. Settings and
	// addresses remain exact; instance ownership is checked after reconciliation
	// and before provisioning or updating an existing registration's endpoint.
	if err := p.Endpoint.CheckWithInstance(ctx, cli.profileService(), !pending); err != nil {
		return err
	}
	if pending {
		defer func() {
			if err == nil {
				p.CaptureApproved(true)
			}
		}()
		p.ChangedProfiles = slices.Clone(p.Profiles)
		p.RequiresPowerCycle = true
		p.StartupSeeds = nil
		definitions := cli.resourceService().SelectedStartup(execution.loaded)
		if len(definitions) == 0 {
			return nil
		}
		deferInspection := execution.bootstrap != nil
		for _, step := range execution.plan.Steps {
			if !step.Converged && step.Stage.ID == ports.ReconcileStageIncus {
				deferInspection = true
			}
		}
		var instance ports.InstanceInfo
		var instanceErr error
		if !deferInspection {
			incus, _ := cli.statusPorts()
			instance, instanceErr = incus.Instance(ctx, execution.loaded.Context.IncusProject, execution.loaded.Context.YardInstanceName)
			if instanceErr != nil && !errors.Is(instanceErr, ports.ErrInstanceNotFound) && !errors.Is(instanceErr, ports.ErrIncusUnavailable) {
				return instanceErr
			}
		}
		p.StartupSeedDeferred = deferInspection || instanceErr != nil
		for _, definition := range definitions {
			if slices.Contains(p.Profiles, definition.Profile) {
				if instanceErr == nil {
					eligible, err := resources.StartupSeedEligible(execution.loaded, instance, definition)
					if err != nil {
						return err
					}
					if !eligible {
						continue
					}
				}
				p.StartupSeeds = append(p.StartupSeeds, definition)
			}
		}
		return nil
	}
	return cli.profileService().ObserveProvision(ctx, execution.loaded, command.Definition{Family: command.FamilyProvision}, p)
}

func (cli *CLI) executeInitProfileProvision(ctx context.Context, execution *initExecution, orchestrator *application.Orchestrator, plan domain.OperationPlan, output io.Writer) (domain.AdapterResult, error) {
	p := execution.profileProvision
	endpoint := p.Endpoint
	// Init already wrote the approved bootstrap, or canonicalized its integration
	// selection. Accept only those exact bytes before updating the endpoint baseline.
	if endpoint != nil {
		expected := endpoint.Before.Content
		if execution.bootstrap != nil {
			expected = execution.bootstrap.content
		} else if selection := execution.integrationSelection; selection != nil && selection.write != nil {
			expected = selection.write.Content
		}
		current, err := config.ReadPersistentFileSnapshot(endpoint.Initial.Context.Paths.ConfigHome, endpoint.Path)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if !bytes.Equal(current.Content, expected) {
			return domain.AdapterResult{}, domain.ErrPlanStale
		}
		fresh, err := config.Load(config.LoadOptions{Catalog: &cli.catalog, RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: execution.loaded.Context.Paths.OperatorHome, YardName: execution.loaded.Context.YardName, Environment: cli.baseEnv})
		if err != nil {
			return domain.AdapterResult{}, err
		}
		for name, trace := range endpoint.Initial.Settings {
			value := trace.EffectiveValue
			if name == "CODING_TOOL_INTEGRATIONS" || name == "AGENTS" {
				continue
			}
			if execution.bootstrap != nil && endpoint.Values[name] != "" {
				value = endpoint.Values[name]
			}
			if fresh.Settings[name].EffectiveValue != value {
				return domain.AdapterResult{}, fmt.Errorf("%w: setting %s changed during init", domain.ErrPlanStale, name)
			}
		}
		endpoint.Initial, endpoint.Before, endpoint.Draft = fresh, current, nil
		if execution.bootstrap != nil {
			endpoint.Content = current.Content
		}
		if execution.integrationSelection != nil && execution.bootstrap == nil {
			endpoint.Content = current.Content
			for name, value := range endpoint.Values {
				endpoint.Content, err = cli.catalog.EditPersistentAssignmentContent(endpoint.Path, endpoint.Content, name, &value)
				if err != nil {
					return domain.AdapterResult{}, err
				}
			}
		}
		if err := endpoint.Check(ctx, cli.profileService()); err != nil {
			return domain.AdapterResult{}, err
		}
		execution.loaded = fresh
	}
	definition := command.Definition{Family: command.FamilyProvision}
	orchestrator.Runner = cli.operationOrchestrator(plan.OperationID, execution.loaded, nil, &definition).Runner
	return cli.executeProvision(ctx, orchestrator, execution.loaded, plan, p, output)
}
