package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
)

type provisionReporter struct{ output io.Writer }

func (reporter provisionReporter) NothingSelected() {
	fmt.Fprintln(reporter.output, "  [ ok ] No profile provision hook selected")
}

func (reporter provisionReporter) Diagnostics(text string) {
	writeAdapterDiagnostics(reporter.output, text)
}

func (reporter provisionReporter) ProfileStarted(name string) {
	fmt.Fprintf(reporter.output, "  [ .. ] provisioning %s\n", name)
}

func (reporter provisionReporter) ProfileCompleted(name string) {
	fmt.Fprintf(reporter.output, "  [ ok ] provisioned %s\n", name)
}

type provisionRequest struct {
	profile string
	list    bool
	scope   config.SettingScope // records a newly enabled profile
}

func parseProvisionArguments(arguments []string) (provisionRequest, error) {
	request := provisionRequest{}
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "-y", "--yes":
		case "-l", "--list":
			request.list = true
		case "--scope":
			if index++; request.scope != "" || index == len(arguments) || !grammar.ProfileScope(arguments[index]) {
				return request, errors.New("--scope accepts one of shared, host or yard")
			}
			request.scope = config.SettingScope(arguments[index])
		case "--git":
			return request, errors.New("provision saves a new profile in local settings; use config set ENVIRONMENT_PROFILES_ADD with --git to save it in Git")
		case "-h", "--help":
			return request, errors.New("help is not an executable provision operation")
		default:
			if strings.HasPrefix(argument, "-") {
				return request, fmt.Errorf("unknown option %q", argument)
			}
			if request.profile != "" {
				return request, errors.New("provision accepts at most one profile")
			}
			if !domain.SafeName(argument) {
				return request, fmt.Errorf("invalid profile %q", argument)
			}
			request.profile = argument
		}
	}
	if request.list && request.profile != "" {
		return request, errors.New("--list does not accept a profile")
	}
	if request.scope != "" && request.profile == "" {
		return request, errors.New("--scope requires a profile")
	}
	return request, nil
}

func (cli *CLI) prepareProvisionExecution(
	loaded config.Loaded,
	arguments []string,
	project *projects.Execution,
) (*profiles.Provision, error) {
	request, err := parseProvisionArguments(arguments)
	if err != nil {
		return nil, domain.UsageError{Cause: err}
	}
	if request.list {
		available, err := profiles.Provisionable(cli.options.RepositoryRoot)
		if err != nil {
			return nil, err
		}
		return &profiles.Provision{Profiles: available, List: true}, nil
	}
	return cli.profileService().PrepareProvision(loaded, request.profile, request.scope)
}

func printProvisionable(output io.Writer, names []string) {
	if len(names) == 0 {
		fmt.Fprintln(output, "No provisionable profiles")
		return
	}
	fmt.Fprintln(output, "Provisionable profiles:")
	for _, profile := range names {
		fmt.Fprintf(output, "  %s\n", profile)
	}
}

// profileService runs profile commands with this invocation's current call state.
func (cli *CLI) profileService() *profiles.Service {
	return &profiles.Service{Service: cli.resourceService(), OperationID: cli.operationID(), DispatcherPath: cli.options.DispatcherPath,
		Runtime: cli.profileRuntime, Connection: cli.profileConnection, ArtifactBinding: uninstall.ArtifactBinding,
		PlanIntegrations: cli.planIntegrations, Power: cli.lifecyclePowerService,
		InstallationOwner: func() (string, error) {
			_, _, owner, err := cli.servicePaths()
			return owner, err
		},
		CheckRunner: func(loaded config.Loaded, definition command.Definition) ports.AdapterRunner {
			return cli.operationOrchestrator(cli.operationID(), loaded, nil, &definition).Runner
		}}
}

func (cli *CLI) executeProvision(
	ctx context.Context,
	orchestrator *application.Orchestrator,
	loaded config.Loaded,
	plan domain.OperationPlan,
	execution *profiles.Provision,
	diagnostics io.Writer,
) (domain.AdapterResult, error) {
	service := cli.profileService()
	service.AuthorizeStart = func(ctx context.Context, loaded config.Loaded, instance ports.InstanceInfo) (bool, error) {
		steps, err := cli.provisionRootSteps(ctx, loaded, instance)
		if err != nil {
			return false, err
		}
		if err := cli.authorizeRootSteps(ctx, diagnostics, "provision", steps); err != nil {
			return false, err
		}
		return strings.EqualFold(instance.Status, "stopped") && cli.options.AdapterRunner == nil && cli.sudoPreauthorized(), nil
	}
	return service.Provision(ctx, orchestrator, loaded, plan, execution, provisionReporter{output: diagnostics})
}
