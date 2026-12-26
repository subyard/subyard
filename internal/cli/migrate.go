package cli

import (
	"context"
	"errors"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"maps"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// Migration belongs to the host installation. Its preparation must remain
// reachable without loading or recovering unrelated yard configuration.
func (cli *CLI) currentMigrationContext() (config.Loaded, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil {
		return config.Loaded{}, err
	}
	if !available {
		return config.Loaded{}, errors.New("installed release paths are unavailable")
	}
	environment := maps.Clone(cli.baseEnv)
	environment["SUBYARD_HOME"] = options.DataHome
	environment["SUBYARD_CONFIG_HOME"] = options.ConfigHome
	environment["YARD_RUNTIME_ROOT"] = options.RuntimeRoot
	environment["SUBYARD_OPERATION_ID"] = cli.ensureOperationID()
	return config.Loaded{
		Environment: environment,
		Context: domain.Context{
			YardName: "default", AccessKind: domain.AccessLocal,
			Paths: domain.RuntimePaths{DataHome: options.DataHome, ConfigHome: options.ConfigHome},
		},
	}, nil
}

func currentMigrationDisplay(arguments []string) (help, check bool) {
	return releaseruntime.CurrentMigrationDisplay(arguments)
}

func (cli *CLI) runCurrentMigration(ctx context.Context, definition command.Definition, arguments []string, explicit bool, yes bool) int {
	if explicit && !grammar.HelpRequested(arguments) {
		cli.errorf("migrate operates on this host's installed release; run it without a yard selector")
		return 2
	}
	loaded, err := cli.currentMigrationContext()
	if err != nil {
		cli.errorf("migrate: %v", err)
		return 1
	}
	if !cli.noAudit() {
		cli.audit(ctx, definition.Name, arguments, "", "")
	}
	prepared, err := cli.prepareCommand(ctx, prepareCommandRequest{
		Loaded: loaded, Definition: definition, Arguments: arguments,
	})
	if err != nil {
		return cli.reportPreparationError(definition, err)
	}
	defer prepared.Close()
	exit := cli.runPreparedCommand(ctx, prepared, yes || cli.env["ASSUME_YES"] == "1")
	if !grammar.CheckToken(arguments) {
		cli.publishAfterCommand(ctx, definition, loaded, arguments)
	}
	return exit
}

func (prepared *preparedCommand) prepareCurrentMigration(ctx context.Context, _ *setup.Draft) error {
	if prepared.Loaded.Context.AccessKind == domain.AccessRemote {
		return errors.New("migrate operates on the local installation; run it on the owner host")
	}
	cli := prepared.CLI
	loaded, err := cli.currentMigrationContext()
	if err != nil {
		return err
	}
	prepared.Loaded = loaded
	runtime := releaseruntime.New(cli.releaseRuntimeConfig(releaseruntime.RuntimeContext{
		OperatorHome: loaded.Context.Paths.OperatorHome, DataHome: loaded.Context.Paths.DataHome, ConfigHome: loaded.Context.Paths.ConfigHome, RuntimeRoot: loaded.Environment["YARD_RUNTIME_ROOT"], OperationID: cli.operationID(),
	}))
	operation, err := runtime.PrepareCurrentTransition(ctx, prepared.Arguments,
		loaded.Context.Paths.ConfigHome, "default")
	if err != nil {
		_ = runtime.Close()
		return err
	}
	execution := &releaseExecution{prepared: operation, yard: "default", runtime: runtime, phase: "execute",
		configHome: loaded.Context.Paths.ConfigHome,
		launcher:   filepath.Join(loaded.Environment["YARD_RUNTIME_ROOT"], "current", "bin", "yard")}
	prepared.closeResource = execution.Close
	prepared.profileFollowup = execution
	prepared.exactState = operation.Binding
	prepared.stepsComplete = operation.Binding != "" && len(operation.Steps) != 0
	prepared.steps = func() []domain.OperationStep { return domain.CloneOperationSteps(operation.Steps) }
	prepared.executeNoOp = true
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return operation.Action, domain.ActionDelta{Changed: operation.Changed, Consequences: operation.Consequences}, nil
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		return cli.executeRelease(ctx, orchestrator, prepared.Plan, execution)
	}
	return prepared.preparePostRepairInit(ctx, execution)
}
