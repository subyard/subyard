package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
)

// A profile bootstrap composes desired configuration and init for provision or
// resource bring-up. Its caller owns assessment and the single confirmation.
type Bootstrap struct {
	profile       string
	command       string
	Loaded        config.Loaded
	Initial       config.Loaded
	Definition    resource.Definition
	Init          *Execution
	Ready         *Execution
	nativeBinding string
	SelectionPath string
	Selection     config.PersistentFileSnapshot
	SelectionEdit config.ProfileEdit
	Endpoint      *resourceendpoint.Plan
	Request       resourceendpoint.Request
	Manager       resourceendpoint.Manager
}

func (service *Service) PrepareResourceBootstrap(ctx context.Context, loaded config.Loaded, definition resource.Definition, arguments []string) (*Bootstrap, error) {
	if !definition.Bootstrap || len(arguments) == 0 || arguments[0] != definition.BringUp {
		return nil, nil
	}
	if err := service.MissingTools(loaded.Context.YardName); err != nil {
		return nil, err
	}
	bootstrap, err := service.PrepareBootstrap(ctx, loaded, definition.Profile, definition.Command, &definition, config.ScopeYard)
	if err != nil {
		return nil, err
	}
	if bootstrap.Init != nil {
		bootstrap.Init.ResourceCommand = definition.Command
		bootstrap.Init.ResourceArguments = slices.Clone(arguments)
		bootstrap.Init.ApprovePlatform()
	}
	return bootstrap, nil
}

// boundBootstrap is a bootstrap with the call state it runs with.
type boundBootstrap struct {
	bootstrap *Bootstrap
	service   *Service
}

// BindBootstrap returns nil without a bootstrap.
func (service *Service) BindBootstrap(bootstrap *Bootstrap) resources.Bootstrap {
	if bootstrap == nil {
		return nil
	}
	return boundBootstrap{bootstrap, service}
}

func (bound boundBootstrap) Augment(assessment domain.ActionAssessment) domain.ActionAssessment {
	return bound.bootstrap.Augment(assessment)
}

func (bound boundBootstrap) Steps() []domain.OperationStep { return bound.bootstrap.OperationSteps() }

func (bound boundBootstrap) StateBinding() string { return bound.bootstrap.StateBinding() }

func (bound boundBootstrap) Refresh(ctx context.Context) error {
	return bound.bootstrap.Refresh(ctx, bound.service)
}

func (bound boundBootstrap) Apply(ctx context.Context) error {
	return bound.bootstrap.Apply(ctx, bound.service)
}

// Shared activation path for explicit provision and resource bring-up. A new
// profile is recorded in the local settings of scope.
func (service *Service) PrepareBootstrap(ctx context.Context, loaded config.Loaded, profile, command string, resourceDefinition *resource.Definition, scope config.SettingScope) (*Bootstrap, error) {
	if resourceDefinition == nil {
		for _, resolution := range loaded.Settings["ENVIRONMENT_PROFILES"].Resolutions {
			if resolution.Status == "effective" && resolution.Scope == "command" {
				return nil, fmt.Errorf("cannot activate a profile with a temporary ENVIRONMENT_PROFILES override; configure the selected yard's persistent settings")
			}
		}
	}
	definition := resource.Definition{}
	if resourceDefinition != nil {
		definition = *resourceDefinition
	}
	bootstrap := &Bootstrap{Loaded: loaded, Initial: loaded, Definition: definition, profile: profile, command: command}
	bootstrap.Loaded.Environment = maps.Clone(loaded.Environment)
	edit, err := bootstrap.Loaded.PlanProfileEdit(scope, false, profile, true)
	if err != nil {
		return nil, err
	}
	if len(edit.Assignments) != 0 {
		bootstrap.SelectionEdit, bootstrap.Loaded = edit, edit.Loaded
		path, err := settings.ScalarPath(loaded, scope)
		if err != nil {
			return nil, err
		}
		bootstrap.SelectionPath = path
		bootstrap.Selection, err = settings.ReadTarget(path)
		if err != nil {
			return nil, err
		}
	}
	if !slices.Contains(strings.Fields(bootstrap.Loaded.Environment["ENVIRONMENT_PROFILES"]), profile) {
		return nil, errors.New("profile is disabled by the yard's capability constraints")
	}
	if err := bootstrap.checkSelectionSource(); err != nil {
		return nil, err
	}
	if definition.Endpoint != nil {
		host, port := config.ResourceEndpointOverrides(loaded, definition)
		bootstrap.Request = resourceendpoint.Request{
			Directory: filepath.Join(loaded.Context.Paths.DataHome, "resource-endpoints"),
			Yard:      loaded.Context.YardName, YardID: yards.LocalID(loaded.Context), Resource: definition.Profile + "." + definition.Name,
			Host: host, Port: port, PreferredPort: definition.Endpoint.PreferredPort,
		}
		reserved, err := service.ResourceReservedPorts(loaded, definition)
		if err != nil {
			return nil, err
		}
		bootstrap.Request.ReservedPorts = reserved
		bootstrap.Manager = service.Endpoints()
		endpoint, err := bootstrap.previewEndpoint(ctx)
		if err != nil && !(definition.Endpoint.Optional && errors.Is(err, resourceendpoint.ErrNoProvider)) {
			return nil, err
		}
		if err == nil {
			bootstrap.Endpoint = &endpoint
			bootstrap.Loaded.Environment[definition.Proxy.AdvertiseHostSetting] = endpoint.Host
			bootstrap.Loaded.Environment[definition.Proxy.HostPortSetting] = strconv.Itoa(endpoint.Port)
		}
	}
	if resourceDefinition == nil && bootstrap.SelectionPath == "" {
		var powerYards []domain.Context
		if !service.Supplied {
			if powerYards, err = service.Peers(bootstrap.Loaded, false); err != nil {
				return nil, err
			}
		}
		if runtime, ok := service.Open(bootstrap.Loaded, powerYards).(Platform); ok {
			ready, state, err := runtime.ProfileProvisionReady(ctx, profile)
			if err != nil {
				return nil, err
			}
			if ready {
				execution := &Execution{Loaded: bootstrap.Loaded, Mode: Reconcile, Platform: runtime}
				execution.HostID, execution.HostIDPending, err = configsync.ResolveHostID(loaded.Context.Paths.ConfigHome, loaded.Environment)
				if err != nil {
					return nil, err
				}
				if err := service.PrepareAdoption(ctx, execution, Request{Mode: Reconcile}, false); err != nil {
					return nil, err
				}
				owned, err := runtime.CheckStage(ctx, ports.ReconcileStageProject)
				if err != nil {
					return nil, err
				}
				if owned {
					owned, err = runtime.CheckStage(ctx, ports.ReconcileStageInstance)
					if err != nil {
						return nil, err
					}
				}
				if owned {
					bootstrap.Ready = execution
					bootstrap.nativeBinding = appoperation.StateDigest(state)
					return bootstrap, nil
				}
			}
		}
	}
	execution, err := service.Prepare(ctx, bootstrap.Loaded, Request{}, nil)
	if err != nil {
		return nil, err
	}
	if resourceDefinition == nil {
		execution.ProvisionProfile = profile
		execution.ApprovePlatform()
	}
	if bootstrap.SelectionPath != "" && execution.IntegrationSelection != nil {
		write := execution.IntegrationSelection.write
		if write == nil {
			return nil, fmt.Errorf("profile bootstrap requires a prepared integration settings write")
		}
		if write.Path == bootstrap.SelectionPath {
			write.Content, err = bootstrap.Loaded.Catalog.EditPersistentAssignmentsContent(write.Path, write.Content, bootstrap.SelectionEdit.Assignments)
			if err != nil {
				return nil, err
			}
		}
	}
	// An already initialized yard does not need the unconditional init hook retry:
	// the resource performs its own project reconciliation during bring-up.
	if execution.NeedsResourceInit() {
		bootstrap.Init = execution
	}
	return bootstrap, nil
}

func (execution *Execution) NeedsResourceInit() bool {
	return !execution.HooksOnly() || execution.HookPlan != nil && execution.HookPlan.HasMetadataRepair()
}

// Reserve configured owner ports even when another yard is stopped and its
// service has never acquired an endpoint record. Remote yards belong to a
// different owner and cannot consume ports here.
func (service *Service) ResourceReservedPorts(current config.Loaded, definition resource.Definition) ([]int, error) {
	names, err := config.YardNames(current.Context.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	settings := []string{}
	for _, field := range current.Catalog.SettingCatalog() {
		if field.HostListener {
			settings = append(settings, field.Name)
		}
	}
	for _, item := range service.Registry.Definitions() {
		if item.Proxy != nil && !slices.Contains(settings, item.Proxy.HostPortSetting) {
			settings = append(settings, item.Proxy.HostPortSetting)
		}
	}
	ports := []int{}
	for _, name := range names {
		loaded := current
		if name != current.Context.YardName {
			environment := maps.Clone(service.BaseEnvironment)
			// Command-scoped ports select this invocation's yard, not its peers.
			for _, setting := range settings {
				delete(environment, setting)
			}
			environment["SUBYARD_CONFIG_HOME"] = current.Context.Paths.ConfigHome
			environment["SUBYARD_HOME"] = current.Context.Paths.DataHome
			loaded, err = config.Load(config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot,
				OperatorHome: current.Context.Paths.OperatorHome, YardName: name, Environment: environment})
			if err != nil {
				return nil, fmt.Errorf("inspect owner ports for yard %s: %w", name, err)
			}
		}
		if loaded.Context.AccessKind == domain.AccessRemote {
			continue
		}
		for _, setting := range settings {
			if name == current.Context.YardName && setting == definition.Proxy.HostPortSetting {
				continue
			}
			if port, err := strconv.Atoi(loaded.Environment[setting]); err == nil && port > 0 && !slices.Contains(ports, port) {
				ports = append(ports, port)
			}
		}
	}
	slices.Sort(ports)
	return ports, nil
}

func (bootstrap *Bootstrap) previewEndpoint(ctx context.Context) (resourceendpoint.Plan, error) {
	bounded, cancel := context.WithTimeout(ctx, resources.PrepareTimeout)
	defer cancel()
	return bootstrap.Manager.Preview(bounded, bootstrap.Request)
}

func (bootstrap *Bootstrap) Augment(assessment domain.ActionAssessment) domain.ActionAssessment {
	if bootstrap == nil {
		return assessment
	}
	consequences := []string{}
	if bootstrap.SelectionPath != "" {
		consequences = append(consequences, "enable profile "+bootstrap.profile+" for yard "+bootstrap.Loaded.Context.YardName+" while preserving existing profiles; "+bootstrap.SelectionEdit.Describe())
	}
	if bootstrap.Endpoint != nil && (bootstrap.Endpoint.HostSource != "saved" || bootstrap.Endpoint.PortSource != "saved") {
		// Explicit overrides can already be recorded; an idempotent commit does not
		// change the route or existing client grants.
		host, port, exists, err := resourceendpoint.ReadSaved(bootstrap.Request.Directory, bootstrap.Request.Yard, func() (string, error) { return bootstrap.Request.YardID, nil }, bootstrap.Request.Resource)
		if err != nil || !exists || host != bootstrap.Endpoint.Host || port != bootstrap.Endpoint.Port {
			consequences = append(consequences, fmt.Sprintf("reserve owner endpoint %s:%d for this yard", bootstrap.Endpoint.Host, bootstrap.Endpoint.Port))
		}
	}
	if bootstrap.Init != nil {
		consequences = append(consequences, bootstrap.Init.Consequences()...)
	}
	if len(consequences) != 0 {
		assessment.Changed = true
		assessment.Consequences = append(consequences, assessment.Consequences...)
	}
	return assessment
}

func (bootstrap *Bootstrap) Refresh(ctx context.Context, service *Service) error {
	if bootstrap == nil {
		return nil
	}
	fresh, err := config.Load(config.LoadOptions{
		Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot,
		OperatorHome: bootstrap.Initial.Environment["SUBYARD_OPERATOR_HOME"],
		YardName:     bootstrap.Initial.Context.YardName,
		Environment:  service.BaseEnvironment,
	})
	if err != nil {
		return err
	}
	for name, trace := range bootstrap.Initial.Settings {
		if fresh.Settings[name].EffectiveValue != trace.EffectiveValue {
			return fmt.Errorf("%w: %s changed after confirmation", domain.ErrPlanStale, name)
		}
	}
	if err := bootstrap.checkSelectionSource(); err != nil {
		return err
	}
	if bootstrap.Ready != nil {
		runtime := bootstrap.Ready.Platform.(Platform)
		owned, err := runtime.CheckStage(ctx, ports.ReconcileStageProject)
		if err != nil {
			return fmt.Errorf("%w: inspect native project authority: %v", domain.ErrPlanStale, err)
		}
		if !owned {
			return fmt.Errorf("%w: native project authority changed", domain.ErrPlanStale)
		}
		owned, err = runtime.CheckStage(ctx, ports.ReconcileStageInstance)
		if err != nil {
			return fmt.Errorf("%w: inspect native instance prerequisites: %v", domain.ErrPlanStale, err)
		}
		if !owned {
			return fmt.Errorf("%w: native instance prerequisites changed", domain.ErrPlanStale)
		}
		ready, state, err := runtime.ProfileProvisionReady(ctx, bootstrap.profile)
		if err != nil {
			return fmt.Errorf("%w: inspect native provision prerequisites: %v", domain.ErrPlanStale, err)
		}
		if !ready || appoperation.StateDigest(state) != bootstrap.nativeBinding {
			return fmt.Errorf("%w: native provision prerequisites changed", domain.ErrPlanStale)
		}
	}
	if bootstrap.SelectionPath != "" {
		current, err := settings.ReadTarget(bootstrap.SelectionPath)
		if err != nil {
			return err
		}
		if !settings.SameSnapshot(bootstrap.Selection, current) {
			return fmt.Errorf("%w: profile configuration changed after confirmation", domain.ErrPlanStale)
		}
	}
	if bootstrap.Endpoint != nil {
		reserved, err := service.ResourceReservedPorts(fresh, bootstrap.Definition)
		if err != nil {
			return err
		}
		if !slices.Equal(reserved, bootstrap.Request.ReservedPorts) {
			return fmt.Errorf("%w: configured owner ports changed after confirmation", domain.ErrPlanStale)
		}
		current, err := bootstrap.previewEndpoint(ctx)
		if err != nil {
			return err
		}
		if current != *bootstrap.Endpoint {
			return fmt.Errorf("%w: endpoint selection changed after confirmation", domain.ErrPlanStale)
		}
	}
	if bootstrap.Init != nil {
		if err := bootstrap.Init.CheckIntegrationBaseline(service); err != nil {
			return err
		}
		if err := bootstrap.Init.IntegrationSelection.Check(ctx, service, bootstrap.Init); err != nil {
			return err
		}
		if !service.Supplied && bootstrap.Init.Mode == Reconcile {
			if err := bootstrap.Init.RefreshOrphanIngress(ctx, service); err != nil {
				return err
			}
		}
		before := bootstrap.Init.Consequences()
		if err := bootstrap.Init.RefreshAssessment(ctx, service); err != nil {
			return err
		}
		for _, consequence := range bootstrap.Init.Consequences() {
			if !slices.Contains(before, consequence) && !bootstrap.Init.HooksOnly() {
				return fmt.Errorf("%w: initialization consequences changed after confirmation", domain.ErrPlanStale)
			}
		}
	}
	return nil
}

func (bootstrap *Bootstrap) Apply(ctx context.Context, service *Service) error {
	if bootstrap == nil {
		return nil
	}
	if err := bootstrap.Refresh(ctx, service); err != nil {
		return err
	}
	if bootstrap.Init != nil {
		if err := bootstrap.Init.AuthorizeRoot(ctx, service, service.Diagnostics, bootstrap.command); err != nil {
			return err
		}
	}
	writeSelection := func() error {
		if bootstrap.SelectionPath == "" || bootstrap.initWritesSelection() {
			// Full init publishes both requested selections in one protected write.
			return nil
		}
		content, err := bootstrap.Loaded.Catalog.EditPersistentAssignmentsContent(bootstrap.SelectionPath, bootstrap.Selection.Content, bootstrap.SelectionEdit.Assignments)
		if err != nil {
			return err
		}
		if err := config.WritePersistentFileIfUnchanged(bootstrap.Loaded.Context.Paths.ConfigHome,
			bootstrap.SelectionPath, bootstrap.Selection, content); err != nil {
			return err
		}
		if bootstrap.Init != nil {
			return bootstrap.Init.IntegrationBaseline.acceptPublishedSource(bootstrap.SelectionPath, content)
		}
		return nil
	}
	if bootstrap.Endpoint != nil {
		bounded, cancel := context.WithTimeout(ctx, resources.PrepareTimeout)
		err := bootstrap.Manager.CommitWith(bounded, bootstrap.Request, *bootstrap.Endpoint, writeSelection)
		cancel()
		if err != nil {
			return err
		}
	} else if err := writeSelection(); err != nil {
		return err
	}
	if bootstrap.Init != nil {
		bootstrap.Init.PrintPlan(service.Output)
		if err := bootstrap.Init.Run(ctx, service, service.Output); err != nil {
			return err
		}
	}
	return nil
}

// initWritesSelection reports that init publishes the profile edit with its own, in one file.
func (bootstrap *Bootstrap) initWritesSelection() bool {
	return bootstrap.Init != nil && bootstrap.Init.IntegrationSelection != nil && bootstrap.Init.IntegrationSelection.write != nil &&
		bootstrap.Init.IntegrationSelection.write.Path == bootstrap.SelectionPath
}

func (bootstrap *Bootstrap) checkSelectionSource() error {
	if bootstrap.SelectionPath == "" {
		return nil
	}
	return config.CheckLocalSettingsWritable(bootstrap.Loaded.Context.Paths.ConfigHome)
}

// AcceptBootstrap accepts only the exact settings writes already approved and published by init.
func (service *Service) AcceptBootstrap(plan *profiles.ProvisionEndpoint, bootstrap *Bootstrap) error {
	if plan == nil {
		return nil
	}
	expected := plan.Before.Content
	var err error
	if bootstrap.SelectionPath == plan.Path {
		expected, err = service.Catalog.EditPersistentAssignmentsContent(plan.Path, expected, bootstrap.SelectionEdit.Assignments)
		if err != nil {
			return err
		}
	}
	if bootstrap.Init != nil && bootstrap.Init.IntegrationSelection != nil && bootstrap.Init.IntegrationSelection.write != nil {
		expected = bootstrap.Init.IntegrationSelection.write.Content
	}
	current, err := config.ReadOptionalFileSnapshot(plan.Initial.Context.Paths.ConfigHome, plan.Path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current.Content, expected) {
		return domain.ErrPlanStale
	}
	fresh, err := config.Load(config.LoadOptions{RepositoryRoot: service.RepositoryRoot, OperatorHome: plan.Initial.Context.Paths.OperatorHome, YardName: plan.Initial.Context.YardName, Environment: service.BaseEnvironment})
	if err != nil {
		return err
	}
	for name, trace := range plan.Initial.Settings {
		want := trace.EffectiveValue
		if bootstrap.SelectionPath != "" && config.IsProfileSelectionSetting(name) {
			// The effective set is the approved result of the edit.
			if fresh.Environment[config.ProfileListSetting] != bootstrap.Loaded.Environment[config.ProfileListSetting] {
				return domain.ErrPlanStale
			}
			continue
		}
		if bootstrap.Init != nil && bootstrap.Init.IntegrationSelection != nil && (name == "CODING_TOOL_INTEGRATIONS" || name == "AGENTS") {
			continue
		}
		if fresh.Settings[name].EffectiveValue != want {
			return domain.ErrPlanStale
		}
	}
	plan.Initial, plan.Before, plan.Content = fresh, current, current.Content
	for _, name := range slices.Sorted(maps.Keys(plan.Values)) {
		value := plan.Values[name]
		plan.Content, err = service.Catalog.EditPersistentAssignmentContent(plan.Path, plan.Content, name, &value)
		if err != nil {
			return err
		}
	}
	return nil
}

func (bootstrap *Bootstrap) RootSteps(ctx context.Context, service *Service) []RootStep {
	if bootstrap == nil || bootstrap.Init == nil {
		return nil
	}
	steps := bootstrap.Init.RootSteps(ctx, service)
	for index := range steps {
		steps[index].ID = "bootstrap." + steps[index].ID
	}
	return steps
}
