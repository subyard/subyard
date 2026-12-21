package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// prepareOwnerProjectCopy adapts the owner side of another host's sync.
func (cli *CLI) prepareOwnerProjectCopy(ctx context.Context, loaded config.Loaded, source projects.CopyDescriptor) (*preparedCommand, error) {
	project, err := cli.projects().PrepareOwnerCopy(ctx, loaded, source)
	if err != nil {
		return nil, err
	}
	definition, ok := cli.manifest.Lookup("sync")
	if !ok {
		return nil, errors.New("sync command is unavailable")
	}
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: cli, Definition: definition, Loaded: loaded, Project: project,
		exactState: project.CopyBinding(), stepsComplete: true}
	prepared.policy = commandPolicy(definition, loaded.Context, nil, project)
	prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := cli.projects().ObserveCopy(ctx, project); err != nil {
			return "", domain.ActionDelta{}, err
		}
		return project.ActionPlan("sync")
	}
	prepared.refresh = prepared.assess
	prepared.steps = func() []domain.OperationStep { return project.OperationSteps("sync") }
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		return cli.projects().BeginOwnerCopy(ctx, project, prepared.Plan)
	}
	prepared.closeResource = func() error { return cli.projects().AbortOwnerCopy(context.Background(), project) }
	if err := prepared.preparePlan(ctx); err != nil {
		return nil, errors.Join(err, prepared.Close())
	}
	return prepared, nil
}

// prepareOwnerProjectExport adapts the owner side of another host's export.
func (cli *CLI) prepareOwnerProjectExport(ctx context.Context, loaded config.Loaded, descriptor projects.ExportDescriptor) (*preparedCommand, error) {
	project, err := cli.projects().PrepareOwnerExport(ctx, loaded, descriptor)
	if err != nil {
		return nil, err
	}
	definition, ok := cli.manifest.Lookup("export")
	if !ok {
		return nil, errors.New("export command is unavailable")
	}
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: cli, Loaded: loaded, Definition: definition, Project: project,
		exactState: project.Binding(), stepsComplete: true}
	prepared.policy = commandPolicy(definition, loaded.Context, nil, project)
	prepared.steps = func() []domain.OperationStep { return project.OperationSteps("export") }
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return project.ActionPlan("export")
	}
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := cli.projects().CheckOwnerExport(ctx, project); err != nil {
			return "", domain.ActionDelta{}, err
		}
		return project.ActionPlan("export")
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		return cli.projects().BeginOwnerExport(ctx, project, prepared.Plan.OperationID)
	}
	prepared.closeResource = func() error { return cli.projects().CloseOwnerExport(project, prepared.Plan.OperationID) }
	if err := prepared.preparePlan(ctx); err != nil {
		return nil, errors.Join(err, prepared.Close())
	}
	return prepared, nil
}

// openOwnerSession opens an owner session that the command closes; its
// diagnostics are shown then.
func (prepared *preparedCommand) openOwnerSession(ctx context.Context, yard domain.Context) (owners.Session, error) {
	cli := prepared.CLI
	session, err := cli.openOwnerRPC(ctx, yard)
	if err != nil {
		return nil, err
	}
	previousClose := prepared.closeResource
	prepared.closeResource = func() error {
		var prior error
		if previousClose != nil {
			prior = previousClose()
		}
		err := session.Close()
		_, _ = cli.options.Stderr.Write(session.Diagnostics())
		return errors.Join(prior, err)
	}
	return session, nil
}

func (prepared *preparedCommand) prepareRemoteProjectCopy(ctx context.Context) error {
	cli := prepared.CLI
	remote, err := cli.projects().PrepareRemoteCopy(ctx, prepared.Project, prepared.openOwnerSession)
	if err != nil {
		return err
	}
	prepared.useOwnerPlan(remote.Exact.Plan)
	prepared.preview = func() {
		for _, consequence := range prepared.Plan.Consequences {
			fmt.Fprintln(cli.options.Stdout, "  "+consequence)
		}
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		result, transfer, err := remote.Run(ctx, orchestrator, prepared.Plan)
		writeAdapterDiagnostics(diagnostics, transfer)
		return result, err
	}
	return nil
}

func (prepared *preparedCommand) prepareRemoteProjectExport(ctx context.Context) error {
	remote, err := prepared.CLI.projects().PrepareRemoteExport(ctx, prepared.Project, prepared.openOwnerSession)
	if err != nil {
		return err
	}
	prepared.useOwnerPlan(remote.Exact.Plan)
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		result, report, err := remote.Run(ctx)
		writeAdapterDiagnostics(diagnostics, report)
		return result, err
	}
	return nil
}

// useOwnerPlan replaces the local assessment with the plan the owner approved.
func (prepared *preparedCommand) useOwnerPlan(plan domain.OperationPlan) {
	prepared.Plan, prepared.ownerPlan, prepared.executeNoOp = plan, true, true
	prepared.assess, prepared.refresh, prepared.steps = nil, nil, nil
}
