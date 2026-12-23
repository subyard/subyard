package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

type guestProgramRecorder struct {
	ports.YardExecutor
	execute func(ports.InstanceExecRequest) ports.InstanceExecResult
}

func (recorder guestProgramRecorder) Execute(_ context.Context, _ domain.Context, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	return recorder.execute(request), nil
}

func TestCleanupGuestProgramSizes(t *testing.T) {
	root := repositoryRoot(t)
	t.Run("soft cleanup", func(t *testing.T) {
		prepared, data := cleanupAssessmentCommand(t, `[{"path":"/srv/cache/test","identity":null}]`)
		program := filepath.Join("scripts", "lib", "yard-cleanup.py")
		source, err := os.ReadFile(filepath.Join(root, program))
		if err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(prepared.CLI.options.RepositoryRoot, program), source, 0o644)
		prepared.CLI.options.ProjectData = guestProgramRecorder{execute: func(request ports.InstanceExecRequest) ports.InstanceExecResult {
			testkit.CheckGuestProgramSize(t, "soft cleanup "+request.Command[3], request.Command[2])
			result, _ := data.Execute(t.Context(), domain.Context{}, request)
			return result
		}}
		if err := prepared.prepareCleanup(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := prepared.execute(t.Context(), nil, io.Discard); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("hard cleanup", func(t *testing.T) {
		source, err := os.ReadFile(filepath.Join(root, "scripts/lib/yard-cleanup-hard.py"))
		if err != nil {
			t.Fatal(err)
		}
		program := &CLI{options: Options{ProjectData: guestProgramRecorder{execute: func(request ports.InstanceExecRequest) ports.InstanceExecResult {
			testkit.CheckGuestCommandSize(t, request.Command, 2)
			return ports.InstanceExecResult{Stdout: []byte(`{"projects":[]}`)}
		}}}}
		if _, err := program.inspectCleanupBackup(t.Context(), config.Loaded{}, &hardCleanupJournal{}, source, true); err != nil {
			t.Fatal(err)
		}
	})
}
