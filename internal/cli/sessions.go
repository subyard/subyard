package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/application/sessions"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
)

// sessions admits yard sessions with this invocation's ports.
func (cli *CLI) sessions() sessions.Service {
	return sessions.Service{
		Incus: func() ports.IncusReader {
			incusPort, _ := cli.statusPorts()
			return incusPort
		},
		Terminal: cli.terminal(),
	}
}

func (cli *CLI) terminal() sessions.Terminal {
	return cli.native().Terminal(environmentList(cli.env, nil), cli.options.WorkingDir,
		cli.options.Stdin, cli.options.Stdout, cli.options.Stderr)
}

// runExternal attaches the operator's terminal to a host program and passes
// its exit code on.
func (cli *CLI) runExternal(ctx context.Context, program string, arguments []string) int {
	code, err := cli.terminal().Attach(ctx, program, arguments)
	if err != nil {
		cli.errorf("run %s: %v", program, err)
		return 1
	}
	return code
}

func (cli *CLI) runLogs(ctx context.Context, loaded config.Loaded, arguments []string) int {
	journal, help, err := grammar.ParseLogs(arguments)
	if err != nil {
		cli.errorf("logs: %v", err)
		return 2
	}
	if help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s logs [-f] [-n LINES] [UNIT]\n", cli.options.Program)
		return 0
	}
	session, err := cli.sessions().Logs(ctx, loaded.Context, journal)
	if unread := (*sessions.InstanceError)(nil); errors.As(err, &unread) {
		cli.errorf("logs: instance %q is unavailable: %v", loaded.Context.YardInstanceName, unread.Cause)
		return 1
	}
	if errors.Is(err, sessions.ErrNotRunning) {
		cli.errorf("logs: yard is not running")
		return 1
	}
	if err != nil {
		cli.errorf("logs: %v", err)
		return 1
	}
	return cli.runExternal(ctx, sessions.IncusClient, session)
}

func (cli *CLI) runUsage(ctx context.Context, loaded config.Loaded, arguments []string) int {
	report, help := grammar.ParseUsage(arguments)
	if help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s usage [CCUSAGE ARG...]\n", cli.options.Program)
		return 0
	}
	session, err := cli.sessions().Usage(ctx, loaded.Context, report)
	if errors.Is(err, sessions.ErrNotRunning) {
		cli.errorf("usage: yard is not running")
		return 1
	}
	if errors.Is(err, sessions.ErrNoUsageTool) {
		hint := cli.env["SUBYARD_USAGE_REPAIR_HINT"]
		if hint == "" {
			hint = cli.yardHint(loaded.Context) + " init"
		}
		cli.errorf("usage: /usr/local/bin/ccusage is missing or not executable; repair with: %s", hint)
		return 1
	}
	if err != nil {
		cli.errorf("usage: %v", err)
		return 1
	}
	return cli.runExternal(ctx, sessions.IncusClient, session)
}

func (cli *CLI) runShell(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
	project *projects.Execution,
) int {
	request, err := grammar.ParseShell(arguments)
	if err != nil {
		cli.errorf("shell: %v", err)
		return 2
	}
	if request.Help {
		fmt.Fprintf(cli.options.Stdout,
			"Usage: %s shell [--root] [PROJECT] [-- COMMAND...]\n", cli.options.Program)
		return 0
	}
	shell := sessions.Shell{Root: request.Root, Selector: request.Selector, Command: request.Command}
	if project != nil {
		shell.Path = project.Record.YardPath
	}
	session, err := cli.sessions().Shell(ctx, loaded.Context, shell)
	if errors.Is(err, sessions.ErrNoProjectPath) {
		cli.errorf("shell: project %q has no yard path", shell.Selector)
		return 1
	}
	if errors.Is(err, sessions.ErrNotRunning) {
		cli.errorf("shell: yard is not running - start it: %s start", cli.yardHint(loaded.Context))
		return 1
	}
	if err != nil {
		cli.errorf("shell: %v", err)
		return 1
	}
	return cli.runExternal(ctx, sessions.IncusClient, session)
}
