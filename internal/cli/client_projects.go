package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
)

func (cli *CLI) clientProjectsUsage(definition command.Definition) {
	fmt.Fprintf(cli.options.Stdout, "Usage: %s [-Y <yard or HostID/yard>] %s export|open [--check] [--config PATH]\n", cli.options.Program, definition.Name)
	fmt.Fprintln(cli.options.Stdout, "Export every registered project of one selected yard using its existing L1 SSH alias.")
	fmt.Fprintln(cli.options.Stdout, "Run on the GNU/Linux desktop controller. --check previews without writing or opening the application.")
	fmt.Fprintln(cli.options.Stdout, "--config selects the absolute configuration file used by the GUI. open requests import even after an unchanged export.")
	fmt.Fprintln(cli.options.Stdout, "Prepare SSH and host trust separately; this command never registers, repairs or starts a yard.")
}

func (prepared *preparedCommand) prepareClientProjects(ctx context.Context, _ *setup.Draft) error {
	cli := prepared.CLI
	request, err := grammar.ParseClientProjects(prepared.Arguments)
	if err != nil {
		return domain.UsageError{Cause: err}
	}
	export, err := cli.projects().PrepareClientExport(ctx, prepared.Loaded, cli.selectedYard(), cli.probeClientYard)
	if err != nil {
		return err
	}
	prepare := cli.options.ClientProjects
	if prepare == nil {
		prepare = cli.prepareDesktopClient
	}
	plan, err := prepare(ctx, prepared.Definition.Arg0, export.Export, request.ConfigPath)
	if err != nil {
		return err
	}
	if plan.Apply == nil || (request.Open && plan.Open == nil) {
		return errors.New("desktop client returned an incomplete export plan")
	}
	preview := func() {
		change := "unchanged"
		if plan.Changed {
			change = "update"
		}
		fmt.Fprintf(cli.options.Stdout, "Yard: %s/%s\nSSH: %s\nProjects: %d\nConfig: %s\nChanges: %s (%d added projects)\n", export.HostID, export.Yard, export.SSHHost, len(export.Projects), plan.Target, change, plan.Added)
		if len(export.Projects) == 0 {
			fmt.Fprintln(cli.options.Stdout, "Selected yard has no registered projects; existing declarations are preserved.")
		}
		if request.Open {
			fmt.Fprintln(cli.options.Stdout, "Open: request configuration import in the desktop application")
		}
	}
	if request.Check {
		prepared.displayOnly = preview
		return nil
	}
	prepared.preview = preview
	prepared.executeNoOp = true
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return "client.projects-export", domain.ActionDelta{Changed: plan.Changed || request.Open,
			Consequences: []string{"export selected yard projects to " + plan.Target}}, nil
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		result := domain.AdapterResult{Schema: 1, OperationID: prepared.Plan.OperationID, Status: "ok"}
		if err := cli.projects().RecheckClientExport(ctx, prepared.Loaded, cli.selectedYard(), cli.probeClientYard, export); err != nil {
			return result, err
		}
		if err := plan.Apply(ctx); err != nil {
			return result, err
		}
		if request.Open {
			if err := plan.Open(ctx); err != nil {
				return result, err
			}
			fmt.Fprintln(cli.options.Stdout, "Desktop import requested; verify the projects in the application.")
		} else {
			fmt.Fprintln(cli.options.Stdout, "Project declaration exported.")
		}
		return result, nil
	}
	return nil
}

func (cli *CLI) probeClientYard(ctx context.Context, route domain.Context, yard domain.OwnerYard) error {
	if cli.options.ClientYardProbe != nil {
		return cli.options.ClientYardProbe(ctx, route, yard)
	}
	return projects.ProbeYard(ctx, cli.native().YardSSH(environmentList(cli.env, nil)), route, yard)
}
