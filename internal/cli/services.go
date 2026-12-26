package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

type serviceArguments struct{ action, id, owner, pool, yard, expectedOwner string }

func serviceOptions(arguments []string) (serviceArguments, []string, error) {
	var request serviceArguments
	var rest []string
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if slices.Contains([]string{"--owner", "--pool", "--yard", "--expect-owner"}, argument) {
			index++
			if index == len(arguments) {
				return request, nil, domain.UsageError{Cause: fmt.Errorf("%s requires a value", argument)}
			}
			value := arguments[index]
			if argument != "--owner" && argument != "--expect-owner" && !domain.SafeName(value) || (argument == "--owner" || argument == "--expect-owner") && !domain.SafeID(value) {
				return request, nil, domain.UsageError{Cause: fmt.Errorf("invalid %s selector", argument)}
			}
			var field *string
			switch argument {
			case "--owner":
				field = &request.owner
			case "--pool":
				field = &request.pool
			case "--yard":
				field = &request.yard
			case "--expect-owner":
				field = &request.expectedOwner
			}
			if *field != "" {
				return request, nil, domain.UsageError{Cause: fmt.Errorf("%s may be specified only once", argument)}
			}
			*field = value
			continue
		}
		rest = append(rest, argument)
	}
	return request, rest, nil
}

func parseServiceArguments(arguments []string) (serviceArguments, error) {
	request, rest, err := serviceOptions(arguments)
	if err != nil {
		return request, err
	}
	rest = slices.DeleteFunc(rest, func(value string) bool { return value == "--yes" || value == "-y" })
	if len(rest) != 2 || !slices.Contains([]string{"register", "install", "start", "stop", "update", "remove"}, rest[0]) || !domain.SafeName(rest[1]) {
		return request, domain.UsageError{Cause: errors.New("service requires register|install|start|stop|update|remove and a service ID")}
	}
	request.action, request.id = rest[0], rest[1]
	if request.action != "register" && request.action != "install" && request.yard != "" {
		return request, domain.UsageError{Cause: errors.New("--yard is supported only by service register or install")}
	}
	return request, nil
}

func (cli *CLI) servicePaths() (string, string, string, error) {
	operator := firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"])
	configHome, err := config.ResolveConfigHome(operator, cli.env)
	if err != nil {
		return "", "", "", err
	}
	dataHome := firstNonempty(cli.env["SUBYARD_HOME"], filepath.Join(operator, ".subyard"))
	if !filepath.IsAbs(dataHome) || filepath.Clean(dataHome) != dataHome {
		return "", "", "", errors.New("invalid owner data home")
	}
	owner, _, err := configsync.ResolveHostID(configHome, cli.baseEnv)
	return dataHome, configHome, owner, err
}

// Owner transport needs trusted installation paths, not a workspace's settings.
// Native operations must replace this locator with their resolved service yard.
func (cli *CLI) ownerServiceContext() (config.Loaded, error) {
	home, configHome, _, err := cli.servicePaths()
	if err != nil {
		return config.Loaded{}, err
	}
	return config.Loaded{Catalog: cli.catalog, Environment: maps.Clone(cli.baseEnv), Context: domain.Context{
		YardName: "default", AccessKind: domain.AccessLocal,
		Paths: domain.RuntimePaths{RepositoryRoot: cli.options.RepositoryRoot, ConfigDir: filepath.Join(cli.options.RepositoryRoot, "config"), OperatorHome: firstNonempty(cli.baseEnv["SUBYARD_OPERATOR_HOME"], cli.baseEnv["HOME"]), ConfigHome: configHome, DataHome: home},
	}}, nil
}

func (cli *CLI) declaredServiceCommand(definition command.Definition) bool {
	if definition.Family == command.FamilyService {
		return true
	}
	_, err := cli.serviceDefinition(definition.Name)
	return err == nil
}

func (cli *CLI) serviceDefinition(id string) (profile.Definition, error) {
	definitions, err := profile.Load(cli.options.RepositoryRoot)
	if err != nil {
		return profile.Definition{}, err
	}
	for _, definition := range definitions {
		if definition.InfrastructureService != nil && definition.InfrastructureService.ID == id {
			return definition, nil
		}
	}
	return profile.Definition{}, fmt.Errorf("infrastructure service %q is not declared by a shipped profile", id)
}

func (cli *CLI) serviceRuntimeRole(yard domain.Context, uuid string) (string, string, string, error) {
	definitions, err := profile.Load(cli.options.RepositoryRoot)
	if err != nil {
		return "", "", "", err
	}
	registry := ownerservice.Registry{Root: filepath.Join(yard.Paths.DataHome, "services")}
	for _, definition := range definitions {
		if definition.InfrastructureService == nil {
			continue
		}
		records, err := registry.List(definition.InfrastructureService.ID)
		if err != nil {
			return "", "", "", err
		}
		for _, record := range records {
			if record.Yard == yard.YardName && record.Project == yard.IncusProject && record.Instance == yard.YardInstanceName && record.UUID == uuid {
				return "infrastructure-service", record.Service, record.Pool, nil
			}
		}
	}
	return "", "", "", nil
}

// Yard teardown retires the same captured service metadata after native cleanup.
// This also covers ordinary teardown and prevents orphan routes during fixtures
// or when the operator deliberately removes the runtime through its yard name.
func (prepared *preparedCommand) bindServiceTeardown(ctx context.Context) error {
	cli := prepared.CLI
	definitions, err := profile.Load(cli.options.RepositoryRoot)
	if err != nil {
		return err
	}
	home, _, owner, err := cli.servicePaths()
	if err != nil {
		return err
	}
	registry := ownerservice.Registry{Root: filepath.Join(home, "services")}
	var selected []*profiles.ServiceSelection
	for _, definition := range definitions {
		if definition.InfrastructureService == nil {
			continue
		}
		records, err := registry.List(definition.InfrastructureService.ID)
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Owner == owner && record.Yard == prepared.Loaded.Context.YardName && record.Project == prepared.Loaded.Context.IncusProject && record.Instance == prepared.Loaded.Context.YardInstanceName {
				selection := &profiles.ServiceSelection{Definition: definition, Record: record, Registry: registry, Publication: filepath.Join(home, definition.InfrastructureService.RouteRoot, "services")}
				if err := cli.profileService().CheckServiceSelection(ctx, prepared.Loaded, selection); err != nil {
					gone, goneErr := cli.profileService().ServiceInstanceGone(ctx, prepared.Loaded, selection)
					if goneErr != nil {
						return goneErr
					}
					if !gone {
						return err
					}
					selection.Gone = true
				}
				selected = append(selected, selection)
			}
		}
	}
	if len(selected) == 0 {
		return nil
	}
	steps, execute, refresh := prepared.steps, prepared.execute, prepared.refresh
	guard := func(ctx context.Context) error {
		for _, selection := range selected {
			if selection.Gone {
				if err := cli.profileService().RequireServiceInstanceGone(ctx, prepared.Loaded, selection); err != nil {
					return err
				}
			} else if err := cli.profileService().CheckServiceSelection(ctx, prepared.Loaded, selection); err != nil {
				return err
			}
		}
		return nil
	}
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := guard(ctx); err != nil {
			return "", domain.ActionDelta{}, err
		}
		action, delta, err := refresh(ctx)
		// A teardown that already removed the instance still owes this removal.
		delta.Changed = delta.Changed || slices.ContainsFunc(selected, func(selection *profiles.ServiceSelection) bool { return selection.Gone })
		return action, delta, err
	}
	prepared.assess = prepared.refresh
	prepared.steps = func() []domain.OperationStep {
		result := steps()
		for index, selection := range selected {
			step := selection.OperationStep()
			step.ID = fmt.Sprintf("service-registration-%d", index)
			step.Decision = domain.StepApply
			step.Desired = "exact service registration and publication absent after native cleanup"
			result = append(result, step)
		}
		return result
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		if err := guard(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		result, err := execute(ctx, orchestrator, diagnostics)
		if err != nil || result.Status != "ok" {
			return result, err
		}
		for _, selection := range selected {
			if err := registry.Remove(selection.Record, selection.Publication); err != nil {
				return result, err
			}
		}
		return result, nil
	}
	for _, selection := range selected {
		err := prepared.bindServiceOperation(ctx, selection)
		if err != nil && !(selection.Gone && errors.Is(err, ports.ErrInstanceNotFound)) {
			return err
		}
	}
	return nil
}

func (cli *CLI) resolveServiceCommand(id string, arguments []string) (*profiles.ServiceSelection, error) {
	return cli.resolveServiceBinding(id, arguments, true)
}
func (cli *CLI) resolveServiceBinding(id string, arguments []string, requirePublication bool) (*profiles.ServiceSelection, error) {
	options, _, err := serviceOptions(arguments)
	if err != nil {
		return nil, err
	}
	definition, err := cli.serviceDefinition(id)
	if err != nil {
		return nil, err
	}
	home, _, owner, err := cli.servicePaths()
	if err != nil {
		return nil, err
	}
	if options.expectedOwner != "" && options.expectedOwner != owner {
		return nil, fmt.Errorf("%w: selected service owner changed", domain.ErrPlanStale)
	}
	registry := ownerservice.Registry{Root: filepath.Join(home, "services")}
	record, err := registry.Resolve(owner, id, options.pool)
	if err != nil {
		var failure *ownerservice.ResolutionError
		if errors.As(err, &failure) {
			return nil, err
		}
		return nil, &ownerservice.ResolutionError{Code: "service_unavailable", Owner: owner, Service: id, Pool: options.pool}
	}
	publication := filepath.Join(home, definition.InfrastructureService.RouteRoot, "services")
	if err := registry.Published(record, publication); requirePublication && err != nil {
		return nil, &ownerservice.ResolutionError{Code: "service_unavailable", Owner: owner, Service: id, Pool: record.Pool, Candidates: []ownerservice.Public{record.Public}}
	}
	return &profiles.ServiceSelection{Definition: definition, Record: record, Registry: registry, Publication: publication}, nil
}

// serviceTarget is what an owner service command addresses.
type serviceTarget struct {
	yard          string
	arguments     []string       // without --owner
	remote        *config.Loaded // the owner on another host, with its expected ID
	expectedOwner string
	selection     *profiles.ServiceSelection // the registered service
}

// Resolve the installation owner before inspecting any selected workspace.
func (cli *CLI) selectServiceInvocation(ctx context.Context, definition command.Definition, arguments []string) (serviceTarget, error) {
	options, native, err := serviceOptions(arguments)
	if err != nil {
		return serviceTarget{}, err
	}
	if definition.Family == command.FamilyService {
		if _, err := parseServiceArguments(arguments); err != nil {
			return serviceTarget{}, err
		}
	} else if definition.Family == command.FamilyTestVMs && !grammar.TestVMLogs(native) {
		if _, err := parseTestVMArguments(native); err != nil {
			return serviceTarget{}, domain.UsageError{Cause: err}
		}
	}
	home, _, owner, err := cli.servicePaths()
	if err != nil {
		return serviceTarget{}, err
	}
	forwarded := make([]string, 0, len(arguments))
	for index := 0; index < len(arguments); index++ {
		if arguments[index] == "--owner" {
			index++
			continue
		}
		forwarded = append(forwarded, arguments[index])
	}
	if options.owner != "" && options.owner != "local" && options.owner != owner {
		connections, err := (ownerinventory.Connections{Root: filepath.Join(home, "owner-inventory")}).List()
		if err != nil {
			return serviceTarget{}, err
		}
		for _, connection := range connections {
			if connection.HostID == options.owner {
				if _, err := connection.RequireTrust(); err != nil {
					return serviceTarget{}, err
				}
				base, err := cli.ownerServiceContext()
				if err != nil {
					return serviceTarget{}, err
				}
				base.Context.AccessKind = domain.AccessRemote
				base.Context.OwnerEndpoint = connection.Destination
				base.Context.OwnerYardName = "default"
				return serviceTarget{yard: "default", arguments: forwarded, remote: &base, expectedOwner: connection.HostID}, nil
			}
		}
		return serviceTarget{}, fmt.Errorf("service_owner_absent: owner=%s", options.owner)
	}
	if options.expectedOwner != "" && options.expectedOwner != owner {
		return serviceTarget{}, fmt.Errorf("%w: selected service owner changed", domain.ErrPlanStale)
	}
	if definition.Family == command.FamilyService {
		request, err := parseServiceArguments(forwarded)
		if err != nil {
			return serviceTarget{}, err
		}
		declared, err := cli.serviceDefinition(request.id)
		if err != nil {
			return serviceTarget{}, err
		}
		if request.action == "register" {
			if request.yard == "" {
				return serviceTarget{}, domain.UsageError{Cause: errors.New("service register requires --yard NAME")}
			}
			return serviceTarget{yard: request.yard, arguments: forwarded}, nil
		}
		if request.action == "install" {
			record, err := (ownerservice.Registry{Root: filepath.Join(home, "services")}).Resolve(owner, request.id, request.pool)
			if err == nil {
				if request.yard != "" && request.yard != record.Yard {
					return serviceTarget{}, domain.ErrPlanStale
				}
				return serviceTarget{yard: record.Yard, arguments: forwarded}, nil
			}
			var absent *ownerservice.ResolutionError
			if !errors.As(err, &absent) || absent.Code != "service_absent" {
				return serviceTarget{}, err
			}
			yard := request.yard
			if yard == "" {
				if request.pool != "" && request.pool != "default" {
					return serviceTarget{}, errors.New("installing a named pool requires --yard NAME")
				}
				yard = declared.InfrastructureService.DefaultYard
			}
			return serviceTarget{yard: yard, arguments: forwarded}, nil
		}
		selection, err := cli.resolveServiceBinding(request.id, forwarded, request.action != "remove")
		if err != nil {
			return serviceTarget{}, err
		}
		return serviceTarget{yard: selection.Record.Yard, arguments: forwarded, selection: selection}, nil
	}
	selection, err := cli.resolveServiceCommand(definition.Name, forwarded)
	if err != nil {
		return serviceTarget{}, err
	}
	return serviceTarget{yard: selection.Record.Yard, arguments: forwarded, selection: selection}, nil
}

// A prepared service operation may read its context several times. Previously
// adopted profile settings are resolved values, not new command overrides.
func (cli *CLI) serviceContextReader() *CLI {
	return cli.child(childServiceReader)
}

func (cli *CLI) loadServiceYard(yard string) (config.Loaded, error) {
	loaded, err := cli.serviceContextReader().loadContext(yard)
	if err == nil {
		cli.adoptContext(loaded)
	}
	return loaded, err
}

func (cli *CLI) loadServiceContext(yard string, arguments []string) (config.Loaded, *setup.Draft, error) {
	loaded, bootstrap, err := cli.serviceContextReader().resolveServiceContext(yard, arguments)
	if err == nil {
		cli.adoptContext(loaded)
	}
	return loaded, bootstrap, err
}

func (cli *CLI) resolveServiceContext(yard string, arguments []string) (config.Loaded, *setup.Draft, error) {
	request, err := parseServiceArguments(arguments)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	if request.action == "install" {
		definition, err := cli.serviceDefinition(request.id)
		if err != nil {
			return config.Loaded{}, nil, err
		}
		if existing, existingErr := cli.loadContext(yard); existingErr == nil {
			if !definition.InfrastructureService.Matches(existing.Environment) {
				return config.Loaded{}, nil, errors.New("existing runtime does not match the declared service")
			}
			return existing, nil, nil
		} else if !errors.Is(existingErr, config.ErrUnknownYard) {
			return config.Loaded{}, nil, existingErr
		}
		return cli.loadInitContext(yard, true, []string{"--profile", definition.Name})
	}
	loaded, err := cli.loadContext(yard)
	if request.action == "remove" && errors.Is(err, config.ErrUnknownYard) {
		definition, definitionErr := cli.serviceDefinition(request.id)
		if definitionErr != nil {
			return config.Loaded{}, nil, definitionErr
		}
		reset := cli.serviceContextReader()
		reset.allowResetYard = true
		loaded, _, err = reset.loadInitContext(yard, true, []string{"--profile", definition.Name})
	}
	return loaded, nil, err
}

func (cli *CLI) reportServiceError(jsonOutput bool, err error) int {
	var usage domain.UsageError
	if errors.As(err, &usage) {
		cli.errorf("%v", err)
		return 2
	}
	var failure *ownerservice.ResolutionError
	if jsonOutput && errors.As(err, &failure) {
		_ = json.NewEncoder(cli.options.Stdout).Encode(struct {
			Schema int    `json:"schema_version"`
			Status string `json:"status"`
			*ownerservice.ResolutionError
		}{1, "error", failure})
	} else {
		cli.errorf("%v", err)
	}
	return 1
}

func (prepared *preparedCommand) prepareServiceUnregister(selection *profiles.ServiceSelection) error {
	prepared.stepsComplete = true
	prepared.executeNoOp = true
	prepared.exactState = appoperation.StateDigest(selection.Record)
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return "service.unregister", domain.ActionDelta{Changed: true}, nil
	}
	prepared.steps = func() []domain.OperationStep {
		step := selection.OperationStep()
		step.Decision = domain.StepApply
		step.Desired = "registration and publication absent; the yard and its data unchanged"
		return []domain.OperationStep{step}
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		if err := prepared.CLI.profileService().UnregisterService(ctx, prepared.Loaded, selection); err != nil {
			return domain.AdapterResult{}, err
		}
		return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Status: "ok"}, nil
	}
	return nil
}

func (prepared *preparedCommand) prepareService(ctx context.Context, bootstrap *setup.Draft) error {
	cli := prepared.CLI
	request, err := parseServiceArguments(prepared.Arguments)
	if err != nil {
		return err
	}
	definition, err := cli.serviceDefinition(request.id)
	if err != nil {
		return err
	}
	home, _, owner, err := cli.servicePaths()
	if err != nil {
		return err
	}
	selected := profiles.ServiceSelection{Definition: definition, Registry: ownerservice.Registry{Root: filepath.Join(home, "services")},
		Publication: filepath.Join(home, definition.InfrastructureService.RouteRoot, "services")}
	var change *profiles.ServiceChange
	if request.action == "register" || request.action == "install" {
		change, err = cli.profileService().PrepareServiceRegistration(ctx, prepared.Loaded, selected, request.action, owner, request.pool)
	} else {
		selection, resolveErr := cli.resolveServiceBinding(request.id, prepared.Arguments, request.action != "remove")
		if resolveErr != nil {
			return resolveErr
		}
		prepared.Loaded, _, err = cli.loadServiceContext(selection.Record.Yard, prepared.Arguments)
		if err != nil {
			return err
		}
		change, err = cli.profileService().PrepareServiceCommand(ctx, prepared.Loaded, selection, request.action, owner, request.pool)
	}
	if err != nil {
		return err
	}
	selection := change.Selection
	if selection.Gone {
		return prepared.prepareServiceUnregister(selection)
	}
	if request.action == "register" {
		prepared.stepsComplete = true
		prepared.executeNoOp = true
		prepared.exactState = appoperation.StateDigest(selection.Record)
		prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
			return "service.register", domain.ActionDelta{Changed: true}, nil
		}
		prepared.steps = func() []domain.OperationStep { return []domain.OperationStep{change.OperationStep(true)} }
		prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
			if err := cli.profileService().RegisterService(ctx, prepared.Loaded, change); err != nil {
				return domain.AdapterResult{}, err
			}
			return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Status: "ok"}, nil
		}
		return nil
	}
	innerName := request.action
	if innerName == "install" || innerName == "update" {
		innerName = "init"
	}
	if innerName == "remove" {
		innerName = "teardown"
	}
	innerDefinition, ok := cli.manifest.Lookup(innerName)
	if !ok {
		return errors.New("service lifecycle command unavailable")
	}
	innerArguments := []string{}
	if request.action == "install" && bootstrap != nil {
		innerArguments = []string{"--profile", definition.Name}
	}
	if request.action == "remove" {
		innerArguments = []string{"--reset-config"}
	}
	child := &preparedCommand{CLI: cli, serviceChild: true, Definition: innerDefinition, Arguments: innerArguments, Loaded: prepared.Loaded, policy: commandPolicy(innerDefinition, prepared.Loaded.Context, innerArguments, nil), interactiveSetup: prepared.interactiveSetup}
	if err := coreBehavior(innerDefinition.Family).prepare(child, ctx, bootstrap); err != nil {
		return err
	}
	if child.assess == nil {
		child.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
			return "yard.start", domain.ActionDelta{Changed: true, Consequences: child.policy.Consequences}, nil
		}
	}
	prepared.Loaded = child.Loaded
	registrationPending := change.RegistrationPending()
	prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		action, delta, err := child.assess(ctx)
		prepared.initFacts = child.initFacts
		delta.Changed = delta.Changed || registrationPending
		return action, delta, err
	}
	if child.refresh != nil {
		prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
			child.Plan = prepared.Plan
			if request.action != "install" {
				if err := cli.profileService().CheckServiceSelection(ctx, prepared.Loaded, selection); err != nil {
					return "", domain.ActionDelta{}, err
				}
			}
			action, delta, err := child.refresh(ctx)
			delta.Changed = delta.Changed || registrationPending
			return action, delta, err
		}
	}
	prepared.initExecution = child.initExecution
	prepared.initFacts = child.initFacts
	prepared.stepsComplete = child.stepsComplete
	prepared.rootSteps = child.rootSteps
	prepared.executeNoOp = true
	prepared.exactState = change.StateBinding(child.exactState)
	prepared.closeResource = child.closeResource
	prepared.preview = child.preview
	prepared.steps = func() []domain.OperationStep {
		steps := []domain.OperationStep{change.OperationStep(registrationPending)}
		if child.steps != nil {
			steps = append(steps, child.steps()...)
		}
		return steps
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		if err := cli.profileService().BeginServiceChange(ctx, prepared.Loaded, change); err != nil {
			return domain.AdapterResult{}, err
		}
		child.Plan = prepared.Plan
		// Keep the exact confirmed plan's authorization and audit scope while
		// selecting the existing lifecycle's bounded physical adapter.
		orchestrator.Runner = cli.operationOrchestrator(prepared.Plan.OperationID, child.Loaded, nil, &innerDefinition).Runner
		result, err := child.execute(ctx, orchestrator, diagnostics)
		if err != nil || result.Status != "ok" {
			return result, err
		}
		loaded := prepared.Loaded
		if request.action == "install" {
			if loaded, err = cli.loadServiceYard(selection.Record.Yard); err != nil {
				return result, err
			}
		}
		return result, cli.profileService().FinishServiceChange(ctx, loaded, change)
	}
	if request.action == "stop" {
		return prepared.bindServiceOperation(ctx, selection)
	}
	return nil
}
