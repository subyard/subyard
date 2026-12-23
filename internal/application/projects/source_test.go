package projects

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

type preparedArchiveFixture struct {
	payload  string
	opens    int
	closeErr error
}

func (fixture *preparedArchiveFixture) Open(context.Context, string) (io.ReadCloser, error) {
	fixture.opens++
	return &preparedArchiveInput{Reader: strings.NewReader(fixture.payload), closeErr: fixture.closeErr}, nil
}

type preparedArchiveInput struct {
	io.Reader
	closeErr error
}

func (input *preparedArchiveInput) Close() error { return input.closeErr }

func preparedArchiveExecution(t *testing.T, fixture *preparedArchiveFixture) (Service, *Execution) {
	t.Helper()
	service := Service{Archiver: func() ports.DirectoryArchiver { return fixture }}
	execution := &Execution{Record: domain.ProjectRecord{Mode: domain.ProjectSync, HostPath: testkit.TempDir(t)}}
	t.Cleanup(func() {
		if err := execution.CloseSource(); err != nil {
			t.Fatal(err)
		}
	})
	return service, execution
}

func TestProjectPreparedArchiveReplaysOriginalInputAndCleansDraft(t *testing.T) {
	fixture := &preparedArchiveFixture{payload: "original bytes"}
	service, execution := preparedArchiveExecution(t, fixture)
	if err := service.PrepareSource(context.Background(), execution); err != nil {
		t.Fatal(err)
	}
	fixture.payload = "later source bytes"
	if err := service.PrepareSource(context.Background(), execution); err != nil {
		t.Fatal(err)
	}
	input, err := execution.PreparedArchive.Open(context.Background(), execution.Record.HostPath)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := io.ReadAll(input)
	if err := errors.Join(err, input.Close()); err != nil {
		t.Fatal(err)
	}
	if string(payload) != "original bytes" || fixture.opens != 1 || execution.SourceSize != int64(len(payload)) {
		t.Fatalf("payload=%q opens=%d size=%d", payload, fixture.opens, execution.SourceSize)
	}
	path, directory := execution.PreparedArchive.path, execution.PreparedArchive.directory
	for target, mode := range map[string]os.FileMode{path: 0o600, directory: 0o700} {
		info, err := os.Stat(target)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("private draft mode=%v error=%v", mode, err)
		}
	}
	if err := execution.CloseSource(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("draft cleanup=%v", err)
	}
}

func TestProjectPreparedArchiveRejectsChangedBytesAndMode(t *testing.T) {
	for _, change := range []string{"bytes", "mode"} {
		t.Run(change, func(t *testing.T) {
			fixture := &preparedArchiveFixture{payload: "original"}
			service, execution := preparedArchiveExecution(t, fixture)
			if err := service.PrepareSource(context.Background(), execution); err != nil {
				t.Fatal(err)
			}
			if change == "bytes" {
				testkit.WriteFile(t, execution.PreparedArchive.path, []byte("tampered"), 0o600)
			} else if err := os.Chmod(execution.PreparedArchive.path, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := service.CheckSource(context.Background(), execution); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestProjectPreparedArchiveRejectsProducerCloseFailure(t *testing.T) {
	temporary := testkit.TempDir(t)
	failure := errors.New("archive producer failed")
	fixture := &preparedArchiveFixture{payload: "partial", closeErr: failure}
	service, execution := preparedArchiveExecution(t, fixture)
	t.Setenv("TMPDIR", temporary)
	if err := service.PrepareSource(context.Background(), execution); !errors.Is(err, failure) {
		t.Fatalf("error=%v", err)
	}
	if execution.PreparedArchive != nil {
		t.Fatal("failed producer input retained")
	}
	entries, err := os.ReadDir(temporary)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed archive left temporary entries: %v, error=%v", entries, err)
	}
}
