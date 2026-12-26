package cli

import (
	"context"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/resource"
)

func resourceCommandDefinition(definition resource.Definition) command.Definition {
	return command.Definition{Name: definition.Command, Family: command.FamilyResourceVerb, Remote: command.RemoteForward,
		Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic,
		Summary: definition.Title, Verbs: slices.Clone(definition.Verbs)}
}

// Exact resource execution accepts the verbs whose handler prepares a v2 plan.
// Session and credential lease workflows retain their dedicated transports.
func (cli *CLI) resourceExactInvocation(definition resource.Definition, arguments []string) bool {
	invocation, err := grammar.ParseResource(arguments)
	return err == nil && !invocation.Help && slices.Contains(definition.PlanVerbs, invocation.Verb)
}

func (prepared *preparedCommand) prepareResourceInvocation(ctx context.Context, _ *setup.Draft) error {
	cli := prepared.CLI
	definition, ok := cli.resources.Lookup(prepared.Definition.Name)
	if !ok || !cli.resourceExactInvocation(definition, prepared.Arguments) {
		return fmt.Errorf("%w: resource invocation requires a dedicated transport", resource.ErrResourceActionUnknown)
	}
	invocation, err := grammar.ParseResource(prepared.Arguments)
	if err != nil {
		return err
	}
	baseline, loaded := prepared.Loaded, prepared.Loaded
	bootstrap, err := cli.setup().PrepareResourceBootstrap(ctx, loaded, definition, invocation.Arguments)
	if err != nil {
		return err
	}
	if bootstrap != nil {
		loaded = bootstrap.Loaded
	}
	var refusal error
	if prepared.input != nil {
		refusal = linkEndpointRefusal(loaded, definition)
	}
	operation, err := cli.resourceService().PrepareOperation(ctx, loaded, definition, invocation.Arguments, refusal)
	if err != nil {
		return err
	}
	operation.Service, operation.Bootstrap = cli.resourceService, cli.setup().BindBootstrap(bootstrap)
	prepared.Loaded = operation.Loaded
	if prepared.input != nil {
		output := &protectedOutput{yard: loaded.Context.YardName}
		operation.Output, prepared.input.output = output.attach, output
	}
	return prepared.attachResourceExecution(operation, bootstrap, baseline)
}

func (prepared *preparedCommand) attachResourceExecution(operation *resources.Operation, bootstrap *setup.Bootstrap, baseline config.Loaded) error {
	// A resource verb is a repair only as its declared shutdown, and only a
	// reversible shutdown without persistent data or external effects, as for
	// an orphaned ingress. Both facts are always recorded, so the decision in
	// Execute holds whatever admission is of record there.
	subject := releasegate.Subject{Declared: true, Pending: true, Member: releasegate.MemberResourceShutdown}
	if operation.Verb != operation.Definition.Shutdown || operation.Definition.Shutdown == "" {
		subject.Unfit = fmt.Errorf("only the declared shutdown of resource %s repairs a yard", operation.Definition.Command)
	} else if err := resources.CheckShutdown(operation.Definition, operation.Native.Assessment); err != nil {
		subject.Unfit = err
	}
	prepared.setGateSubject(subject)
	if err := operation.Approve(baseline); err != nil {
		return err
	}
	prepared.policy = commandPolicy(prepared.Definition, prepared.Loaded.Context, prepared.Arguments, nil)
	prepared.policy.RemotePolicy = domain.RemoteOnOwner
	prepared.exactState = operation.StateBinding()
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		action, delta := operation.ActionPlan()
		return action, delta, nil
	}
	prepared.stepsComplete = true
	prepared.steps = operation.Steps
	prepared.rootSteps = func(ctx context.Context) []setup.RootStep {
		if !operation.Assessment().Changed {
			return nil
		}
		return append(bootstrap.RootSteps(ctx, prepared.CLI.setup()), prepared.CLI.ingressRootSteps(operation.Ingress)...)
	}
	// Even an initially converged resource must validate its skips under the
	// owner lock and query the native verifier before reporting success.
	prepared.executeNoOp = true
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		// RPC supplies its diagnostic stream here; handler output must never
		// enter framed protocol stdout. A link goes to operation.Output instead.
		// Handler stderr stays on stderr, so a redirected stdout keeps its failure.
		operationCLI := prepared.CLI.child(childOutput)
		operationCLI.options.Stdout = diagnostics
		operation.Service, operation.Bootstrap = operationCLI.resourceService, operationCLI.setup().BindBootstrap(bootstrap)
		orchestrator.Runner = operation
		result, stderr, err := orchestrator.RunAdapter(ctx, prepared.Plan, domain.AdapterRequest{
			Schema: 1, OperationID: prepared.Plan.OperationID, Adapter: "resource", Action: operation.Local,
			Arguments: slices.Clone(operation.Arguments[1:]),
		}, nil)
		writeAdapterDiagnostics(diagnostics, stderr)
		return result, err
	}
	return nil
}
