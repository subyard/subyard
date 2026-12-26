package cli

import (
	"context"
	"errors"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func (prepared *preparedCommand) prepareKeys(ctx context.Context, _ *setup.Draft) error {
	protected := prepared.Definition.Name == "keys" && keysProtected(prepared.Arguments)
	if !protected && !grammar.KeysExact(prepared.Definition, prepared.Arguments) {
		return errors.New("credential operation requires its dedicated owner-local transport")
	}
	var input io.Reader = strings.NewReader("")
	if prepared.input != nil {
		input = prepared.input
	} else if protected {
		input = prepared.CLI.options.Stdin
	}
	runtime, err := prepared.CLI.credentialRuntimeWithStreams(prepared.Loaded, input, io.Discard, prepared.CLI.options.Stderr)
	if err != nil {
		return err
	}
	native, err := runtime.Prepare(ctx, prepared.Definition.Arg0, grammar.WithoutConsent(prepared.Arguments))
	if err != nil {
		return err
	}
	prepared.exactState = native.Binding
	prepared.stepsComplete = len(native.Steps) != 0 && native.Binding != ""
	prepared.steps = func() []domain.OperationStep { return domain.CloneOperationSteps(native.Steps) }
	prepared.ownConsequences = true
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return native.Action, domain.ActionDelta{Changed: native.Changed, Consequences: slices.Clone(native.Consequences)}, nil
	}
	prepared.executeNoOp = true // Native closures recheck captured metadata even for skip.
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		orchestrator.Runner = credentialAdapter{prepared: native}
		result, _, err := orchestrator.RunAdapter(ctx, prepared.Plan, domain.AdapterRequest{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Adapter: "credential", Action: "execute"}, nil)
		return result, err
	}
	return nil
}

func (cli *CLI) runPreparedKeys(ctx context.Context, loaded config.Loaded, definition command.Definition, arguments []string) int {
	prepared, err := cli.prepareCommand(ctx, prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments, ExplicitYard: true})
	if err != nil {
		cli.errorf("keys: %v", err)
		var usage domain.UsageError
		if errors.As(err, &usage) {
			return 2
		}
		return 1
	}
	defer prepared.Close()
	return cli.runPreparedCommand(ctx, prepared, cli.env["ASSUME_YES"] == "1" || keysAssumeYes(arguments))
}
