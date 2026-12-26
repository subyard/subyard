package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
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
type profileBootstrap struct {
	profile       string
	command       string
	loaded        config.Loaded
	initial       config.Loaded
	definition    resource.Definition
	init          *initExecution
	ready         *initExecution
	nativeBinding string
	selectionPath string
	selection     config.PersistentFileSnapshot
	selectionEdit config.ProfileEdit
	endpoint      *resourceendpoint.Plan
	request       resourceendpoint.Request
	manager       resourceendpoint.Manager
}

func (cli *CLI) hostToolPath() string {
	return firstNonempty(cli.env["PATH"], os.Getenv("PATH"))
}

func (cli *CLI) missingJQBeforeInit(yard string) error {
	return reconcileruntime.MissingJQBeforeInit(cli.hostToolPath(), yard)
}

func (cli *CLI) prepareResourceBootstrap(ctx context.Context, loaded config.Loaded, definition resource.Definition, arguments []string) (*profileBootstrap, error) {
	if !definition.Bootstrap || len(arguments) == 0 || arguments[0] != definition.BringUp {
		return nil, nil
	}
	if err := cli.missingJQBeforeInit(loaded.Context.YardName); err != nil {
		return nil, err
	}
	bootstrap, err := cli.prepareProfileBootstrap(ctx, loaded, definition.Profile, definition.Command, &definition, config.ScopeYard)
	if err != nil {
		return nil, err
	}
	if bootstrap.init != nil {
		bootstrap.init.resourceCommand = definition.Command
		bootstrap.init.resourceArguments = slices.Clone(arguments)
		if runtime, ok := bootstrap.init.platform.(reconcileruntime.Runtime); ok {
			runtime.ResourceCommand = definition.Command
			runtime.ResourceArguments = slices.Clone(arguments)
			bootstrap.init.platform = runtime
		}
	}
	return bootstrap, nil
}

// boundBootstrap is a bootstrap with the call state it runs with.
type boundBootstrap struct {
	*profileBootstrap
	cli *CLI
}

// bindBootstrap returns nil without a bootstrap.
func (cli *CLI) bindBootstrap(bootstrap *profileBootstrap) resources.Bootstrap {
	if bootstrap == nil {
		return nil
	}
	return boundBootstrap{bootstrap, cli}
}

func (bound boundBootstrap) Augment(assessment domain.ActionAssessment) domain.ActionAssessment {
	return bound.augment(assessment)
}
func (bound boundBootstrap) Steps() []domain.OperationStep     { return bound.operationSteps() }
func (bound boundBootstrap) StateBinding() string              { return bound.stateBinding() }
func (bound boundBootstrap) Refresh(ctx context.Context) error { return bound.refresh(ctx, bound.cli) }
func (bound boundBootstrap) Apply(ctx context.Context) error   { return bound.apply(ctx, bound.cli) }

// Shared activation path for explicit provision and resource bring-up. A new
// profile is recorded in the local settings of scope.
func (cli *CLI) prepareProfileBootstrap(ctx context.Context, loaded config.Loaded, profile, command string, resourceDefinition *resource.Definition, scope config.SettingScope) (*profileBootstrap, error) {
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
	bootstrap := &profileBootstrap{loaded: loaded, initial: loaded, definition: definition, profile: profile, command: command}
	bootstrap.loaded.Environment = maps.Clone(loaded.Environment)
	edit, err := bootstrap.loaded.PlanProfileEdit(scope, false, profile, true)
	if err != nil {
		return nil, err
	}
	if len(edit.Assignments) != 0 {
		bootstrap.selectionEdit, bootstrap.loaded = edit, edit.Loaded
		path, err := configScalarAuthoringPath(loaded, scope)
		if err != nil {
			return nil, err
		}
		bootstrap.selectionPath = path
		bootstrap.selection, err = settings.ReadTarget(path)
		if err != nil {
			return nil, err
		}
	}
	if !slices.Contains(strings.Fields(bootstrap.loaded.Environment["ENVIRONMENT_PROFILES"]), profile) {
		return nil, errors.New("profile is disabled by the yard's capability constraints")
	}
	if err := bootstrap.checkSelectionSource(); err != nil {
		return nil, err
	}
	if definition.Endpoint != nil {
		host, port := config.ResourceEndpointOverrides(loaded, definition)
		bootstrap.request = resourceendpoint.Request{
			Directory: filepath.Join(loaded.Context.Paths.DataHome, "resource-endpoints"),
			Yard:      loaded.Context.YardName, YardID: yards.LocalID(loaded.Context), Resource: definition.Profile + "." + definition.Name,
			Host: host, Port: port, PreferredPort: definition.Endpoint.PreferredPort,
		}
		reserved, err := cli.resourceReservedPorts(loaded, definition)
		if err != nil {
			return nil, err
		}
		bootstrap.request.ReservedPorts = reserved
		bootstrap.manager = cli.native().HostProcesses().Endpoints(cli.baseEnv["PATH"])
		endpoint, err := bootstrap.previewEndpoint(ctx)
		if err != nil && !(definition.Endpoint.Optional && errors.Is(err, resourceendpoint.ErrNoProvider)) {
			return nil, err
		}
		if err == nil {
			bootstrap.endpoint = &endpoint
			bootstrap.loaded.Environment[definition.Proxy.AdvertiseHostSetting] = endpoint.Host
			bootstrap.loaded.Environment[definition.Proxy.HostPortSetting] = strconv.Itoa(endpoint.Port)
		}
	}
	if resourceDefinition == nil && bootstrap.selectionPath == "" {
		platform := cli.options.InitPlatform
		if platform == nil {
			powerYards, err := cli.powerYardContexts(bootstrap.loaded)
			if err != nil {
				return nil, err
			}
			platform = cli.initPlatform(bootstrap.loaded, powerYards)
		}
		if runtime, ok := platform.(reconcileruntime.Runtime); ok {
			ready, state, err := runtime.ProfileProvisionReady(ctx, profile)
			if err != nil {
				return nil, err
			}
			if ready {
				execution := &initExecution{loaded: bootstrap.loaded, mode: initReconcile, platform: runtime}
				execution.hostID, execution.hostIDPending, err = configsync.ResolveHostID(loaded.Context.Paths.ConfigHome, loaded.Environment)
				if err != nil {
					return nil, err
				}
				if err := cli.prepareYardAdoption(ctx, execution, initArguments{mode: initReconcile}, false); err != nil {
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
					bootstrap.ready = execution
					bootstrap.nativeBinding = appoperation.StateDigest(state)
					return bootstrap, nil
				}
			}
		}
	}
	execution, err := cli.prepareInitExecution(ctx, bootstrap.loaded, nil, nil)
	if err != nil {
		return nil, err
	}
	if resourceDefinition == nil {
		execution.provisionProfile = profile
		if runtime, ok := execution.platform.(reconcileruntime.Runtime); ok {
			runtime.ProvisionProfile = profile
			execution.platform = runtime
		}
	}
	if bootstrap.selectionPath != "" && execution.integrationSelection != nil {
		write := execution.integrationSelection.write
		if write == nil {
			return nil, fmt.Errorf("profile bootstrap requires a prepared integration settings write")
		}
		if write.Path == bootstrap.selectionPath {
			write.Content, err = bootstrap.loaded.Catalog.EditPersistentAssignmentsContent(write.Path, write.Content, bootstrap.selectionEdit.Assignments)
			if err != nil {
				return nil, err
			}
		}
	}
	// An already initialized yard does not need the unconditional init hook retry:
	// the resource performs its own project reconciliation during bring-up.
	if execution.needsResourceInit() {
		bootstrap.init = execution
	}
	return bootstrap, nil
}

func (execution *initExecution) needsResourceInit() bool {
	return !execution.hooksOnly() || execution.hookPlan.HasMetadataRepair()
}

// Reserve configured owner ports even when another yard is stopped and its
// service has never acquired an endpoint record. Remote yards belong to a
// different owner and cannot consume ports here.
func (cli *CLI) resourceReservedPorts(current config.Loaded, definition resource.Definition) ([]int, error) {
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
	for _, item := range cli.resources.Definitions() {
		if item.Proxy != nil && !slices.Contains(settings, item.Proxy.HostPortSetting) {
			settings = append(settings, item.Proxy.HostPortSetting)
		}
	}
	ports := []int{}
	for _, name := range names {
		loaded := current
		if name != current.Context.YardName {
			environment := maps.Clone(cli.baseEnv)
			// Command-scoped ports select this invocation's yard, not its peers.
			for _, setting := range settings {
				delete(environment, setting)
			}
			environment["SUBYARD_CONFIG_HOME"] = current.Context.Paths.ConfigHome
			environment["SUBYARD_HOME"] = current.Context.Paths.DataHome
			loaded, err = config.Load(config.LoadOptions{Catalog: &cli.catalog, RepositoryRoot: cli.options.RepositoryRoot,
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

func (bootstrap *profileBootstrap) previewEndpoint(ctx context.Context) (resourceendpoint.Plan, error) {
	bounded, cancel := context.WithTimeout(ctx, resources.PrepareTimeout)
	defer cancel()
	return bootstrap.manager.Preview(bounded, bootstrap.request)
}

func (bootstrap *profileBootstrap) augment(assessment domain.ActionAssessment) domain.ActionAssessment {
	if bootstrap == nil {
		return assessment
	}
	consequences := []string{}
	if bootstrap.selectionPath != "" {
		consequences = append(consequences, "enable profile "+bootstrap.profile+" for yard "+bootstrap.loaded.Context.YardName+" while preserving existing profiles; "+bootstrap.selectionEdit.Describe())
	}
	if bootstrap.endpoint != nil && (bootstrap.endpoint.HostSource != "saved" || bootstrap.endpoint.PortSource != "saved") {
		// Explicit overrides can already be recorded; an idempotent commit does not
		// change the route or existing client grants.
		host, port, exists, err := resourceendpoint.ReadSaved(bootstrap.request.Directory, bootstrap.request.Yard, func() (string, error) { return bootstrap.request.YardID, nil }, bootstrap.request.Resource)
		if err != nil || !exists || host != bootstrap.endpoint.Host || port != bootstrap.endpoint.Port {
			consequences = append(consequences, fmt.Sprintf("reserve owner endpoint %s:%d for this yard", bootstrap.endpoint.Host, bootstrap.endpoint.Port))
		}
	}
	if bootstrap.init != nil {
		consequences = append(consequences, bootstrap.init.consequences()...)
	}
	if len(consequences) != 0 {
		assessment.Changed = true
		assessment.Consequences = append(consequences, assessment.Consequences...)
	}
	return assessment
}

func (bootstrap *profileBootstrap) refresh(ctx context.Context, cli *CLI) error {
	if bootstrap == nil {
		return nil
	}
	fresh, err := config.Load(config.LoadOptions{
		Catalog: &cli.catalog, RepositoryRoot: cli.options.RepositoryRoot,
		OperatorHome: bootstrap.initial.Environment["SUBYARD_OPERATOR_HOME"],
		YardName:     bootstrap.initial.Context.YardName,
		Environment:  cli.baseEnv,
	})
	if err != nil {
		return err
	}
	for name, trace := range bootstrap.initial.Settings {
		if fresh.Settings[name].EffectiveValue != trace.EffectiveValue {
			return fmt.Errorf("%w: %s changed after confirmation", domain.ErrPlanStale, name)
		}
	}
	if err := bootstrap.checkSelectionSource(); err != nil {
		return err
	}
	if bootstrap.ready != nil {
		runtime := bootstrap.ready.platform.(reconcileruntime.Runtime)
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
	if bootstrap.selectionPath != "" {
		current, err := settings.ReadTarget(bootstrap.selectionPath)
		if err != nil {
			return err
		}
		if !sameConfigAuthoringSnapshot(bootstrap.selection, current) {
			return fmt.Errorf("%w: profile configuration changed after confirmation", domain.ErrPlanStale)
		}
	}
	if bootstrap.endpoint != nil {
		reserved, err := cli.resourceReservedPorts(fresh, bootstrap.definition)
		if err != nil {
			return err
		}
		if !slices.Equal(reserved, bootstrap.request.ReservedPorts) {
			return fmt.Errorf("%w: configured owner ports changed after confirmation", domain.ErrPlanStale)
		}
		current, err := bootstrap.previewEndpoint(ctx)
		if err != nil {
			return err
		}
		if current != *bootstrap.endpoint {
			return fmt.Errorf("%w: endpoint selection changed after confirmation", domain.ErrPlanStale)
		}
	}
	if bootstrap.init != nil {
		if err := bootstrap.init.checkIntegrationBaseline(cli); err != nil {
			return err
		}
		if err := bootstrap.init.integrationSelection.check(ctx, cli, bootstrap.init); err != nil {
			return err
		}
		if cli.options.InitPlatform == nil && bootstrap.init.mode == initReconcile {
			if err := bootstrap.init.refreshOrphanIngress(ctx, cli); err != nil {
				return err
			}
		}
		before := bootstrap.init.consequences()
		if err := bootstrap.init.refreshAssessment(ctx, cli); err != nil {
			return err
		}
		for _, consequence := range bootstrap.init.consequences() {
			if !slices.Contains(before, consequence) && !bootstrap.init.hooksOnly() {
				return fmt.Errorf("%w: initialization consequences changed after confirmation", domain.ErrPlanStale)
			}
		}
	}
	return nil
}

func (bootstrap *profileBootstrap) apply(ctx context.Context, cli *CLI) error {
	if bootstrap == nil {
		return nil
	}
	if err := bootstrap.refresh(ctx, cli); err != nil {
		return err
	}
	if bootstrap.init != nil {
		if err := bootstrap.init.authorizeRoot(ctx, cli, cli.options.Stderr, bootstrap.command); err != nil {
			return err
		}
	}
	writeSelection := func() error {
		if bootstrap.selectionPath == "" || bootstrap.initWritesSelection() {
			// Full init publishes both requested selections in one protected write.
			return nil
		}
		content, err := bootstrap.loaded.Catalog.EditPersistentAssignmentsContent(bootstrap.selectionPath, bootstrap.selection.Content, bootstrap.selectionEdit.Assignments)
		if err != nil {
			return err
		}
		if err := config.WritePersistentFileIfUnchanged(bootstrap.loaded.Context.Paths.ConfigHome,
			bootstrap.selectionPath, bootstrap.selection, content); err != nil {
			return err
		}
		if bootstrap.init != nil {
			return bootstrap.init.integrationBaseline.acceptPublishedSource(bootstrap.selectionPath, content)
		}
		return nil
	}
	if bootstrap.endpoint != nil {
		bounded, cancel := context.WithTimeout(ctx, resources.PrepareTimeout)
		err := bootstrap.manager.CommitWith(bounded, bootstrap.request, *bootstrap.endpoint, writeSelection)
		cancel()
		if err != nil {
			return err
		}
	} else if err := writeSelection(); err != nil {
		return err
	}
	if bootstrap.init != nil {
		cli.printInitPlan(bootstrap.init)
		if err := bootstrap.init.run(ctx, cli, cli.options.Stdout); err != nil {
			return err
		}
	}
	return nil
}

// initWritesSelection reports that init publishes the profile edit with its own, in one file.
func (bootstrap *profileBootstrap) initWritesSelection() bool {
	return bootstrap.init != nil && bootstrap.init.integrationSelection != nil && bootstrap.init.integrationSelection.write != nil &&
		bootstrap.init.integrationSelection.write.Path == bootstrap.selectionPath
}

func (bootstrap *profileBootstrap) checkSelectionSource() error {
	if bootstrap.selectionPath == "" {
		return nil
	}
	return config.CheckLocalSettingsWritable(bootstrap.loaded.Context.Paths.ConfigHome)
}

// acceptProfileBootstrap accepts only the exact settings writes already approved and published by init.
func (cli *CLI) acceptProfileBootstrap(plan *profiles.ProvisionEndpoint, bootstrap *profileBootstrap) error {
	if plan == nil {
		return nil
	}
	expected := plan.Before.Content
	var err error
	if bootstrap.selectionPath == plan.Path {
		expected, err = cli.catalog.EditPersistentAssignmentsContent(plan.Path, expected, bootstrap.selectionEdit.Assignments)
		if err != nil {
			return err
		}
	}
	if bootstrap.init != nil && bootstrap.init.integrationSelection != nil && bootstrap.init.integrationSelection.write != nil {
		expected = bootstrap.init.integrationSelection.write.Content
	}
	current, err := config.ReadOptionalFileSnapshot(plan.Initial.Context.Paths.ConfigHome, plan.Path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current.Content, expected) {
		return domain.ErrPlanStale
	}
	fresh, err := config.Load(config.LoadOptions{RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: plan.Initial.Context.Paths.OperatorHome, YardName: plan.Initial.Context.YardName, Environment: cli.baseEnv})
	if err != nil {
		return err
	}
	for name, trace := range plan.Initial.Settings {
		want := trace.EffectiveValue
		if bootstrap.selectionPath != "" && config.IsProfileSelectionSetting(name) {
			// The effective set is the approved result of the edit.
			if fresh.Environment[config.ProfileListSetting] != bootstrap.loaded.Environment[config.ProfileListSetting] {
				return domain.ErrPlanStale
			}
			continue
		}
		if bootstrap.init != nil && bootstrap.init.integrationSelection != nil && (name == "CODING_TOOL_INTEGRATIONS" || name == "AGENTS") {
			continue
		}
		if fresh.Settings[name].EffectiveValue != want {
			return domain.ErrPlanStale
		}
	}
	plan.Initial, plan.Before, plan.Content = fresh, current, current.Content
	for _, name := range slices.Sorted(maps.Keys(plan.Values)) {
		value := plan.Values[name]
		plan.Content, err = cli.catalog.EditPersistentAssignmentContent(plan.Path, plan.Content, name, &value)
		if err != nil {
			return err
		}
	}
	return nil
}
