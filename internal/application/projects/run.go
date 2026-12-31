package projects

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// PrepareAction captures what an action on this host needs before its
// assessment.
func (service Service) PrepareAction(ctx context.Context, project *Execution, command string) error {
	switch command {
	case "clone", "remove", "sync", "bind":
		project.approvedHookPaths = service.HookPaths(ctx, project.Loaded.Context)
	}
	if command == "sync" || command == "clone" || command == "export" {
		if err := service.PrepareSource(ctx, project); err != nil {
			return err
		}
		if command == "export" {
			return service.prepareExportDestination(ctx, project)
		}
	}
	return nil
}

// Recheck refuses an approved action whose inputs or source changed.
func (service Service) Recheck(ctx context.Context, project *Execution) error {
	if err := project.checkInputs(ctx); err != nil {
		return err
	}
	return service.CheckSource(ctx, project)
}

// Run applies the approved action. The second result is its diagnostics.
func (service Service) Run(ctx context.Context, orchestrator *application.Orchestrator, plan domain.OperationPlan, loaded config.Loaded, project *Execution, command string) (domain.AdapterResult, string, error) {
	incusPort := service.Incus()
	orchestrator.Runner = application.ProjectActionRunner{
		Data: service.Data(), Devices: service.Devices(), Archive: service.Archiver(),
		PreparedArchive: project.PreparedArchive, CloneRevision: project.CloneRevision, CloneUnborn: project.CloneUnborn, ExportObservedTree: project.ExportObservedTree,
		ExportSourceTree: project.ExportSourceTree,
		VerifyExport: func(ctx context.Context) error {
			return service.verifyLocalExport(ctx, project)
		},
		VerifyPrepared: true, RemovalApproval: project.removalApproval(),
		Exports: executionProjectExportStore(project, service.Exports(loaded)), Instances: incusPort, VSCode: service.VSCode(loaded),
		Extensions:         service.Extensions(),
		WorkspaceDirectory: filepath.Join(loaded.Context.Paths.ConfigHome, "workspaces"),
		Yard:               loaded.Context, Project: project.Record, YardIdentity: project.YardIdentity,
		SoftRemove: project.Environment["SUBYARD_PROJECT_REMOVE_SOFT"] == "1", ApprovedHookPaths: project.approvedHookPaths,
	}
	return orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Adapter: "project", Action: command,
	}, nil)
}

// RunEnvironment applies the approved project environment action, passing the
// protected operator input it was approved with.
func (service Service) RunEnvironment(ctx context.Context, orchestrator *application.Orchestrator, plan domain.OperationPlan, loaded config.Loaded, project *Execution, command string) (domain.AdapterResult, string, error) {
	var protected io.ReadCloser
	if project.SecretPath != "" {
		info, err := os.Lstat(project.SecretPath)
		if err != nil {
			return domain.AdapterResult{}, "", err
		}
		identity, err := service.FileIdentity(project.SecretPath, info)
		if err != nil {
			return domain.AdapterResult{}, "", err
		}
		if project.secretIdentity == nil || identity != project.secretIdentity {
			return domain.AdapterResult{}, "", fmt.Errorf("%w: protected project input changed", domain.ErrPlanStale)
		}
		file, err := os.Open(project.SecretPath)
		if err != nil {
			return domain.AdapterResult{}, "", err
		}
		opened, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return domain.AdapterResult{}, "", err
		}
		openedIdentity, err := service.FileIdentity(project.SecretPath, opened)
		if err != nil || openedIdentity != identity {
			_ = file.Close()
			return domain.AdapterResult{}, "", fmt.Errorf("%w: protected project input was replaced", domain.ErrPlanStale)
		}
		protected = file
		defer protected.Close()
	}
	orchestrator.Runner = application.ProjectEnvironmentRunner{
		Data: service.Data(), Yard: loaded.Context, Project: project.Record,
		Profile: project.Profile, HostLinks: project.HostLinks,
		Rebuild: project.Environment["SUBYARD_PROJECT_REBUILD"] == "1", HasSecret: project.SecretPath != "",
		PreparedObservation: project.ApprovedEnvironment,
	}
	result, stderr, err := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Adapter: "project-env", Action: command,
	}, protected)
	if err == nil && result.Status == "ok" && project.SecretPath != "" {
		file := protected.(*os.File)
		opened, statErr := file.Stat()
		if statErr != nil {
			return result, "", statErr
		}
		identity, identityErr := service.FileIdentity(project.SecretPath, opened)
		current, pathErr := os.Lstat(project.SecretPath)
		if identityErr != nil || pathErr != nil || identity != project.secretIdentity || !os.SameFile(opened, current) {
			return result, "", fmt.Errorf("%w: protected project input changed during transfer", domain.ErrPlanStale)
		}
	}
	return result, stderr, err
}
