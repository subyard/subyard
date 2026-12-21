package projects

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// A PreparedArchive owns a private controller draft, never a target workspace.
// Replaying this artifact binds sync to the bytes inspected before confirmation.
type PreparedArchive struct {
	directory string
	path      string
	source    string
	digest    string
	size      int64
}

func (archive *PreparedArchive) Open(ctx context.Context, source string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source != archive.source {
		return nil, fmt.Errorf("%w: project archive source changed", domain.ErrPlanStale)
	}
	root, err := os.Lstat(archive.directory)
	if err != nil || !root.IsDir() || root.Mode().Perm() != 0o700 {
		return nil, fmt.Errorf("%w: prepared archive private root changed", domain.ErrPlanStale)
	}
	info, err := os.Lstat(archive.path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("%w: prepared project archive permissions or identity changed", domain.ErrPlanStale)
	}
	file, err := os.Open(archive.path)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil || size != archive.size || hex.EncodeToString(hash.Sum(nil)) != archive.digest {
		_ = file.Close()
		return nil, fmt.Errorf("%w: prepared project archive changed", domain.ErrPlanStale)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// PrepareSource binds the project source: sync retains a private archive and
// clone resolves the revision. A bound source is checked again.
func (service Service) PrepareSource(ctx context.Context, execution *Execution) error {
	if execution == nil {
		return nil
	}
	switch execution.Record.Mode {
	case domain.ProjectSync:
		if execution.PreparedArchive != nil {
			return service.CheckSource(ctx, execution)
		}
		input, err := service.Archiver().Open(ctx, execution.Record.HostPath)
		if err != nil {
			return fmt.Errorf("prepare project archive: %w", err)
		}
		directory, err := os.MkdirTemp("", "subyard-project-plan-")
		if err != nil {
			return errors.Join(err, input.Close())
		}
		archive := &PreparedArchive{directory: directory, path: filepath.Join(directory, "source.tar"), source: execution.Record.HostPath}
		cleanup := func() { _ = os.Remove(archive.path); _ = os.Remove(directory) }
		if err := os.Chmod(directory, 0o700); err != nil {
			cleanup()
			return errors.Join(err, input.Close())
		}
		file, err := os.OpenFile(archive.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			cleanup()
			return errors.Join(err, input.Close())
		}
		if err := file.Chmod(0o600); err != nil {
			cleanup()
			return errors.Join(err, file.Close(), input.Close())
		}
		hash := sha256.New()
		archive.size, err = io.Copy(io.MultiWriter(file, hash), input)
		err = errors.Join(err, input.Close(), file.Close())
		if err != nil {
			cleanup()
			return fmt.Errorf("retain prepared project archive: %w", err)
		}
		archive.digest = hex.EncodeToString(hash.Sum(nil))
		execution.PreparedArchive = archive
		execution.sourceDigest, execution.SourceSize = archive.digest, archive.size
	case domain.ProjectGit:
		if execution.CloneRevision != "" || execution.CloneUnborn {
			return service.CheckSource(ctx, execution)
		}
		result, err := service.Data().Execute(ctx, execution.Loaded.Context, ports.InstanceExecRequest{
			Command:     []string{"git", "ls-remote", "--", execution.Record.HostPath, "HEAD"},
			Environment: map[string]string{"HOME": "/home/" + execution.Loaded.Context.DevUser},
			User:        uint32(execution.Loaded.Context.DevUID), Group: uint32(execution.Loaded.Context.DevUID),
		})
		if err != nil || result.ExitCode != 0 {
			return fmt.Errorf("inspect clone source revision: %w", errors.Join(err, errors.New("git source probe failed")))
		}
		fields := strings.Fields(string(result.Stdout))
		if len(result.Stdout) == 0 {
			if err := application.CheckEmptyCloneSource(ctx, service.Data(), execution.Loaded.Context, execution.Record.HostPath); err != nil {
				return fmt.Errorf("inspect empty clone source: %w", err)
			}
			execution.CloneUnborn = true
			execution.sourceIdentity = execution.Record.HostPath
			return nil
		}
		if len(fields) != 2 || fields[1] != "HEAD" || !projectGitRevision(fields[0]) {
			return errors.New("clone source did not return one valid HEAD revision")
		}
		execution.CloneRevision = fields[0]
		execution.sourceIdentity = execution.Record.HostPath
	}
	return nil
}

func projectGitRevision(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			if char < 'a' || char > 'f' {
				return false
			}
		}
	}
	return true
}

// CheckSource refuses a prepared source that changed.
func (service Service) CheckSource(ctx context.Context, execution *Execution) error {
	if execution == nil {
		return nil
	}
	if execution.ControllerExport != nil {
		if err := execution.ControllerExport.Check(); err != nil {
			return err
		}
	}
	if execution.bindSourceBefore != nil {
		current, err := os.Lstat(execution.Record.HostPath)
		if err != nil || !current.IsDir() || !os.SameFile(execution.bindSourceBefore, current) {
			return fmt.Errorf("%w: prepared bind source identity changed", domain.ErrPlanStale)
		}
	}
	if (execution.CloneRevision != "" || execution.CloneUnborn) && execution.Record.HostPath != execution.sourceIdentity {
		return fmt.Errorf("%w: prepared clone source changed", domain.ErrPlanStale)
	}
	if execution.CloneUnborn {
		if err := application.CheckEmptyCloneSource(ctx, service.Data(), execution.Loaded.Context, execution.Record.HostPath); err != nil {
			return err
		}
	}
	if execution.PreparedArchive == nil {
		return nil
	}
	file, err := execution.PreparedArchive.Open(ctx, execution.Record.HostPath)
	if err != nil {
		return err
	}
	return file.Close()
}

// CloseSource removes the retained archive.
func (execution *Execution) CloseSource() error {
	if execution == nil || execution.PreparedArchive == nil {
		return nil
	}
	archive := execution.PreparedArchive
	execution.PreparedArchive = nil
	fileErr := os.Remove(archive.path)
	if errors.Is(fileErr, os.ErrNotExist) {
		fileErr = nil
	}
	dirErr := os.Remove(archive.directory)
	if errors.Is(dirErr, os.ErrNotExist) {
		dirErr = nil
	}
	return errors.Join(fileErr, dirErr)
}
