package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/shellquote"
)

// projects serves the project use cases with this invocation's ports.
func (cli *CLI) projects() projects.Service {
	return projects.Service{
		RepositoryRoot: cli.options.RepositoryRoot, WorkingDir: cli.options.WorkingDir,
		Owners: cli.owners(), ExplicitYard: cli.yardExplicit, OperationID: cli.ensureOperationID,
		Activate: cli.activateProjectContext,
		Incus: func() ports.IncusReader {
			incusPort, _ := cli.statusPorts()
			return incusPort
		},
		Data: cli.projectDataPlane, Devices: cli.projectDeviceManager, Archiver: cli.projectArchiver,
		Exports: cli.projectExportStore, VSCode: cli.projectVSCode,
		Extensions: func() []string { return strings.Fields(cli.env["CODE_RECOMMENDED_EXTENSIONS"]) },
		HookPaths: func(ctx context.Context, yard domain.Context) []string {
			return cli.native().ProjectHookPaths(ctx, cli.options.RepositoryRoot, yard, cli.projectDataPlane())
		},
		CaptureInputs: cli.captureProjectInputs,
		FileIdentity:  func(path string, info os.FileInfo) (any, error) { return ownerInputIdentity(path, info) },
		OwnerState:    cli.remoteProjectStateCall,
		ForwardOwnerState: func(ctx context.Context, yard domain.Context, arguments []string) int {
			return cli.forwardRemote(ctx, yard, "_project-state", arguments)
		},
	}
}

// projectInputs are the owner inputs of a project execution.
type projectInputs struct {
	cli      *CLI
	baseline *ownerInputBaseline
}

func (cli *CLI) captureProjectInputs(loaded config.Loaded) (projects.Inputs, error) {
	baseline, err := cli.captureOwnerInputs(loaded, "", nil)
	if err != nil {
		return nil, err
	}
	return projectInputs{cli: cli, baseline: baseline}, nil
}

func (inputs projectInputs) Check(ctx context.Context) error {
	return inputs.baseline.check(ctx, inputs.cli)
}

func (inputs projectInputs) Binding() string { return inputs.baseline.binding() }

func (cli *CLI) prepareProjectExecution(
	ctx context.Context,
	loaded config.Loaded,
	definition command.Definition,
	arguments []string,
	explicit bool,
	readOnly bool,
) (execution *projects.Execution, err error) {
	switch definition.Name {
	case "init", "provision":
		execution, err = cli.projects().PrepareInventory(ctx, loaded)
		if err == nil {
			execution.Arguments = arguments
		}
	case "sync", "bind":
		execution, err = cli.prepareProjectImport(ctx, loaded, definition.Name, arguments)
	case "clone":
		execution, err = cli.prepareProjectClone(ctx, loaded, arguments)
	case "code", "export", "remove", "shell", "up", "down", "info":
		execution, err = cli.prepareExistingProject(ctx, loaded, definition.Name, arguments, explicit, readOnly)
	}
	if err != nil || execution == nil {
		return nil, err
	}
	return execution, cli.projects().Bind(ctx, execution, definition.Name)
}

func (cli *CLI) prepareProjectImport(
	ctx context.Context,
	loaded config.Loaded,
	name string,
	arguments []string,
) (*projects.Execution, error) {
	request, err := grammar.ParseProjectImport(arguments)
	if err != nil {
		return nil, err
	}
	execution, err := cli.projects().PrepareImport(ctx, loaded, name, projects.Import(request))
	if err != nil {
		return nil, err
	}
	execution.Arguments = arguments
	return execution, nil
}

func (cli *CLI) prepareProjectClone(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) (*projects.Execution, error) {
	request, err := grammar.ParseProjectClone(arguments)
	if err != nil {
		return nil, err
	}
	execution, err := cli.projects().PrepareClone(ctx, loaded, projects.Clone(request))
	if err != nil {
		return nil, err
	}
	execution.Arguments = arguments
	return execution, nil
}

func (cli *CLI) prepareExistingProject(
	ctx context.Context,
	loaded config.Loaded,
	name string,
	arguments []string,
	explicit bool,
	readOnly bool,
) (*projects.Execution, error) {
	selector, present, err := grammar.ParseProjectSelector(name, arguments)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	flags := grammar.ParseProjectFlags(arguments)
	execution, err := cli.projects().PrepareExisting(ctx, loaded, projects.Existing{
		Command: name, Selector: selector, Explicit: explicit, ReadOnly: readOnly,
		Soft: flags.Soft, Rebuild: flags.Rebuild,
	})
	if err != nil {
		return nil, err
	}
	if name == "remove" && flags.Purge {
		fmt.Fprintln(cli.options.Stderr, "warning: --purge is deprecated; full removal is the default (--soft keeps the copy)")
	}
	execution.Arguments = arguments
	// Owner-forwarded commands receive a stable ID, never a controller-only host path.
	if execution.Loaded.Context.AccessKind == domain.AccessRemote &&
		(name == "shell" || name == "up" || name == "down" || name == "info" || name == "remove") {
		execution.Arguments = grammar.ReplaceProjectSelector(name, arguments, execution.Record.ProjectID)
	}
	return execution, nil
}

// activateProjectContext makes a yard the selected one of this invocation: its
// settings enter the environment that later steps and children read.
func (cli *CLI) activateProjectContext(name string, loaded config.Loaded, requireProjects bool) (config.Loaded, error) {
	if selected, ok := cli.ownerRoutes.Yards[name]; ok {
		if requireProjects && selected.Context.AccessKind != domain.AccessRemote {
			if err := projects.RequireRole(selected); err != nil {
				return config.Loaded{}, err
			}
		}
		for key, value := range selected.Environment {
			cli.env[key] = value
		}
		cli.setSelectedYard(name)
		cli.env["SUBYARD_CONFIG_LOADED"] = "1"
		cli.env["SUBYARD_ENGINE_CONTEXT"] = "1"
		return selected, nil
	}
	if name == loaded.Context.YardName {
		if requireProjects && loaded.Context.AccessKind != domain.AccessRemote {
			if err := projects.RequireRole(loaded); err != nil {
				return config.Loaded{}, err
			}
		}
		return loaded, nil
	}
	selected, err := cli.loadInventoryLoaded(name, loaded)
	if err != nil {
		return config.Loaded{}, err
	}
	if requireProjects && selected.Context.AccessKind != domain.AccessRemote {
		if err := projects.RequireRole(selected); err != nil {
			return config.Loaded{}, err
		}
	}
	for _, key := range []string{
		"YARD_NAME", "ACCESS_KIND", "ENVIRONMENT_PROFILES", "YARD_KIND", "YARD_INSTANCE_NAME", "INCUS_PROJECT",
		"INCUS_BRIDGE", "SSH_HOST", "SSH_PORT", "OWNER_ENDPOINT", "OWNER_YARD_NAME", "SHIFT_MODE",
		"FORWARD_SSH_AGENT", "DEV_SUDO", "DEV_UID", "DEV_USER", "NESTED_E2E_VMS",
		"SUBYARD_STATE_DIR", "RESTRICTED_DISK_PATHS", "HOST_BASE", "SRV_VOLUME",
	} {
		delete(cli.env, key)
	}
	for key, value := range selected.Environment {
		cli.env[key] = value
	}
	cli.setSelectedYard(name)
	cli.env["SUBYARD_CONFIG_LOADED"] = "1"
	cli.env["SUBYARD_ENGINE_CONTEXT"] = "1"
	return selected, nil
}

func (cli *CLI) remoteProjectStateCall(
	ctx context.Context,
	yard domain.Context,
	arguments []string,
) ([]byte, error) {
	remote := []string{"yard"}
	if yard.OwnerYardName != "" {
		remote = append(remote, "-Y", yard.OwnerYardName)
	}
	remote = append(remote, "_project-state")
	remote = append(remote, arguments...)
	parts := make([]string, len(remote))
	for index, argument := range remote {
		parts[index] = shellquote.Word(argument)
	}
	line := "SUBYARD_OPERATION_ID=" + shellquote.Word(cli.operationID()) +
		" " + strings.Join(parts, " ")
	sshArguments, err := cli.sshArguments(ctx, yard.OwnerEndpoint,
		[]string{"-T", yard.OwnerEndpoint, "--", "bash", "-lc", shellquote.Word(line)})
	if err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, "ssh", sshArguments...)
	command.Dir = cli.options.WorkingDir
	command.Env = environmentList(cli.env, nil)
	command.Stderr = cli.options.Stderr
	output, err := command.Output()
	if err != nil {
		return nil, err
	}
	return output, nil
}
