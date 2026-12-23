package projects

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
)

// ExportDescriptor carries facts about the controller's retained archive.
// Controller paths are opaque labels on the owner, never owner filesystem inputs.
type ExportDescriptor struct {
	Schema             int    `json:"schema"`
	ProjectID          string `json:"projectId"`
	SourceKey          string `json:"sourceKey"`
	ArchiveDigest      string `json:"archiveDigest"`
	ArchiveSize        int64  `json:"archiveSize"`
	SourceTree         string `json:"sourceTree"`
	Destination        string `json:"destination"`
	DestinationBinding string `json:"destinationBinding"`
}

// OwnerExport is the owner side of an export.
type OwnerExport struct {
	descriptor        ExportDescriptor
	temporaryIdentity string
	Finalized         bool
}

// HydrateExport replaces the controller's record with the owner's after
// checking that both name the same synced project.
func HydrateExport(project *Execution, owner domain.ProjectRecord) error {
	selected := project.Record
	if err := owner.Validate(owner.ProjectID); err != nil {
		return err
	}
	sourceKey := selected.SourceKey
	if sourceKey == "" && selected.HostPath != "" {
		sourceKey = state.SourceKey(selected.HostPath)
	}
	if owner.ProjectID != selected.ProjectID || owner.Name != selected.Name || owner.Mode != domain.ProjectSync || selected.Mode != domain.ProjectSync || owner.YardPath != state.YardPath(owner.ProjectID) || selected.YardPath != owner.YardPath || owner.Target != selected.Target || sourceKey != state.SourceKey(owner.HostPath) || selected.HostPath != "" && selected.HostPath != owner.HostPath {
		return fmt.Errorf("%w: authoritative export project differs from selected owner scope", domain.ErrPlanStale)
	}
	project.Record = owner
	before, approved := owner, owner
	project.recordBefore, project.recordApproved = &before, &approved
	return nil
}

func validExportDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && strings.ToLower(value) == value
}

func (descriptor ExportDescriptor) validate() error {
	if descriptor.Schema != 1 || !domain.SafeID(descriptor.ProjectID) || !validExportDigest(descriptor.SourceKey) || !validExportDigest(descriptor.ArchiveDigest) || !validExportDigest(descriptor.SourceTree) || !validExportDigest(descriptor.DestinationBinding) || descriptor.ArchiveSize <= 0 || !filepath.IsAbs(descriptor.Destination) || filepath.Clean(descriptor.Destination) != descriptor.Destination || len(descriptor.Destination) > 4096 || !utf8.ValidString(descriptor.Destination) || strings.ContainsFunc(descriptor.Destination, unicode.IsControl) {
		return errors.New("invalid retained project export descriptor")
	}
	return nil
}

func (service Service) prepareExportDestination(ctx context.Context, execution *Execution) error {
	if execution.ControllerExport != nil {
		return execution.ControllerExport.Check()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	store := service.Exports(execution.Loaded)
	var prepared ports.PreparedProjectExport
	var err error
	switch store := store.(type) {
	case ports.ProjectExportPreparer:
		prepared, err = store.PrepareExport(execution.Record.ProjectID)
	case ports.PreparedProjectExport:
		prepared, err = store, store.Check()
	default:
		return errors.New("exact export requires the native retained patch publisher")
	}
	if err != nil {
		return err
	}
	execution.ControllerExport = prepared
	return nil
}

func executionProjectExportStore(project *Execution, fallback ports.ProjectExportStore) ports.ProjectExportStore {
	if project != nil && project.ControllerExport != nil {
		return project.ControllerExport
	}
	return fallback
}

func (execution *Execution) exportDestinationBinding() string {
	if execution.OwnerExport != nil {
		return appoperation.StateDigest(execution.OwnerExport.descriptor)
	}
	if execution.ControllerExport != nil {
		return execution.ControllerExport.Binding()
	}
	return ""
}

// PrepareOwnerExport prepares the owner side of an export that another host
// requested.
func (service Service) PrepareOwnerExport(ctx context.Context, loaded config.Loaded, descriptor ExportDescriptor) (*Execution, error) {
	if err := descriptor.validate(); err != nil {
		return nil, err
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil, errors.New("export plan requires the local owner")
	}
	readOnly, err := state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
	if err != nil {
		return nil, err
	}
	record, err := readOnly.Get(ctx, descriptor.ProjectID)
	if err != nil {
		return nil, err
	}
	if record.Mode != domain.ProjectSync || state.SourceKey(record.HostPath) != descriptor.SourceKey {
		return nil, errors.New("export descriptor does not match the authoritative synced project")
	}
	before, approved := record, record
	project := &Execution{Loaded: loaded, Store: readOnly.Files, Record: record, recordBefore: &before, recordApproved: &approved, OperationID: service.OperationID(),
		OwnerExport: &OwnerExport{descriptor: descriptor}, sourceDigest: descriptor.ArchiveDigest, SourceSize: descriptor.ArchiveSize, ExportSourceTree: descriptor.SourceTree}
	project.Inputs, err = service.CaptureInputs(loaded)
	if err != nil {
		return nil, err
	}
	project.ExportObservedTree, err = application.ObserveProjectTree(ctx, service.Data(), loaded.Context, record.YardPath)
	if err != nil {
		return nil, err
	}
	project.ActionChanged = project.ExportObservedTree != project.ExportSourceTree
	return project, nil
}

// CheckOwnerExport refuses an approved export whose project, inputs or yard
// changed, and observes whether it still has work.
func (service Service) CheckOwnerExport(ctx context.Context, project *Execution) error {
	if err := service.checkRecord(ctx, project); err != nil {
		return err
	}
	if err := project.checkInputs(ctx); err != nil {
		return err
	}
	fresh, err := service.Owners.LoadYard(project.Loaded.Context.YardName, project.Loaded)
	if err != nil {
		return err
	}
	if appoperation.StateDigest(fresh.Context) != appoperation.StateDigest(project.Loaded.Context) {
		return fmt.Errorf("%w: owner export context changed", domain.ErrPlanStale)
	}
	live, err := application.ObserveProjectTree(ctx, service.Data(), project.Loaded.Context, project.Record.YardPath)
	if err != nil {
		return err
	}
	if live != project.ExportObservedTree && live != project.ExportSourceTree {
		return fmt.Errorf("%w: owner export source changed", domain.ErrPlanStale)
	}
	project.ActionChanged = live != project.ExportSourceTree
	return nil
}

// BeginOwnerExport creates the operation's snapshot directory in the yard.
func (service Service) BeginOwnerExport(ctx context.Context, project *Execution, operationID string) (domain.AdapterResult, error) {
	identity, err := application.CreateProjectExportTemporary(ctx, service.Data(), project.Loaded.Context, operationID)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	project.OwnerExport.temporaryIdentity = identity
	return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: operationID, Status: "ok", Output: map[string]any{"project": project.Record, "temporaryIdentity": identity, "observedTree": project.ExportObservedTree}}, nil
}

// CloseOwnerExport removes the snapshot directory that is still in the yard.
func (service Service) CloseOwnerExport(project *Execution, operationID string) error {
	if project.OwnerExport.temporaryIdentity == "" {
		return nil
	}
	return application.CleanupProjectExportTemporary(service.Data(), project.Loaded.Context, operationID, project.OwnerExport.temporaryIdentity)
}

// FinalizeOwnerTransfer verifies and closes the owner side of a transfer.
func (service Service) FinalizeOwnerTransfer(ctx context.Context, project *Execution, operationID string) (domain.AdapterResult, error) {
	if project == nil || project.OwnerExport == nil {
		return service.FinalizeOwnerCopy(ctx, project, operationID)
	}
	transfer := project.OwnerExport
	if transfer.Finalized {
		return domain.AdapterResult{}, errors.New("project export finalization already consumed")
	}
	if err := service.CheckOwnerExport(ctx, project); err != nil {
		return domain.AdapterResult{}, err
	}
	if transfer.temporaryIdentity != "" {
		if err := application.CheckProjectExportTemporary(ctx, service.Data(), project.Loaded.Context, operationID, transfer.temporaryIdentity); err != nil {
			return domain.AdapterResult{}, err
		}
		baseline, err := application.ObserveProjectTree(ctx, service.Data(), project.Loaded.Context, filepath.Join(application.ProjectExportTemporary(operationID), "a"))
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if baseline != transfer.descriptor.SourceTree {
			return domain.AdapterResult{}, fmt.Errorf("%w: export snapshot differs from approved controller source", domain.ErrPlanStale)
		}
		// A changed source becoming converged before diff is allowed; after a
		// retained diff, it must still be the original approved source tree.
		if !project.ActionChanged {
			return domain.AdapterResult{}, fmt.Errorf("%w: export source changed during transfer", domain.ErrPlanStale)
		}
	} else if project.ActionChanged {
		return domain.AdapterResult{}, fmt.Errorf("%w: export no-op acquired new work", domain.ErrPlanStale)
	}
	if transfer.temporaryIdentity != "" {
		if err := application.CleanupProjectExportTemporary(service.Data(), project.Loaded.Context, operationID, transfer.temporaryIdentity); err != nil {
			return domain.AdapterResult{}, err
		}
		transfer.temporaryIdentity = ""
	}
	transfer.Finalized = true
	return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: operationID, Status: "ok"}, nil
}

func (service Service) verifyLocalExport(ctx context.Context, project *Execution) error {
	if err := service.checkRecord(ctx, project); err != nil {
		return err
	}
	if err := project.checkInputs(ctx); err != nil {
		return err
	}
	fresh, err := service.Owners.LoadYard(project.Loaded.Context.YardName, project.Loaded)
	if err != nil {
		return err
	}
	if appoperation.StateDigest(fresh.Context) != appoperation.StateDigest(project.Loaded.Context) {
		return fmt.Errorf("%w: local export context changed", domain.ErrPlanStale)
	}
	live, err := application.ObserveProjectTree(ctx, service.Data(), project.Loaded.Context, project.Record.YardPath)
	if err != nil {
		return err
	}
	if live != project.ExportObservedTree {
		return fmt.Errorf("%w: local export source changed during diff", domain.ErrPlanStale)
	}
	return service.CheckSource(ctx, project)
}

// RemoteExport is an export whose owner approved the exact plan.
type RemoteExport struct {
	service    Service
	project    *Execution
	session    owners.Session
	descriptor ExportDescriptor
	Exact      appoperation.ExactPlan
}

// PrepareRemoteExport asks the owner for the exact plan of an export.
func (service Service) PrepareRemoteExport(ctx context.Context, project *Execution, open OpenSession) (remote *RemoteExport, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, project.CloseSource())
		}
	}()
	if project == nil || project.Loaded.Context.AccessKind != domain.AccessRemote {
		return nil, errors.New("remote export requires a controller project")
	}
	session, err := open(ctx, project.Loaded.Context)
	if err != nil {
		return nil, err
	}
	if err := session.Negotiate(ctx); err != nil {
		return nil, err
	}
	if err := session.RequireOperationSteps(); err != nil {
		return nil, err
	}
	ownerProjects, err := session.Projects(ctx, service.OperationID())
	if err != nil {
		return nil, err
	}
	var ownerRecord *domain.ProjectRecord
	for index := range ownerProjects {
		if ownerProjects[index].ProjectID == project.Record.ProjectID {
			if ownerRecord != nil {
				return nil, errors.New("owner export project identity is ambiguous")
			}
			ownerRecord = &ownerProjects[index]
		}
	}
	if ownerRecord == nil {
		return nil, fmt.Errorf("%w: owner export project no longer exists", domain.ErrPlanStale)
	}
	if err := HydrateExport(project, *ownerRecord); err != nil {
		return nil, err
	}
	if err := service.PrepareSource(ctx, project); err != nil {
		return nil, err
	}
	if err := service.prepareExportDestination(ctx, project); err != nil {
		return nil, err
	}
	archive, err := project.PreparedArchive.Open(ctx, project.Record.HostPath)
	if err != nil {
		return nil, err
	}
	tree, err := application.ProjectArchiveTreeDigest(archive)
	if err := errors.Join(err, archive.Close()); err != nil {
		return nil, err
	}
	descriptor := ExportDescriptor{Schema: 1, ProjectID: project.Record.ProjectID, SourceKey: state.SourceKey(project.Record.HostPath), ArchiveDigest: project.sourceDigest, ArchiveSize: project.SourceSize, SourceTree: tree, Destination: project.ControllerExport.Path(), DestinationBinding: project.ControllerExport.Binding()}
	if err := descriptor.validate(); err != nil {
		return nil, err
	}
	exact, err := session.Plan(ctx, service.OperationID(), struct {
		Command    string           `json:"command"`
		Exact      bool             `json:"exact"`
		StepSchema int              `json:"stepSchema"`
		Export     ExportDescriptor `json:"export"`
	}{"export", true, 1, descriptor})
	if err != nil {
		return nil, err
	}
	if err := appoperation.ValidateOwnerPlan(exact, service.OperationID(), "export"); err != nil {
		return nil, err
	}
	if !validExportDigest(exact.Digest) || len(exact.Plan.Steps) != 3 || exact.Plan.Confirmation != domain.ConfirmationNever {
		return nil, errors.New("owner returned an invalid exact export plan")
	}
	if exact.Plan.Steps[2].Target != "controller:"+descriptor.Destination {
		return nil, errors.New("owner export destination scope mismatch")
	}
	return &RemoteExport{service: service, project: project, session: session, descriptor: descriptor, Exact: exact}, nil
}

// Run compares the retained source with the owner's project and publishes the
// patch. report receives the outcome before the temporary draft is cleaned up.
func (remote *RemoteExport) Run(ctx context.Context, report func(diagnostics string)) (result domain.AdapterResult, runErr error) {
	service, project, session, descriptor := remote.service, remote.project, remote.session, remote.descriptor
	if err := service.CheckSource(ctx, project); err != nil {
		return domain.AdapterResult{}, err
	}
	if err := project.ControllerExport.Check(); err != nil {
		return domain.AdapterResult{}, err
	}
	response, err := session.Execute(ctx, remote.Exact)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if response.Result.Status != "ok" {
		return domain.AdapterResult{}, errors.New("owner export authorization response mismatch")
	}
	identity, _ := response.Result.Output["temporaryIdentity"].(string)
	var draft *application.ProjectExportDraft
	var runner application.ProjectActionRunner
	if identity != "" {
		encoded, err := json.Marshal(response.Result.Output["project"])
		if err != nil {
			return domain.AdapterResult{}, err
		}
		var ownerRecord domain.ProjectRecord
		if err := json.Unmarshal(encoded, &ownerRecord); err != nil {
			return domain.AdapterResult{}, err
		}
		observed, _ := response.Result.Output["observedTree"].(string)
		if ownerRecord != project.Record || !validExportDigest(observed) {
			return domain.AdapterResult{}, errors.New("owner authorized a different export project")
		}
		yard := project.Loaded.Context
		yard.YardName = yard.OwnerYardName
		if yard.YardName == "" {
			yard.YardName = "default"
		}
		runner = application.ProjectActionRunner{Data: service.Data(), Archive: service.Archiver(), PreparedArchive: project.PreparedArchive, Exports: project.ControllerExport, Yard: yard, Project: ownerRecord, ExportObservedTree: observed, ExportSourceTree: descriptor.SourceTree, VerifyPrepared: true}
		draft, err = runner.PrepareExport(ctx, remote.Exact.Plan.OperationID, identity)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		defer func() { runErr = errors.Join(runErr, draft.Close()) }()
	}
	if err := session.FinalizeProject(ctx, remote.Exact, &response); err != nil {
		return domain.AdapterResult{}, err
	}
	if response.Result.OperationID != remote.Exact.Plan.OperationID || response.Result.Status != "ok" {
		return domain.AdapterResult{}, errors.New("owner export verification response mismatch")
	}
	result = domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: remote.Exact.Plan.OperationID, Status: "ok", Output: map[string]any{"projectId": project.Record.ProjectID, "yardPath": project.Record.YardPath}}
	if draft == nil || !draft.Changed {
		report(fmt.Sprintf("no changes in the yard (%s)\n", project.Record.Name))
		return result, nil
	}
	path, err := runner.PublishExport(ctx, draft)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	result.Output["patch"] = path
	report(fmt.Sprintf("exported %s\npatch: %s\n", project.Record.Name, path))
	return result, nil
}
