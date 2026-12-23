package projects

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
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

// CopyDescriptor carries facts about a retained controller draft.
// Source is an opaque registry identity on the owner, never an owner file path.
type CopyDescriptor struct {
	Schema        int    `json:"schema"`
	Source        string `json:"source"`
	ArchiveDigest string `json:"archiveDigest"`
	ArchiveSize   int64  `json:"archiveSize"`
	TreeDigest    string `json:"treeDigest"`
	RequestedName string `json:"requestedName"`
	ExplicitName  bool   `json:"explicitName"`
	TargetProfile string `json:"targetProfile"`
}

// OwnerCopy is the owner side of a sync: the admission stays with it until the
// controller has streamed the source.
type OwnerCopy struct {
	Source      CopyDescriptor
	Reservation *state.ProjectReservation
	begun       bool
	finalized   bool
}

func (source CopyDescriptor) validate() error {
	validDigest := func(value string) bool {
		decoded, err := hex.DecodeString(value)
		return err == nil && len(decoded) == 32 && strings.ToLower(value) == value
	}
	if source.Schema != 1 || !filepath.IsAbs(source.Source) || filepath.Clean(source.Source) != source.Source || len(source.Source) > 4096 || !utf8.ValidString(source.Source) || strings.ContainsFunc(source.Source, unicode.IsControl) || !domain.SafeProjectName(source.RequestedName) || !validDigest(source.ArchiveDigest) || !validDigest(source.TreeDigest) || source.ArchiveSize <= 0 || !domain.SafeName(source.TargetProfile) {
		return errors.New("invalid retained project source descriptor")
	}
	return nil
}

func (execution *Execution) copySourceDescriptor(ctx context.Context) (CopyDescriptor, error) {
	if execution == nil || execution.PreparedArchive == nil || execution.Record.Mode != domain.ProjectSync {
		return CopyDescriptor{}, errors.New("sync requires retained controller input")
	}
	archive, err := execution.PreparedArchive.Open(ctx, execution.Record.HostPath)
	if err != nil {
		return CopyDescriptor{}, err
	}
	tree, err := application.ProjectArchiveContentDigest(archive, false)
	if err := errors.Join(err, archive.Close()); err != nil {
		return CopyDescriptor{}, err
	}
	target := execution.Record.Target
	if target == "" {
		target = "yard"
	}
	source := CopyDescriptor{Schema: 1, Source: execution.Record.HostPath, ArchiveDigest: execution.sourceDigest, ArchiveSize: execution.SourceSize, TreeDigest: tree, RequestedName: execution.RequestedName, ExplicitName: execution.ExplicitName, TargetProfile: target}
	return source, source.validate()
}

// PrepareOwnerCopy prepares the owner side of a sync that another host requested.
func (service Service) PrepareOwnerCopy(ctx context.Context, loaded config.Loaded, source CopyDescriptor) (*Execution, error) {
	if err := source.validate(); err != nil {
		return nil, err
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil, errors.New("project copy plan requires the local owner")
	}
	if err := RequireRole(loaded); err != nil {
		return nil, err
	}
	if err := ValidateTarget(service.RepositoryRoot, loaded, source.TargetProfile); err != nil {
		return nil, err
	}
	store, err := OpenPreparationStore(ctx, loaded.Context)
	if err != nil {
		return nil, err
	}
	project := &Execution{
		Loaded: loaded, Store: store, OperationID: service.OperationID(), RequestedName: source.RequestedName, ExplicitName: source.ExplicitName,
		sourceDigest: source.ArchiveDigest, SourceSize: source.ArchiveSize, RequiresProjects: true,
		OwnerCopy: &OwnerCopy{Source: source},
		Record:    domain.ProjectRecord{Schema: 1, IdentityVersion: 2, ProjectID: source.RequestedName, Name: source.RequestedName, HostPath: source.Source, SourceKey: state.SourceKey(source.Source), YardPath: state.YardPath(source.RequestedName), Mode: domain.ProjectSync, SSHHost: loaded.Context.SSHHost, Target: source.TargetProfile, ImportedAt: time.Now().UTC().Format(time.RFC3339)},
	}
	if source.TargetProfile != "yard" {
		project.Record.Profile = source.TargetProfile
	}
	project.approvedHookPaths = service.HookPaths(ctx, loaded.Context)
	return project, nil
}

// CopyBinding binds the retained source and the hook paths of an owner copy.
func (execution *Execution) CopyBinding() string {
	return appoperation.StateDigest(struct {
		Source CopyDescriptor
		Hooks  []string
	}{execution.OwnerCopy.Source, execution.approvedHookPaths})
}

// BeginOwnerCopy admits the confirmed copy.
func (service Service) BeginOwnerCopy(ctx context.Context, project *Execution, plan domain.OperationPlan) (domain.AdapterResult, error) {
	if project == nil || project.OwnerCopy == nil || project.OwnerCopy.begun || !plan.Confirmed {
		return domain.AdapterResult{}, errors.New("project copy is not authorized for admission")
	}
	copy := project.OwnerCopy
	fresh, err := service.Owners.LoadYard(project.Loaded.Context.YardName, project.Loaded)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if appoperation.StateDigest(fresh.Context) != appoperation.StateDigest(project.Loaded.Context) {
		return domain.AdapterResult{}, fmt.Errorf("%w: owner yard context changed", domain.ErrPlanStale)
	}
	if err := RequireRole(fresh); err != nil {
		return domain.AdapterResult{}, err
	}
	if err := ValidateTarget(service.RepositoryRoot, fresh, copy.Source.TargetProfile); err != nil {
		return domain.AdapterResult{}, err
	}
	admission, err := project.Store.Admit(ctx, project.OperationID, copy.Source.Source, domain.ProjectSync, copy.Source.RequestedName, copy.Source.ExplicitName, project.WorkspaceNames...)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if admission.Existing != nil || admission.Reservation == nil {
		return domain.AdapterResult{}, errors.New("sync requires one new independent owner admission")
	}
	copy.Reservation = admission.Reservation
	if copy.Source.ExplicitName && admission.ProjectID != project.Record.ProjectID {
		_ = service.AbortOwnerCopy(ctx, project)
		return domain.AdapterResult{}, fmt.Errorf("%w: explicit project copy name changed", domain.ErrPlanStale)
	}
	project.setCopyIdentity(admission.ProjectID, admission.Name)
	copy.begun = true
	// The retained native reservation belongs to OwnerCopy, not the ordinary
	// command commit/abort path: streaming has not happened yet.
	return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Status: "ok", Output: map[string]any{
		"project": project.Record, "approvedHookPaths": project.approvedHookPaths,
	}}, nil
}

// FinalizeOwnerCopy registers the copy after verifying what was streamed.
func (service Service) FinalizeOwnerCopy(ctx context.Context, project *Execution, operationID string) (domain.AdapterResult, error) {
	if project == nil || project.OwnerCopy == nil || !project.OwnerCopy.begun || project.OwnerCopy.finalized || project.OwnerCopy.Reservation == nil {
		return domain.AdapterResult{}, errors.New("project copy has no active owner admission")
	}
	copy := project.OwnerCopy
	live, err := application.ObserveProjectContentDigest(ctx, service.Data(), project.Loaded.Context, project.Record.YardPath, false)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if live != copy.Source.TreeDigest {
		return domain.AdapterResult{}, fmt.Errorf("%w: copied project content differs from approved source", domain.ErrPlanStale)
	}
	expected, err := application.ProjectMetadata(project.Record, project.Loaded.Context.YardName)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	result, err := service.Data().Execute(ctx, project.Loaded.Context, ports.InstanceExecRequest{Command: []string{"cat", filepath.Join(filepath.Dir(project.Record.YardPath), ".subyard-meta.json")}})
	if err != nil || result.ExitCode != 0 || !bytes.Equal(expected, result.Stdout) {
		return domain.AdapterResult{}, errors.New("copied project metadata does not match approved owner admission")
	}
	if err := project.Store.FinalizeOperation(ctx, project.OperationID, project.Record); err != nil {
		return domain.AdapterResult{}, err
	}
	copy.finalized, copy.Reservation = true, nil
	return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: operationID, Status: "ok", Output: map[string]any{"project": project.Record}}, nil
}

// AbortOwnerCopy releases an admission that was not finalized.
func (service Service) AbortOwnerCopy(ctx context.Context, project *Execution) error {
	if project == nil || project.OwnerCopy == nil {
		return nil
	}
	copy := project.OwnerCopy
	if copy.Reservation == nil {
		return nil
	}
	err := project.Store.AbortAdmission(ctx, copy.Reservation.OperationID)
	if err == nil {
		copy.Reservation = nil
	}
	return err
}

// RemoteCopy is a sync whose owner approved the exact copy plan.
type RemoteCopy struct {
	service Service
	project *Execution
	session owners.Session
	source  CopyDescriptor
	Exact   appoperation.ExactPlan
}

// OpenSession starts an owner session and keeps it for the caller to close.
type OpenSession func(context.Context, domain.Context) (owners.Session, error)

// PrepareRemoteCopy asks the owner for the exact plan of a sync.
func (service Service) PrepareRemoteCopy(ctx context.Context, project *Execution, open OpenSession) (remote *RemoteCopy, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, project.CloseSource())
		}
	}()
	if project == nil || project.Loaded.Context.AccessKind != domain.AccessRemote {
		return nil, errors.New("remote project copy requires controller sync")
	}
	if err := service.PrepareSource(ctx, project); err != nil {
		return nil, err
	}
	source, err := project.copySourceDescriptor(ctx)
	if err != nil {
		return nil, err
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
	exact, err := session.Plan(ctx, service.OperationID(), struct {
		Command    string          `json:"command"`
		Exact      bool            `json:"exact"`
		Source     *CopyDescriptor `json:"source"`
		StepSchema int             `json:"stepSchema"`
	}{"sync", true, &source, 1})
	if err != nil {
		return nil, err
	}
	if err := appoperation.ValidateOwnerPlan(exact, service.OperationID(), "sync"); err != nil {
		return nil, err
	}
	project.remoteCopy = true
	return &RemoteCopy{service: service, project: project, session: session, source: source, Exact: exact}, nil
}

// Run transfers the retained source under the owner's admission. report
// receives the diagnostics of the transfer before the owner finalizes the copy.
func (remote *RemoteCopy) Run(ctx context.Context, orchestrator *application.Orchestrator, plan domain.OperationPlan, report func(diagnostics string)) (domain.AdapterResult, error) {
	service, project, session, source := remote.service, remote.project, remote.session, remote.source
	if err := service.CheckSource(ctx, project); err != nil {
		return domain.AdapterResult{}, err
	}
	response, err := session.Execute(ctx, remote.Exact)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if response.Result.Status != "ok" {
		return domain.AdapterResult{}, errors.New("owner project admission response mismatch")
	}
	encoded, err := json.Marshal(response.Result.Output)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	var admission struct {
		Project           domain.ProjectRecord `json:"project"`
		ApprovedHookPaths []string             `json:"approvedHookPaths"`
	}
	if err := json.Unmarshal(encoded, &admission); err != nil {
		return domain.AdapterResult{}, err
	}
	admitted := admission.Project
	if err := admitted.Validate(admitted.ProjectID); err != nil {
		return domain.AdapterResult{}, err
	}
	if admitted.Mode != domain.ProjectSync || admitted.HostPath != source.Source || admitted.SourceKey != state.SourceKey(source.Source) || admitted.Target != source.TargetProfile || source.ExplicitName && admitted.ProjectID != source.RequestedName {
		return domain.AdapterResult{}, errors.New("owner admitted a different project copy scope")
	}
	project.Record = admitted
	yard := project.Loaded.Context
	yard.YardName = yard.OwnerYardName
	if yard.YardName == "" {
		yard.YardName = "default"
	}
	orchestrator.Runner = application.ProjectActionRunner{Data: service.Data(), Archive: service.Archiver(), PreparedArchive: project.PreparedArchive, Project: project.Record, Yard: yard, ApprovedHookPaths: admission.ApprovedHookPaths}
	result, stderr, err := orchestrator.RunAdapter(ctx, TransferPlan(plan), domain.AdapterRequest{Schema: domain.AdapterProtocolSchema, OperationID: remote.Exact.Plan.OperationID, Adapter: "project", Action: "sync"}, nil)
	report(stderr)
	if err != nil || result.Status != "ok" {
		return result, err
	}
	if err := session.FinalizeProject(ctx, remote.Exact, &response); err != nil {
		return result, err
	}
	if response.Result.OperationID != remote.Exact.Plan.OperationID || response.Result.Status != "ok" {
		return result, errors.New("owner project finalization response mismatch")
	}
	if err := service.Owners.Invalidate(project.Loaded); err != nil {
		return result, err
	}
	return result, nil
}

// TransferPlan is the plan of the transfer alone. The owner authorized the
// action assessment. The controller consumes the same confirmed operation and
// bounded steps solely to transfer its retained input.
func TransferPlan(owner domain.OperationPlan) domain.OperationPlan {
	owner.Assessment = nil
	owner.ConfirmationRequest = nil
	return owner
}
