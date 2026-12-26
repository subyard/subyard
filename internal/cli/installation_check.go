package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/cleanup"
	"github.com/Subyard/Subyard/internal/application/installation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func (cli *CLI) checkUsage() error {
	_, err := fmt.Fprintf(cli.options.Stdout, `Usage: %[1]s check [--json]
       %[1]s [-Y NAME] check --host
Inspect the installed release, configuration, host and local state without changing them.
Yard substrate is not inspected; run %[1]s -Y NAME status and %[1]s -Y NAME security.
--host runs the host preflight for the selected yard.
`, cli.options.Program)
	return err
}

// runInstallationCheck is the read-only installation check. It runs before
// owner recovery, audit and the release gate, with read-only SSH trust.
func (cli *CLI) runInstallationCheck(ctx context.Context, explicit bool, arguments []string) int {
	structured, help, err := grammar.ParseInstallationCheck(arguments)
	if err != nil {
		cli.errorf("%v", err)
		return 2
	}
	if help {
		if err := cli.checkUsage(); err != nil {
			cli.errorf("check: %v", err)
			return 2
		}
		return 0
	}
	if explicit {
		cli.errorf("check inspects the whole installation; -Y NAME applies only to check --host")
		return 2
	}
	// Configuration is judged from its persisted sources, as config validate
	// does; host and state readers see the command environment.
	sources := cli.settingsService().SourceEnvironment()
	command := maps.Clone(cli.baseEnv)
	for _, key := range []string{"SUBYARD_YARD", "YARD_NAME", "ACCESS_KIND", "OWNER_ENDPOINT", "OWNER_YARD_NAME"} {
		delete(command, key)
	}
	if command["SUBYARD_OPERATOR_HOME"] == "" {
		command["SUBYARD_OPERATOR_HOME"] = command["HOME"]
	}
	trust := cli.sshTrust(installation.DataHome(sources), false)
	trust.ReadOnly = true
	defer trust.Close()
	report, err := application.InspectConformance(cli.installationCheck(sources, command).Sections(trust.Attach(ctx)))
	if err == nil {
		if structured {
			err = json.NewEncoder(cli.options.Stdout).Encode(report)
		} else {
			err = report.WriteText(cli.options.Stdout)
		}
	}
	if err != nil {
		cli.errorf("check: %v", err)
		return 2
	}
	return report.ExitCode()
}

func (cli *CLI) installationCheck(sources, command map[string]string) installation.Check {
	return installation.Check{
		Sources: sources, Command: command,
		LoadYard: func(name string, environment map[string]string) (config.Loaded, error) {
			return config.Load(config.LoadOptions{Catalog: &cli.catalog, RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: environment["SUBYARD_OPERATOR_HOME"],
				YardName: name, Environment: environment, ConfigLocked: true})
		},
		YardRefusal: func(home, name string, err error) (string, string) {
			return (settings.ProspectiveError{Home: home, Cause: err}).Error(), config.SourceRetry(home, name, err)
		},
		LegacyInputs: settings.LegacyInputsAt, ConfigTree: configTreeRefusals, CleanupJournals: cleanup.InspectJournals,
		Release: func() (func(context.Context) []domain.Inspected, error) {
			options, available, err := cli.mutationGateReleaseOptions()
			if err == nil && !available {
				err = errors.New("installed release paths are unavailable")
			}
			return func(ctx context.Context) []domain.Inspected { return cli.inspectInstalledRelease(ctx, options) }, err
		},
		Host: func(yard domain.Context, yards []domain.Context, environment map[string]string) installation.HostCheck {
			return cli.hostCheck(yard, yards, environment)
		},
		Credentials: func(loaded config.Loaded) (installation.CredentialStore, error) {
			return cli.credentialRuntimeWithStreams(loaded, nil, io.Discard, io.Discard)
		},
	}
}

// configTreeRefusals inspects the managed configuration tree below home.
func configTreeRefusals(home string) []installation.ConfigPathRefusal {
	var refusals []installation.ConfigPathRefusal
	for _, refusal := range settings.InspectTree(home) {
		result := installation.ConfigPathRefusal{Err: refusal}
		var permission *settings.PermissionError
		var unread *settings.ReadError
		switch {
		case errors.As(refusal, &permission):
			result.Path, result.Repair = permission.Path, permission.Repair()
		case errors.As(refusal, &unread):
			result.Path, result.Unread = unread.Path, true
		}
		refusals = append(refusals, result)
	}
	return refusals
}
