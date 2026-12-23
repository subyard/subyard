package projects

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// Observe assesses the action against the yard and records what it found.
func (service Service) Observe(
	ctx context.Context,
	commandName string,
	execution *Execution,
) (err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, execution.CloseSource())
		}
	}()
	if execution == nil {
		return errors.New("project execution is required")
	}
	if err := service.checkRecord(ctx, execution); err != nil {
		return err
	}
	switch commandName {
	case "sync", "clone":
		return service.ObserveCopy(ctx, execution)
	case "bind":
		instances := service.Incus()
		runner := application.ProjectActionRunner{Yard: execution.Loaded.Context, Project: execution.Record,
			Instances: instances, Data: service.Data()}
		var err error
		execution.ActionChanged, execution.bindDeviceConverged, execution.bindMetadataConverged, err =
			runner.ObserveBind(ctx, execution.ActionChanged, execution.bindDeviceConverged, execution.bindMetadataConverged)
		return err
	case "export":
		if execution.Record.Mode != domain.ProjectSync {
			return fmt.Errorf("%s projects cannot be exported", execution.Record.Mode)
		}
		if !domain.SafeID(execution.OperationID) {
			return errors.New("export assessment requires a safe operation ID")
		}
		if err := service.PrepareSource(ctx, execution); err != nil {
			return err
		}
		runner := application.ProjectActionRunner{Yard: execution.Loaded.Context, Project: execution.Record,
			Data: service.Data(), PreparedArchive: execution.PreparedArchive}
		changed, live, source, err := runner.ObserveExport(ctx, execution.ExportObservedTree)
		if err != nil {
			return err
		}
		if execution.ExportObservedTree == "" {
			execution.ExportObservedTree = live
			execution.ExportSourceTree = source
		}
		execution.ActionChanged = changed
		return nil
	case "up", "down":
		runner := application.ProjectActionRunner{Yard: execution.Loaded.Context, Project: execution.Record,
			Data: service.Data()}
		var err error
		execution.ActionChanged, execution.EnvironmentObserved, execution.ApprovedEnvironment, err =
			runner.ObserveEnvironment(ctx, commandName, execution.Profile, execution.SecretPath != "",
				execution.Environment["SUBYARD_PROJECT_REBUILD"] == "1", execution.ActionChanged,
				execution.EnvironmentObserved, execution.ApprovedEnvironment)
		return err
	default:
		return nil
	}
}

// ObserveCopy finds the identity of an independent copy.
// Physical names remain occupied after soft removal or an interrupted transfer.
// Observe without writing before consent; the physical action also checks its
// destination before writing the copy.
func (service Service) ObserveCopy(ctx context.Context, execution *Execution) error {
	result, err := service.Data().Execute(ctx, execution.Loaded.Context, ports.InstanceExecRequest{
		Command: []string{"sh", "-c", `set -eu; if [ -e /srv/workspaces ] || [ -L /srv/workspaces ]; then find /srv/workspaces -mindepth 1 -maxdepth 1 -printf '%f\0'; fi`},
	})
	if err != nil {
		return fmt.Errorf("inspect project workspace names: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("inspect project workspace names: exit %d", result.ExitCode)
	}
	execution.WorkspaceNames = nil
	for _, name := range strings.Split(string(result.Stdout), "\x00") {
		if domain.SafeProjectName(name) {
			execution.WorkspaceNames = append(execution.WorkspaceNames, name)
		}
	}
	if !execution.CopyObserved {
		admission, err := service.PreviewAdmission(ctx, execution.Loaded, execution.Store,
			execution.Record.HostPath, execution.Record.Mode, execution.RequestedName, execution.ExplicitName, execution.WorkspaceNames...)
		if err != nil {
			return err
		}
		execution.setCopyIdentity(admission.ProjectID, admission.Name)
		execution.CopyObserved = true
	}
	execution.ActionChanged = true
	return nil
}

// PrepareRemoval observes what a removal would delete.
func (service Service) PrepareRemoval(
	ctx context.Context,
	execution *Execution,
) error {
	if err := service.checkRecord(ctx, execution); err != nil {
		return err
	}
	action, _, err := execution.RemoveActionPlan()
	if err != nil {
		return err
	}
	instances := service.Incus()
	runner := application.ProjectActionRunner{Yard: execution.Loaded.Context, Project: execution.Record,
		Data: service.Data(), Instances: instances}
	return runner.ObserveRemoval(ctx, action, &execution.Removal, &execution.approvedRemoval)
}

func (service Service) checkRecord(ctx context.Context, execution *Execution) error {
	if execution == nil || execution.recordBefore == nil {
		return nil
	}
	var current domain.ProjectRecord
	var err error
	if execution.Loaded.Context.AccessKind == domain.AccessRemote {
		match, resolveErr := service.Owners.ResolveProject(ctx, execution.Loaded, execution.Record.ProjectID, true, true, true)
		err, current = resolveErr, match.Record
	} else {
		current, err = execution.Store.GetReadOnly(ctx, execution.Record.ProjectID)
	}
	if err != nil {
		return fmt.Errorf("%w: prepared project registration cannot be read: %v", domain.ErrPlanStale, err)
	}
	if current != *execution.recordBefore {
		return fmt.Errorf("%w: prepared project record changed", domain.ErrPlanStale)
	}
	if execution.recordApproved != nil && execution.Record != *execution.recordApproved {
		return fmt.Errorf("%w: prepared project execution identity changed", domain.ErrPlanStale)
	}
	return nil
}
