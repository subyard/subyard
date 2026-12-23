package cli

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestProjectExportAssessmentErrorRemovesPreparedArchive(t *testing.T) {
	cliFixture := newFixture(t)
	root, environment := cliFixture.Root, cliFixture.Environment
	program := cliFixture.New(Options{RepositoryRoot: root, Environment: environment, WorkingDir: root})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	execution := &projects.Execution{Loaded: loaded, Record: domain.ProjectRecord{Mode: domain.ProjectSync, HostPath: root}}
	t.Cleanup(func() { closePreparedSourceFixture(t, execution) })
	temporary := testkit.TempDir(t)
	t.Setenv("TMPDIR", temporary)
	failure := errors.New("export observation failed")
	program.options.ProjectArchive = projectActionArchive("archive")
	program.options.ProjectData = projectActionObservationProbe{execute: func(ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
		return ports.InstanceExecResult{}, failure
	}}
	execution.OperationID = "operation-export-failure"
	if err := program.projects().Observe(context.Background(), "export", execution); !errors.Is(err, failure) {
		t.Fatalf("error=%v", err)
	}
	entries, err := os.ReadDir(temporary)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed assessment left temporary entries: %v, error=%v", entries, err)
	}
}
