package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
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
		Wire: cli.resourceWire, SessionTransport: cli.resourceSessionTransport,
		CommandContext: structuredCommandContext,
		HandlerContext: func(command string) map[string]string { return cli.handlerEnvironment(command, "") },
		YardContexts:   cli.powerYardContexts,
		OwnerBarrier:   cli.resourceOwnerBarrier,
		Activate:       cli.activateStartupResource}
	service.Network = func(yards []domain.Context) *yardnetwork.Service {
		network := cli.networkService(yards)
		if network != nil && cli.options.NetworkPolicy == nil {
			network.ClearStaleUDP = service.Processes.ClearStaleUDP
		}
		return network
	}
	return service
}

// activateStartupResource runs an approved startup activation as a resource apply.
func (cli *CLI) activateStartupResource(ctx context.Context, activation resources.Activation, operationID string) (domain.AdapterResult, error) {
	arguments := []string{activation.Definition.BringUp}
	runner := &resourceApplyRunner{cli: cli, loaded: activation.Loaded, definition: activation.Definition,
		verb: activation.Definition.BringUp, localAction: activation.Local, effect: activation.Prepared.Assessment.Effect,
		arguments: arguments, consequences: activation.Prepared.Assessment.Consequences,
		ingress: activation.Ingress, startupIntent: activation.Intent}
	if err := attachApprovedResourceVerification(runner, activation.Approved, activation.Prepared); err != nil {
		return domain.AdapterResult{}, err
	}
	result, _, err := runner.Run(ctx, domain.AdapterRequest{Schema: 1, OperationID: operationID,
		Adapter: "resource", Action: activation.Local}, nil)
	return result, err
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
		cli.resourceWire = arguments[1]
		defer func() { cli.resourceWire = "" }()
		runner := &resourceApplyRunner{cli: cli, loaded: loaded, definition: definition,
			arguments: arguments, effect: domain.ActionSession}
		_, _, err := runner.Run(ctx, domain.AdapterRequest{Adapter: "resource", OperationID: cli.ensureOperationID(), Arguments: arguments[1:]}, nil)
		if err != nil {
			var sessionExit *resourceSessionExitError
			if errors.As(err, &sessionExit) {
				return sessionExit.code
			}
			cli.errorf("%s: session transport: %v", definition.Command, err)
			return 1
		}
		return 0
	}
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
		cli.resourceSessionTransport = string(encoded)
		defer func() { cli.resourceSessionTransport = "" }()
	}
	baseline := loaded
	bootstrap, err := cli.prepareResourceBootstrap(ctx, loaded, definition, invocation.Arguments)
	if err != nil {
		cli.errorf("%s: prepare bootstrap: %v", definition.Command, err)
		return 1
	}
	if bootstrap != nil {
		loaded = bootstrap.loaded
	}
	if definition.Endpoint != nil && invocation.Verb == "status" {
		cli.printResourceEndpoint(loaded, definition)
	}

	loaded = cli.resourceShutdownContext(ctx, loaded, definition, invocation.Verb)
	output, err := cli.resourceService().Prepare(ctx, loaded, definition, invocation.Arguments)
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
	resourceConsequences := slices.Clone(assessment.Consequences)
	assessment = bootstrap.augment(assessment)
	ingress, err := cli.resourceService().PrepareIngress(ctx, loaded, definition, invocation.Verb)
	if err != nil {
		cli.errorf("%s: prepare ingress: %v", definition.Command, err)
		return 1
	}
	intent, err := cli.resourceService().PrepareStartupIntent(ctx, loaded, definition, invocation.Verb)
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

	runner := &resourceApplyRunner{
		cli: cli, loaded: loaded, definition: definition, verb: invocation.Verb,
		localAction: localAction, effect: assessment.Effect, arguments: slices.Clone(invocation.Arguments),
		bootstrap: bootstrap, consequences: resourceConsequences, ingress: ingress, startupIntent: intent,
	}
	if exact {
		prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: cli, Definition: resourceCommandDefinition(definition), Arguments: slices.Clone(arguments), Loaded: loaded}
		if err := prepared.attachResourceExecution(runner, baseline, native); err != nil {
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
		if err := bootstrap.refresh(ctx, cli); err != nil {
			cli.errorf("%s: refresh bootstrap: %v", definition.Command, err)
			return 1
		}
		refreshedOutput, refreshErr := cli.resourceService().Prepare(ctx, loaded, definition, invocation.Arguments)
		if refreshErr != nil {
			cli.errorf("%s: refresh assessment: %v", definition.Command, refreshErr)
			return 1
		}
		refreshed, refreshErr := cli.resources.AssessPrepareResult(
			cli.coreActions, definition.Command, invocation.Verb, refreshedOutput,
		)
		if refreshErr != nil {
			cli.errorf("%s: refresh assessment: %v", definition.Command, refreshErr)
			return 1
		}
		refreshed = bootstrap.augment(refreshed)
		if refreshed.Action != assessment.Action {
			cli.errorf("%s: %v: resource action changed after confirmation",
				definition.Command, domain.ErrPlanStale)
			return 1
		}
		if !refreshed.Changed {
			return 0
		}
		if !slices.Equal(refreshed.Consequences, assessment.Consequences) {
			cli.errorf("%s: %v: resource consequences changed after confirmation",
				definition.Command, domain.ErrPlanStale)
			return 1
		}
	}
	orchestrator.Runner = runner
	_, diagnostics, err := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema:      1,
		OperationID: plan.OperationID,
		Adapter:     "resource",
		Action:      localAction,
		Arguments:   slices.Clone(invocation.Arguments[1:]),
	}, nil)
	writeAdapterDiagnostics(cli.options.Stderr, diagnostics)
	if err != nil {
		var sessionExit *resourceSessionExitError
		if errors.As(err, &sessionExit) {
			return sessionExit.code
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

type resourceApplyRunner struct {
	cli           *CLI
	loaded        config.Loaded
	definition    resource.Definition
	verb          string
	localAction   string
	effect        domain.ActionEffect
	arguments     []string
	bootstrap     *profileBootstrap
	consequences  []string
	ingress       *resources.Ingress
	startupIntent *resources.StartupIntent
	exact         *resourceExecution
	verify        *resourceExecution
	skipHandler   bool
	output        *protectedOutput // takes the link of a protected stream
}

func (runner *resourceApplyRunner) action() resources.Action {
	return resources.Action{Loaded: runner.loaded, Definition: runner.definition, Local: runner.localAction, Effect: runner.effect}
}

type resourceSessionExitError struct{ code int }

func (err *resourceSessionExitError) Error() string {
	return fmt.Sprintf("resource session exited with status %d", err.code)
}

func (runner *resourceApplyRunner) Run(
	ctx context.Context,
	request domain.AdapterRequest,
	protectedInput io.Reader,
) (result domain.AdapterResult, diagnostics string, err error) {
	result = domain.AdapterResult{Schema: 1, OperationID: request.OperationID, Status: "error"}
	if protectedInput != nil {
		return result, "", errors.New("resource apply does not accept protected input")
	}
	if request.Adapter != "resource" || request.Action != runner.localAction ||
		!slices.Equal(request.Arguments, runner.arguments[1:]) {
		return result, "", errors.New("resource apply request does not match prepared action")
	}
	if err := resource.CheckHandler(runner.definition.HandlerPath()); err != nil {
		return result, "", err
	}
	if runner.exact != nil {
		return runner.runExactResource(ctx, request)
	}
	if runner.bootstrap != nil {
		if err := runner.bootstrap.apply(ctx, runner.cli); err != nil {
			return result, "", err
		}
		output, err := runner.cli.resourceService().Prepare(ctx, runner.loaded, runner.definition, runner.arguments)
		if err != nil {
			return result, "", err
		}
		assessment, err := runner.cli.resources.AssessPrepareResult(runner.cli.coreActions, runner.definition.Command, runner.verb, output)
		if err != nil {
			return result, "", err
		}
		local, ok := resources.LocalAction(runner.definition, assessment.Action)
		if !ok || local != runner.localAction {
			return result, "", fmt.Errorf("%w: bootstrap changed resource action", domain.ErrPlanStale)
		}
		for _, consequence := range assessment.Consequences {
			if !slices.Contains(runner.consequences, consequence) {
				return result, "", fmt.Errorf("%w: bootstrap changed resource consequences", domain.ErrPlanStale)
			}
		}
	}
	if !runner.skipHandler {
		service := runner.cli.resourceService()
		environment := service.ApplyEnvironment(runner.loaded, runner.definition, runner.localAction, request.OperationID, runner.effect)
		// A controller session acts for the operator on this computer, whichever
		// yard is selected. The wire side runs on the owner and gets no agent.
		if agent, ok := runner.cli.baseEnv["SSH_AUTH_SOCK"]; ok && runner.effect == domain.ActionSession &&
			slices.Contains(runner.definition.ControllerSessions, runner.verb) {
			environment["SSH_AUTH_SOCK"] = agent
		}
		if runner.verify != nil {
			steps, err := json.Marshal(runner.verify.current.Steps)
			if err != nil {
				return result, "", err
			}
			environment["SUBYARD_RESOURCE_BINDING"] = runner.verify.current.Binding
			environment["SUBYARD_RESOURCE_STEPS"] = string(steps)
		}
		call := service.Call(runner.definition, runner.arguments, environment)
		var runErr error
		if runner.effect == domain.ActionSession {
			var err error
			if runErr, err = service.Processes.Session(ctx, call); err != nil {
				return result, "", err
			}
		} else {
			owner, release, err := service.OwnerBarrier(ctx, runner.loaded)
			if err != nil {
				return result, "", err
			}
			defer release()
			call.OwnerLock = owner
			if runner.output != nil {
				if err := runner.output.attach(&call); err != nil {
					return result, "", err
				}
			}
			runErr = service.Processes.Script(ctx, call)
		}
		if runErr != nil {
			if rollbackErr := runner.ingress.Rollback(runner.cli.resourceService(), runner.action(), request.OperationID); rollbackErr != nil {
				return result, "", fmt.Errorf("run resource handler: %w; owned ingress rollback failed: %v", runErr, rollbackErr)
			}
			if ctx.Err() != nil {
				return result, "", fmt.Errorf("run resource handler: %w", ctx.Err())
			}
			var exit *resource.HandlerExit
			if errors.As(runErr, &exit) {
				if runner.effect == domain.ActionSession && exit.Code >= 0 {
					return result, "", &resourceSessionExitError{code: exit.Code}
				}
				return result, "", fmt.Errorf("resource handler exited with status %d", exit.Code)
			}
			return result, "", fmt.Errorf("run resource handler: %w", runErr)
		}
	}
	if runner.verify != nil {
		if err := runner.verify.verify(ctx); err != nil {
			return result, "", err
		}
	}
	if err := runner.ingress.Apply(ctx, runner.cli.resourceService(), runner.action(), request.OperationID); err != nil {
		return result, "", err
	}
	if err := runner.startupIntent.Commit(ctx, runner.cli.resourceService()); err != nil {
		if runner.ingress != nil && runner.ingress.Up {
			if rollbackErr := runner.ingress.Rollback(runner.cli.resourceService(), runner.action(), request.OperationID); rollbackErr != nil {
				return result, "", fmt.Errorf("record startup intent: %w; owned ingress rollback failed: %v", err, rollbackErr)
			}
		}
		return result, "", err
	}
	result.Status = "ok"
	return result, "", nil
}

// Bounded native handlers may invoke audited core readers while this CLI owns
// the installation barrier. Delegate only that admitted OFD, never a caller FD.
// Session/wire transports have independent lifetimes and receive no barrier.
func (cli *CLI) resourceOwnerBarrier(ctx context.Context, loaded config.Loaded) (*os.File, func(), error) {
	if cli.ownerMutationLock == nil || cli.resourceWire != "" || cli.resourceSessionTransport != "" {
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
