package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/cleanup"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

func cleanupMode(arguments []string) (bool, error) {
	soft, hard := false, false
	for _, argument := range arguments {
		switch argument {
		case "--yes", "-y":
		case "--soft":
			soft = true
		case "--hard":
			hard = true
		default:
			return false, domain.UsageError{Cause: fmt.Errorf("unknown cleanup option %q", argument)}
		}
	}
	if soft && hard {
		return false, domain.UsageError{Cause: errors.New("choose either --soft or --hard")}
	}
	return hard, nil
}

// cleanup cleans yards up with this invocation's current call state.
func (cli *CLI) cleanup() *cleanup.Service {
	return &cleanup.Service{
		Setup: cli.setup(), Recreation: func() (setup.Request, error) { return parseInitArguments([]string{"--yes"}) },
		Guest: func(ctx context.Context, yard domain.Context, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
			return cli.projectDataPlane().Execute(ctx, yard, request)
		},
		CheckTarget: func(loaded config.Loaded) error { return cli.checkNativeTargets(loaded, false, nil) },
		PrepareSudo: func(ctx context.Context, diagnostics io.Writer) error {
			return cli.prepareSudoPrivileges(ctx, diagnostics, cli.effectiveUID(), "cleanup")
		},
		ProvisionRunner: func(operationID string, loaded config.Loaded) ports.AdapterRunner {
			definition := command.Definition{Family: command.FamilyProvision}
			return cli.operationOrchestrator(operationID, loaded, nil, &definition).Runner
		},
	}
}

// hardCleanupOperation preserves reporting-only values throughout recovery,
// including recreation, so an authorized rollback remains readable.
func (cli *CLI) hardCleanupOperation() *CLI {
	return cli.child(childHardCleanup)
}

func (prepared *preparedCommand) prepareCleanup(ctx context.Context, _ *setup.Draft) error {
	hard, err := cleanupMode(prepared.Arguments)
	if err != nil {
		return err
	}
	var operation *cleanup.Operation
	if hard {
		operation, err = prepared.CLI.hardCleanupOperation().cleanup().PrepareHard(ctx, prepared.Loaded)
	} else {
		operation, err = prepared.CLI.cleanup().PrepareSoft(ctx, prepared.Loaded)
	}
	if err != nil {
		return err
	}
	prepared.policy.Consequences, prepared.exactState, prepared.stepsComplete = operation.Consequences, operation.ExactState, true
	prepared.assess, prepared.refresh, prepared.steps = operation.Assess, operation.Refresh, operation.Steps
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		return operation.Execute(ctx, prepared.Plan.OperationID, diagnostics)
	}
	return nil
}
