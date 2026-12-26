package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
)

func (execution *Execution) profileProvisionChanged() bool {
	p := execution.ProfileProvision
	return p != nil && (p.Endpoint != nil || p.RequiresPowerCycle || len(p.ChangedProfiles) != 0 || len(p.StartupSeeds) != 0)
}

func (execution *Execution) profileProvisionConsequences() []string {
	if !execution.profileProvisionChanged() {
		return nil
	}
	return execution.ProfileProvision.Policy(command.Definition{}, execution.Loaded.Context).Consequences
}

func (service *Service) PrepareProvision(ctx context.Context, initial config.Loaded, execution *Execution) error {
	profile := execution.RequestedProfile
	if profile == "" {
		return nil
	}
	available, err := profiles.Provisionable(service.RepositoryRoot)
	if err != nil {
		return err
	}
	// A preset may configure an environment without owning an installation hook.
	if !slices.Contains(available, profile) {
		return nil
	}
	var scope config.SettingScope // Init saves the profile with its yard.
	execution.ProfileProvision, err = service.Profiles().PrepareProvision(execution.Loaded, profile, scope)
	if err != nil {
		return err
	}
	var draft *profiles.SettingsDraft
	if execution.Bootstrap != nil {
		draft = &profiles.SettingsDraft{SourcePath: execution.Bootstrap.SourcePath, Content: execution.Bootstrap.Content}
	}
	var notes []string
	execution.ProfileProvision.Endpoint, notes, err = service.Profiles().PrepareProvisionEndpoint(initial, execution.ProfileProvision.Profiles, service.OwnerAddresses, draft)
	if err != nil {
		return err
	}
	for _, note := range notes {
		fmt.Fprintln(service.Diagnostics, note)
	}
	if endpoint := execution.ProfileProvision.Endpoint; endpoint != nil && execution.Bootstrap != nil {
		execution.Bootstrap.Content = endpoint.Content
	}
	return service.ObserveProvision(ctx, execution)
}

func (service *Service) ObserveProvision(ctx context.Context, execution *Execution) (err error) {
	p := execution.ProfileProvision
	if p == nil {
		return nil
	}
	if p.StartupSlots == nil {
		p.StartupSlots = []resource.Definition{}
		for _, definition := range service.Resources().SelectedStartup(execution.Loaded) {
			if slices.Contains(p.Profiles, definition.Profile) {
				p.StartupSlots = append(p.StartupSlots, definition)
			}
		}
	}
	pending := execution.Bootstrap != nil
	for _, step := range execution.Plan.Steps {
		if !step.Converged && (step.Stage.ID == ports.ReconcileStageIncus || step.Stage.ID == ports.ReconcileStageProject || step.Stage.ID == ports.ReconcileStageInstance || step.Stage.ID == ports.ReconcileStageProvision) {
			pending = true
		}
	}
	// A partially initialized host may not have Incus access yet. Settings and
	// addresses remain exact; instance ownership is checked after reconciliation
	// and before provisioning or updating an existing registration's endpoint.
	if err := p.Endpoint.CheckWithInstance(ctx, service.Profiles(), !pending); err != nil {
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
		definitions := service.Resources().SelectedStartup(execution.Loaded)
		if len(definitions) == 0 {
			return nil
		}
		deferInspection := execution.Bootstrap != nil
		for _, step := range execution.Plan.Steps {
			if !step.Converged && step.Stage.ID == ports.ReconcileStageIncus {
				deferInspection = true
			}
		}
		var instance ports.InstanceInfo
		var instanceErr error
		if !deferInspection {
			incus := service.Incus()
			instance, instanceErr = incus.Instance(ctx, execution.Loaded.Context.IncusProject, execution.Loaded.Context.YardInstanceName)
			if instanceErr != nil && !errors.Is(instanceErr, ports.ErrInstanceNotFound) && !errors.Is(instanceErr, ports.ErrIncusUnavailable) {
				return instanceErr
			}
		}
		p.StartupSeedDeferred = deferInspection || instanceErr != nil
		for _, definition := range definitions {
			if slices.Contains(p.Profiles, definition.Profile) {
				if instanceErr == nil {
					eligible, err := resources.StartupSeedEligible(execution.Loaded, instance, definition)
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
	return service.Profiles().ObserveProvision(ctx, execution.Loaded, command.Definition{Family: command.FamilyProvision}, p)
}

func (service *Service) RunProvision(ctx context.Context, execution *Execution, orchestrator *application.Orchestrator, plan domain.OperationPlan, output io.Writer) (domain.AdapterResult, error) {
	p := execution.ProfileProvision
	endpoint := p.Endpoint
	// Init already wrote the approved bootstrap, or canonicalized its integration
	// selection. Accept only those exact bytes before updating the endpoint baseline.
	if endpoint != nil {
		expected := endpoint.Before.Content
		if execution.Bootstrap != nil {
			expected = execution.Bootstrap.Content
		} else if selection := execution.IntegrationSelection; selection != nil && selection.write != nil {
			expected = selection.write.Content
		}
		current, err := config.ReadPersistentFileSnapshot(endpoint.Initial.Context.Paths.ConfigHome, endpoint.Path)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if !bytes.Equal(current.Content, expected) {
			return domain.AdapterResult{}, domain.ErrPlanStale
		}
		fresh, err := config.Load(config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot, OperatorHome: execution.Loaded.Context.Paths.OperatorHome, YardName: execution.Loaded.Context.YardName, Environment: service.BaseEnvironment})
		if err != nil {
			return domain.AdapterResult{}, err
		}
		for name, trace := range endpoint.Initial.Settings {
			value := trace.EffectiveValue
			if name == "CODING_TOOL_INTEGRATIONS" || name == "AGENTS" {
				continue
			}
			if execution.Bootstrap != nil && endpoint.Values[name] != "" {
				value = endpoint.Values[name]
			}
			if fresh.Settings[name].EffectiveValue != value {
				return domain.AdapterResult{}, fmt.Errorf("%w: setting %s changed during init", domain.ErrPlanStale, name)
			}
		}
		endpoint.Initial, endpoint.Before, endpoint.Draft = fresh, current, nil
		if execution.Bootstrap != nil {
			endpoint.Content = current.Content
		}
		if execution.IntegrationSelection != nil && execution.Bootstrap == nil {
			endpoint.Content = current.Content
			for name, value := range endpoint.Values {
				endpoint.Content, err = service.Catalog.EditPersistentAssignmentContent(endpoint.Path, endpoint.Content, name, &value)
				if err != nil {
					return domain.AdapterResult{}, err
				}
			}
		}
		if err := endpoint.Check(ctx, service.Profiles()); err != nil {
			return domain.AdapterResult{}, err
		}
		execution.Loaded = fresh
	}
	return service.Provision(ctx, orchestrator, execution.Loaded, plan, p, output)
}
