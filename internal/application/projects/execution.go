package projects

import (
	"context"
	"errors"
	"os"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
)

// Execution is one command on one project: what was prepared, approved and
// admitted until the command commits or aborts it.
type Execution struct {
	OwnerConnection       *ownerinventory.Connection
	Loaded                config.Loaded
	YardIdentity          string
	Arguments             []string
	Environment           map[string]string
	Record                domain.ProjectRecord
	Store                 *state.FileStore
	Commit                Commit
	Profile               application.ProjectEnvironmentProfile
	SecretPath            string
	HostLinks             []string
	PreparedArchive       *PreparedArchive
	sourceDigest          string
	SourceSize            int64
	CloneRevision         string
	CloneUnborn           bool
	sourceIdentity        string
	ExportSourceTree      string
	ExportObservedTree    string
	approvedRemoval       *application.ProjectRemovalObservation
	approvedHookPaths     []string
	OwnerCopy             *OwnerCopy
	OwnerExport           *OwnerExport
	ControllerExport      ports.PreparedProjectExport
	remoteCopy            bool
	bindDeviceConverged   bool
	bindMetadataConverged bool
	bindSourceBefore      os.FileInfo
	recordBefore          *domain.ProjectRecord
	recordApproved        *domain.ProjectRecord
	Inputs                Inputs
	secretIdentity        any
	ApprovedEnvironment   string
	EnvironmentObserved   string
	Reservation           *state.ProjectReservation
	OperationID           string
	ExplicitName          bool
	RequestedName         string
	RemoteReserved        bool
	PreviewExisting       *domain.ProjectRecord
	ActionChanged         bool
	WorkspaceNames        []string
	CopyObserved          bool
	Removal               application.ProjectRemovalObservation
	RequiresProjects      bool
	RequiresActiveTarget  bool
}

// Commit is what a successful execution does to the project registration.
type Commit string

const (
	CommitNone   Commit = ""
	CommitPut    Commit = "put"
	CommitDelete Commit = "delete"
)

// Inputs are the owner configuration a local execution was approved with.
type Inputs interface {
	// Check refuses inputs that changed since they were captured.
	Check(context.Context) error
	Binding() string
}

func (execution *Execution) checkInputs(ctx context.Context) error {
	if execution.Inputs == nil {
		return nil
	}
	return execution.Inputs.Check(ctx)
}

func (execution *Execution) inputBinding() string {
	if execution.Inputs == nil {
		return ""
	}
	return execution.Inputs.Binding()
}

// OwnerTransfer reports whether the execution serves another host's transfer.
func (execution *Execution) OwnerTransfer() bool {
	return execution.OwnerCopy != nil || execution.OwnerExport != nil
}

func (execution *Execution) RemoveActionPlan() (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil || execution.Commit != CommitDelete {
		return "", domain.ActionDelta{}, errors.New("project removal execution is required")
	}
	return application.PlanProjectRemoval(execution.Record, execution.Environment["SUBYARD_PROJECT_REMOVE_SOFT"] == "1")
}

func (execution *Execution) ActionPlan(commandName string) (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil {
		return "", domain.ActionDelta{}, errors.New("project execution is required")
	}
	return application.PlanProjectAction(commandName, execution.Record, execution.ActionChanged,
		execution.Environment["SUBYARD_PROJECT_REBUILD"] == "1", execution.automaticCopy(), execution.RequestedName)
}

func (execution *Execution) automaticCopy() bool {
	return (execution.Record.Mode == domain.ProjectSync || execution.Record.Mode == domain.ProjectGit) && !execution.ExplicitName && execution.PreviewExisting == nil
}

func (execution *Execution) setCopyIdentity(id, name string) {
	execution.Record.ProjectID, execution.Record.Name = id, name
	execution.Record.YardPath = state.YardPath(id)
	execution.Environment = Snapshot(execution.Record, false)
}

// Binding binds private source/admission facts without exposing host input.
func (execution *Execution) Binding() string {
	if execution == nil {
		return ""
	}
	return appoperation.StateDigest(struct {
		Source                                                    string
		Digest                                                    string
		Size                                                      int64
		Revision                                                  string
		Unborn                                                    bool
		RequestedName                                             string
		ExplicitName                                              bool
		Record                                                    domain.ProjectRecord
		Before                                                    *domain.ProjectRecord
		Profile                                                   application.ProjectEnvironmentProfile
		Environment                                               map[string]string
		Secret                                                    string
		SecretIdentity                                            any
		HostLinks                                                 []string
		Removal                                                   *application.ProjectRemovalObservation
		HookPaths                                                 []string
		ApprovedEnvironment, ExportSource, ExportObserved, Inputs string
		ExportDestination                                         string
	}{execution.Record.HostPath, execution.sourceDigest, execution.SourceSize, execution.CloneRevision, execution.CloneUnborn, execution.RequestedName, execution.ExplicitName,
		execution.Record, execution.recordBefore, execution.Profile, execution.Environment, execution.SecretPath, execution.secretIdentity, execution.HostLinks, execution.approvedRemoval, execution.approvedHookPaths,
		execution.ApprovedEnvironment, execution.ExportSourceTree, execution.ExportObservedTree, execution.inputBinding(), execution.exportDestinationBinding()})
}

func (execution *Execution) removalApproval() *application.ProjectRemovalApproval {
	if execution == nil || execution.approvedRemoval == nil {
		return nil
	}
	before := *execution.approvedRemoval
	return &application.ProjectRemovalApproval{WorkspaceChecked: before.WorkspaceChecked, WorkspacePresent: before.WorkspacePresent, EnvironmentChecked: before.EnvironmentChecked, EnvironmentPresent: before.EnvironmentPresent, DeviceChecked: before.DeviceChecked, DevicePresent: before.DevicePresent, EnvironmentID: before.EnvironmentID, StagedEnvironmentChecked: before.StagedEnvironmentChecked, StagedEnvironmentPresent: before.StagedEnvironmentPresent}
}

// Snapshot is the project as the environment of a command's physical leaves.
func Snapshot(record domain.ProjectRecord, exists bool) map[string]string {
	existsValue := "0"
	if exists {
		existsValue = "1"
	}
	return map[string]string{
		"SUBYARD_PROJECT_SNAPSHOT":  "1",
		"SUBYARD_PROJECT_ID":        record.ProjectID,
		"SUBYARD_PROJECT_NAME":      record.Name,
		"SUBYARD_PROJECT_HOST_PATH": record.HostPath,
		"SUBYARD_PROJECT_YARD_PATH": record.YardPath,
		"SUBYARD_PROJECT_MODE":      string(record.Mode),
		"SUBYARD_PROJECT_SSH_HOST":  record.SSHHost,
		"SUBYARD_PROJECT_TARGET":    record.Target,
		"SUBYARD_PROJECT_PROFILE":   record.Profile,
		"SUBYARD_PROJECT_DEVICE":    state.WorkspaceDeviceFor(record),
		"SUBYARD_PROJECT_EXISTS":    existsValue,
	}
}
