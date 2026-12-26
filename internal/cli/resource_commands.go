package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// resourceService runs the resources of this invocation with its current call
// state: its streams, session and Incus connection.
func (cli *CLI) resourceService() *resources.Service {
	incus, _ := cli.statusPorts()
	service := &resources.Service{Catalog: cli.catalog, RepositoryRoot: cli.options.RepositoryRoot, BaseEnvironment: cli.baseEnv,
		Registry: cli.resources, Actions: cli.coreActions, Incus: incus, Processes: cli.native().HostProcesses(),
		WorkingDirectory: cli.options.WorkingDir, Stdin: cli.options.Stdin, Stdout: cli.options.Stdout, Stderr: cli.options.Stderr,
		CommandContext: structuredCommandContext,
		HandlerContext: func(command string) map[string]string { return cli.handlerEnvironment(command, "") },
		YardContexts:   cli.powerYardContexts,
		OwnerBarrier:   cli.resourceOwnerBarrier,
		Hold:           lockIntegrationYard, InstalledAccount: cli.withInstalledAccount,
		AuthorizeIngress: func(ctx context.Context, definition resource.Definition, ingress *resources.Ingress) error {
			return cli.authorizeRootSteps(ctx, cli.options.Stderr, definition.Command, cli.ingressRootSteps(ingress))
		}}
	service.Network = func(yards []domain.Context) *yardnetwork.Service {
		network := cli.networkService(yards)
		if network != nil && cli.options.NetworkPolicy == nil {
			network.ClearStaleUDP = service.Processes.ClearStaleUDP
		}
		return network
	}
	return service
}

// resourceSession is resourceService for a session with a controller: it serves
// the wire verb, or reaches the session through transport. Such a session
// outlives a bounded handler and never receives the installation barrier.
func (cli *CLI) resourceSession(wire, transport string) *resources.Service {
	service := cli.resourceService()
	service.Wire, service.SessionTransport = wire, transport
	service.OwnerBarrier = func(context.Context, config.Loaded) (*os.File, func(), error) { return nil, func() {}, nil }
	return service
}

func (cli *CLI) runResourceCommand(
	ctx context.Context,
	loaded config.Loaded,
	definition resource.Definition,
	arguments []string,
	globalAssumeYes bool,
) int {
	if len(arguments) == 2 && arguments[0] == "--session-wire" &&
		loaded.Context.AccessKind == domain.AccessLocal && slices.Contains(definition.ControllerSessions, arguments[1]) {
		operation := &resources.Operation{Action: resources.Action{Loaded: loaded, Definition: definition, Effect: domain.ActionSession},
			Service: func() *resources.Service { return cli.resourceSession(arguments[1], "") }, Arguments: arguments}
		_, _, err := operation.Run(ctx, domain.AdapterRequest{Adapter: "resource", OperationID: cli.ensureOperationID(), Arguments: arguments[1:]}, nil)
		if err != nil {
			var sessionExit *resources.SessionExit
			if errors.As(err, &sessionExit) {
				return sessionExit.Code
			}
			cli.errorf("%s: session transport: %v", definition.Command, err)
			return 1
		}
		return 0
	}
	service := cli.resourceService
	invocation, err := grammar.ParseResource(arguments)
	if err != nil {
		cli.errorf("%s: %v", definition.Command, err)
		return 2
	}
	if invocation.Help {
		return cli.runResourceHelp(ctx, loaded, definition)
	}
	if !slices.Contains(definition.Verbs, invocation.Verb) {
		cli.errorf("%s: %v", definition.Command, fmt.Errorf(
			"%w: resource %q does not declare verb %q",
			resource.ErrResourceActionUnknown, definition.Command, invocation.Verb,
		))
		return 2
	}
	if loaded.Context.AccessKind == domain.AccessRemote && definition.RemotePolicy(invocation.Verb) == domain.RemoteOnController {
		remote := []string{"yard"}
		if loaded.Context.OwnerYardName != "" {
			remote = append(remote, "-Y", loaded.Context.OwnerYardName)
		}
		remote = append(remote, definition.Command, "--session-wire", invocation.Verb)
		for index := range remote {
			remote[index] = shellquote.Word(remote[index])
		}
		ssh, err := cli.sshArguments(ctx, loaded.Context.OwnerEndpoint, []string{"-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", "-o", "ForwardAgent=no", "-o", "ForwardX11=no", "-o", "ClearAllForwardings=yes", loaded.Context.OwnerEndpoint, "--", "bash", "-lc", shellquote.Word(strings.Join(remote, " "))})
		if err != nil {
			cli.errorf("SSH trust: %v", err)
			return 1
		}
		encoded, err := json.Marshal(append([]string{"ssh"}, ssh...))
		if err != nil {
			cli.errorf("session transport: %v", err)
			return 1
		}
		service = func() *resources.Service { return cli.resourceSession("", string(encoded)) }
	}
	baseline := loaded
	bootstrap, err := cli.setup().PrepareResourceBootstrap(ctx, loaded, definition, invocation.Arguments)
	if err != nil {
		cli.errorf("%s: prepare bootstrap: %v", definition.Command, err)
		return 1
	}
	if bootstrap != nil {
		loaded = bootstrap.Loaded
	}
	if definition.Endpoint != nil && invocation.Verb == "status" {
		cli.printResourceEndpoint(loaded, definition)
	}

	loaded = service().ShutdownContext(ctx, loaded, definition, invocation.Verb)
	output, err := service().Prepare(ctx, loaded, definition, invocation.Arguments)
	if err != nil {
		cli.errorf("%s: %v", definition.Command, err)
		if errors.Is(err, resource.ErrResourceUsageInvalid) {
			return 2
		}
		return 1
	}
	native, err := cli.resources.PrepareResult(
		cli.coreActions, definition.Command, invocation.Verb, output,
	)
	if err != nil {
		cli.errorf("%s: %v", definition.Command, err)
		return 1
	}
	exact := native.Schema == resource.PrepareAssessmentSchemaV2 && cli.resourceExactInvocation(definition, arguments)
	if !exact && resources.OwnsIngress(definition, invocation.Verb) {
		// Public ingress and desired startup change only inside a prepared
		// operation, which takes the owner barrier before the yard lock.
		if native.Schema != resource.PrepareAssessmentSchemaV2 {
			cli.errorf("%s: %v: public ingress %s requires a prepared %s plan; handler returned %s",
				definition.Command, resource.ErrResourcePlanInvalid, invocation.Verb, resource.PrepareAssessmentSchemaV2, native.Schema)
		} else {
			cli.errorf("%s: %v: public ingress %s must be an exact mutation without external-system impact; declared action %s is not",
				definition.Command, resource.ErrResourcePlanInvalid, invocation.Verb, native.Assessment.Action)
		}
		return 1
	}
	assessment := native.Assessment
	assessment = bootstrap.Augment(assessment)
	ingress, err := service().PrepareIngress(ctx, loaded, definition, invocation.Verb)
	if err != nil {
		cli.errorf("%s: prepare ingress: %v", definition.Command, err)
		return 1
	}
	intent, err := service().PrepareStartupIntent(ctx, loaded, definition, invocation.Verb)
	if err != nil {
		cli.errorf("%s: prepare startup intent: %v", definition.Command, err)
		return 1
	}
	assessment = intent.Augment(assessment)
	assessment = ingress.Augment(assessment)
	localAction, ok := resources.LocalAction(definition, assessment.Action)
	if !ok {
		cli.errorf("%s: %v", definition.Command, fmt.Errorf(
			"%w: prepared action %q does not belong to the selected resource",
			resource.ErrResourceActionUnknown, assessment.Action,
		))
		return 1
	}

	operation := &resources.Operation{
		Action:  resources.Action{Loaded: loaded, Definition: definition, Local: localAction, Effect: assessment.Effect},
		Service: service, Verb: invocation.Verb, Arguments: slices.Clone(invocation.Arguments),
		Bootstrap: cli.setup().BindBootstrap(bootstrap), Native: native, Ingress: ingress, Intent: intent,
	}
	if exact {
		prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: cli, Definition: resourceCommandDefinition(definition), Arguments: slices.Clone(arguments), Loaded: loaded}
		if err := prepared.attachResourceExecution(operation, bootstrap, baseline); err != nil {
			cli.errorf("%s: prepare exact resource: %v", definition.Command, err)
			return 1
		}
		defer prepared.Close()
		if err := prepared.preparePlan(ctx); err != nil {
			cli.errorf("%s: plan exact resource: %v", definition.Command, err)
			return 1
		}
		return cli.runPreparedCommand(ctx, prepared, globalAssumeYes || invocation.AssumeYes || cli.env["ASSUME_YES"] == "1")
	}

	// A yard that needs repair runs only a shutdown with a prepared plan, which
	// is rechecked after consent; this older path has no such plan.
	if cli.gateAdmitted.repair() {
		cli.errorf("%s: yard %s needs repair; its handler has no prepared shutdown plan; run yard -Y %s stop or teardown", definition.Command, loaded.Context.YardName, loaded.Context.YardName)
		return 1
	}
	operationID := cli.operationID()
	orchestrator := cli.operationOrchestrator(operationID, loaded, nil, nil)
	plan, err := orchestrator.PlanAction(
		ctx,
		loaded.Context,
		definition.Command,
		definition.RemotePolicy(invocation.Verb),
		assessment.Action,
		domain.ActionDelta{
			Changed: assessment.Changed, Consequences: slices.Clone(assessment.Consequences),
		},
		globalAssumeYes || invocation.AssumeYes || cli.env["ASSUME_YES"] == "1",
	)
	if errors.Is(err, application.ErrDeclined) {
		cli.errorf("%s: operation declined", definition.Command)
		return 1
	}
	if err != nil {
		cli.errorf("%s: %v", definition.Command, err)
		return 1
	}
	if !assessment.Changed &&
		(assessment.Effect == domain.ActionMutation || assessment.Effect == domain.ActionDestruction) {
		return 0
	}
	if assessment.Changed &&
		(assessment.Effect == domain.ActionMutation || assessment.Effect == domain.ActionDestruction) {
		changed, err := operation.Recheck(ctx, assessment)
		if err != nil {
			cli.errorf("%s: %v", definition.Command, err)
			return 1
		}
		if !changed {
			return 0
		}
	}
	orchestrator.Runner = operation
	_, diagnostics, err := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema:      1,
		OperationID: plan.OperationID,
		Adapter:     "resource",
		Action:      localAction,
		Arguments:   slices.Clone(invocation.Arguments[1:]),
	}, nil)
	writeAdapterDiagnostics(cli.options.Stderr, diagnostics)
	if err != nil {
		var sessionExit *resources.SessionExit
		if errors.As(err, &sessionExit) {
			return sessionExit.Code
		}
		cli.errorf("%s: apply: %v", definition.Command, err)
		return 1
	}
	return 0
}

func (cli *CLI) printResourceEndpoint(loaded config.Loaded, definition resource.Definition) {
	host := loaded.Environment[definition.Proxy.AdvertiseHostSetting]
	port := loaded.Environment[definition.Proxy.HostPortSetting]
	if !definition.EndpointAssigned(loaded.Environment) {
		if definition.Endpoint.Optional {
			fmt.Fprintf(cli.options.Stdout, "Endpoint: none (optional); %s %s selects one when the owner has Tailscale\n", definition.Command, definition.BringUp)
			return
		}
		fmt.Fprintf(cli.options.Stdout, "Endpoint: not allocated; %s up discovers the owner Tailscale address and selects a port starting at %d\n", definition.Command, definition.Endpoint.PreferredPort)
		return
	}
	hostOverride, portOverride := config.ResourceEndpointOverrides(loaded, definition)
	hostSource, portSource := "saved", "saved"
	if hostOverride != "" {
		hostSource = "override"
	}
	if portOverride != "" {
		portSource = "override"
	}
	fmt.Fprintf(cli.options.Stdout, "Endpoint: %s:%s (host: %s; port: %s)\n", host, port, hostSource, portSource)
}

func (cli *CLI) runResourceHelp(
	ctx context.Context,
	loaded config.Loaded,
	definition resource.Definition,
) int {
	if err := resource.CheckHandler(definition.HandlerPath()); err != nil {
		cli.errorf("%s: %v", definition.Command, err)
		return 2
	}
	if err := cli.resourceService().Help(ctx, loaded, definition); err != nil {
		var exit *resource.HandlerExit
		if errors.As(err, &exit) {
			return exit.Code
		}
		cli.errorf("%s: help: %v", definition.Command, err)
		return 1
	}
	return 0
}

// Bounded native handlers may invoke audited core readers while this CLI owns
// the installation barrier. Delegate only that admitted OFD, never a caller FD.
func (cli *CLI) resourceOwnerBarrier(ctx context.Context, loaded config.Loaded) (*os.File, func(), error) {
	if cli.ownerMutationLock == nil {
		return nil, func() {}, nil
	}
	admission, err := cli.originalOwnerWrite(loaded)
	if err != nil {
		return nil, nil, err
	}
	// As with an audit inside the admitted transaction, its own root publication
	// may have refined the original generation. The held inode and epoch remain
	// mandatory; no independent installation authority is acquired here.
	admission.generation = nil
	release, err := cli.acquireOwnerMutation(ctx, admission, false, true)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	owner, err := uninstall.BorrowOwnerLock(admission.home)
	if err != nil {
		return nil, nil, err
	}
	if owner == nil {
		return nil, nil, errors.New("resource owner barrier is no longer held")
	}
	return owner, func() { _ = owner.Close() }, nil
}
