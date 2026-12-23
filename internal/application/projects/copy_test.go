package projects

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/testkit"
)

// copyYard stores the project metadata written to it.
type copyYard struct{ metadata []byte }

func (yard *copyYard) Execute(_ context.Context, _ domain.Context, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if len(request.Stdin) != 0 {
		yard.metadata = request.Stdin
	}
	if request.Command[0] == "cat" {
		return ports.InstanceExecResult{Stdout: yard.metadata}, nil
	}
	return ports.InstanceExecResult{}, nil
}

func (*copyYard) Stream(_ context.Context, _ domain.Context, _ ports.InstanceExecRequest, input io.Reader) (ports.InstanceExecResult, error) {
	_, err := io.Copy(io.Discard, input)
	return ports.InstanceExecResult{}, err
}

// copySession admits one project and records its finalization.
type copySession struct {
	owners.Session
	admitted domain.ProjectRecord
	events   *[]string
}

func (session copySession) Execute(_ context.Context, exact operation.ExactPlan) (operation.OwnerResponse, error) {
	return operation.OwnerResponse{Plan: exact.Plan, Result: domain.AdapterResult{OperationID: exact.Plan.OperationID, Status: "ok", Output: map[string]any{"project": session.admitted}}}, nil
}

func (session copySession) FinalizeProject(context.Context, operation.ExactPlan, *operation.OwnerResponse) error {
	*session.events = append(*session.events, "finalized")
	return nil
}

func TestRemoteCopyReportsTheTransferBeforeTheOwnerFinalizes(t *testing.T) {
	ctx := context.Background()
	var empty bytes.Buffer
	if err := tar.NewWriter(&empty).Close(); err != nil {
		t.Fatal(err)
	}
	service, project := preparedArchiveExecution(t, &preparedArchiveFixture{payload: empty.String()})
	if err := service.PrepareSource(ctx, project); err != nil {
		t.Fatal(err)
	}
	yard := &copyYard{}
	service.Data = func() ports.YardExecutor { return yard }
	project.Loaded.Context.AccessKind = domain.AccessRemote
	project.Loaded.Context.Paths.DataHome = testkit.TempDir(t)
	record := domain.ProjectRecord{Schema: 1, IdentityVersion: 2, ProjectID: "Demo", Name: "Demo", HostPath: project.Record.HostPath, SourceKey: state.SourceKey(project.Record.HostPath),
		YardPath: state.YardPath("Demo"), Mode: domain.ProjectSync, SSHHost: "yard", Target: "yard"}

	plan := domain.OperationPlan{OperationID: "copy", Command: "sync", Effect: domain.CommandMutate, Confirmation: domain.ConfirmationNever, Target: domain.TargetLocalOwner}
	orchestrator := &application.Orchestrator{Clock: testkit.NewManualClock(time.Unix(0, 0))}
	plan, err := orchestrator.ConfirmResolved(ctx, plan, true)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	remote := &RemoteCopy{service: service, project: project, session: copySession{admitted: record, events: &events},
		source: CopyDescriptor{Source: record.HostPath, RequestedName: record.Name, TargetProfile: record.Target}, Exact: operation.ExactPlan{Plan: plan}}
	if _, err := remote.Run(ctx, orchestrator, plan, func(diagnostics string) { events = append(events, diagnostics) }); err != nil {
		t.Fatal(err)
	}
	if want := []string{"synced Demo -> " + record.YardPath + "\n", "finalized"}; !slices.Equal(events, want) {
		t.Fatalf("events = %q, want %q", events, want)
	}
}
