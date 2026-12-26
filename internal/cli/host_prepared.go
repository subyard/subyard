package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/hosts"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// hosts serves owner host registrations and identity with this invocation's ports.
func (cli *CLI) hosts() hosts.Service {
	return hosts.Service{
		RepositoryRoot:  cli.options.RepositoryRoot,
		BaseEnvironment: cli.baseEnv,
		Clock:           cli.options.Clock,
		SSH:             func() ownerinventory.SSH { return cli.native().OwnerSSH() },
		Remotes:         func(loaded config.Loaded) ports.RemoteControl { return cli.remoteControl(loaded, 0) },
		AdmitWrite:      cli.admitOwnerWrite,
		CaptureOwner: func(loaded config.Loaded) (hosts.OwnerWrite, error) {
			admission, err := captureOwnerWriteAdmission(loaded, cli.options.RepositoryRoot)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context) (func(), error) {
				return cli.acquireOwnerMutation(ctx, admission, false, true)
			}, nil
		},
		SourceEnvironment: func() map[string]string { return cli.settingsService().SourceEnvironment() },
		OpenInspector: func() hosts.SourceInspector {
			return cli.native().SourceInspector(cli.options.RepositoryRoot, cli.options.Stderr)
		},
		InspectAdmission: func(ctx context.Context, inspector hosts.SourceInspector) (releasetransition.SourceAdmission, error) {
			return cli.inspectConfigSourceAdmission(ctx, inspector)
		},
		Installation: func() (string, string, bool, error) {
			options, installed, err := cli.mutationGateReleaseOptions()
			return options.RuntimeRoot, options.ConfigHome, installed, err
		},
		GateRefuses: func(ctx context.Context) (bool, error) {
			outcome, err := cli.inspectMutationGate(ctx, "default")
			return outcome != nil, err
		},
	}
}

func (prepared *preparedCommand) prepareHost(ctx context.Context, _ *setup.Draft) error {
	arguments := grammar.WithoutConsent(prepared.Arguments)
	if len(arguments) == 0 || grammar.HelpRequested(arguments) {
		prepared.displayOnly = prepared.CLI.hostUsage
		return nil
	}
	release, err := prepared.CLI.admitOwnerWrite(ctx, prepared.Loaded)
	if err != nil {
		return err
	}
	defer release()
	if len(arguments) == 1 && arguments[0] == "list" {
		connections, err := (ownerinventory.Connections{Root: filepath.Join(prepared.Loaded.Context.Paths.DataHome, "owner-inventory")}).List()
		if err != nil {
			return err
		}
		prepared.displayOnly = func() {
			fmt.Fprintf(prepared.CLI.options.Stdout, "%-24s %s\n", "HOST ID", "OWNER ENDPOINT")
			for _, connection := range connections {
				fmt.Fprintf(prepared.CLI.options.Stdout, "%-24s %s\n", connection.HostID, connection.Destination)
			}
		}
		return nil
	}
	request, err := grammar.ParseHost(arguments)
	if err != nil {
		return fmt.Errorf("%w: %w", hosts.ErrUsage, err)
	}
	operation, err := prepared.CLI.hosts().Prepare(ctx, prepared.Loaded, request.Verb, request.Target, request.SourceHostID)
	if err != nil {
		return err
	}
	prepared.closeResource = operation.Close
	prepared.exactState = operation.StateDigest()
	prepared.policy.RemotePolicy = domain.RemoteOnController
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return operation.Action, domain.ActionDelta{Changed: true, Consequences: operation.Consequences}, nil
	}
	prepared.stepsComplete = true
	prepared.ownConsequences = true
	prepared.steps = func() []domain.OperationStep {
		step := operation.Step
		step.Consequence = operation.Consequences[0]
		return []domain.OperationStep{step}
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		if err := operation.Apply(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		fmt.Fprintln(output, operation.Result)
		return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Status: "ok"}, nil
	}
	return nil
}
