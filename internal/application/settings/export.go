package settings

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

// exportSelected edits only the explicitly selected source setting. Local
// overrides, other hosts and runtime state never participate in this export.
func (service *Service) exportSelected(loaded config.Loaded, candidate, hostID string, requests []Request, content []byte) ([]string, error) {
	request := requests[0]
	root := filepath.Join(candidate, "hosts", hostID)
	switch request.Scope {
	case config.ScopeShared:
		root = filepath.Join(candidate, "shared")
	case config.ScopeYard:
		root = filepath.Join(root, "yards", loaded.Context.YardName)
	}
	path := filepath.Join(root, "config.env")
	var paths []string
	if request.Action == "set" || request.Action == "unset" {
		snapshot, err := ReadTarget(path)
		if err != nil {
			return nil, err
		}
		content, err = service.editGitScalars(path, snapshot.Content, requests)
		if err != nil || bytes.Equal(content, snapshot.Content) {
			return nil, err
		}
	} else {
		local, err := service.FilePath(loaded, request)
		if err != nil {
			return nil, err
		}
		var localRoot string
		switch request.Scope {
		case config.ScopeShared:
			localRoot = filepath.Join(loaded.Context.Paths.ConfigHome, "overrides", "shared")
		case config.ScopeHost:
			localRoot = filepath.Join(loaded.Context.Paths.ConfigHome, "overrides", "host")
		case config.ScopeYard:
			localRoot = filepath.Join(loaded.Context.Paths.ConfigHome, "yards", loaded.Context.YardName, "overrides")
		}
		relative, err := filepath.Rel(localRoot, local)
		if err != nil {
			return nil, err
		}
		path = filepath.Join(root, "overrides", relative)
		// A named source yard needs a definition, even when its only selected
		// change is a file setting. Preserve it as an empty registration.
		if request.Scope == config.ScopeYard && loaded.Context.YardName != "default" {
			definition := filepath.Join(root, "config.env")
			if _, err := os.Lstat(definition); errors.Is(err, os.ErrNotExist) {
				if err := writeExportedFile(definition, nil, 0o600); err != nil {
					return nil, err
				}
				paths = append(paths, definition)
			} else if err != nil {
				return nil, err
			}
		}
	}
	if err := writeExportedFile(path, content, 0o600); err != nil {
		return nil, err
	}
	paths = append(paths, path)
	for index, path := range paths {
		relative, err := filepath.Rel(candidate, path)
		if err != nil {
			return nil, err
		}
		paths[index] = filepath.ToSlash(relative)
	}
	return paths, nil
}

func (service *Service) editGitScalars(path string, content []byte, requests []Request) ([]byte, error) {
	return service.Catalog.EditPersistentAssignmentsContent(path, content, Assignments(requests))
}

// Call only after validating the isolated source candidate. External source
// publication remains owned by the prepared Git operation and its fresh consent.
func sanitizeLegacySSH(candidate, hostID string, catalogs ...config.Catalog) ([]string, error) {
	settings := config.Catalog{}
	if len(catalogs) > 0 {
		settings = catalogs[0]
	}
	if !domain.SafeName(hostID) {
		return nil, errors.New("legacy SSH source cleanup requires a safe owner identity")
	}
	host := filepath.Join(candidate, "hosts", hostID)
	paths := []string{filepath.Join(host, "config.env")}
	yards, err := os.ReadDir(filepath.Join(host, "yards"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, yard := range yards {
		if !yard.IsDir() || !domain.SafeName(yard.Name()) {
			return nil, errors.New("legacy SSH source cleanup requires safe yard definitions")
		}
		paths = append(paths, filepath.Join(host, "yards", yard.Name(), "config.env"))
	}
	changed := []string{}
	for _, path := range paths {
		before, err := ReadTarget(path)
		if err != nil {
			return nil, err
		}
		if !before.Exists {
			continue
		}
		content, err := settings.EditPersistentAssignmentContent(path, before.Content, "SSH_PORT", nil)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(content, before.Content) {
			continue
		}
		// Keep the definition, even when SSH_PORT was its only record.
		if err := writeExportedFile(path, content, os.FileMode(before.Identity.Mode&0o777)); err != nil {
			return nil, err
		}
		relative, err := filepath.Rel(candidate, path)
		if err != nil {
			return nil, err
		}
		changed = append(changed, filepath.ToSlash(relative))
	}
	return changed, nil
}

// writeExportedFile replaces a user file in the export checkout. A final
// symlink is kept and its target is written; the target's directory must exist.
// A regular target the caller may not write and a directory fail with the open
// error, as before. A special file is never opened; the publisher refuses it.
func writeExportedFile(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	resolved, err := safefs.ResolveFile(path)
	if err == nil {
		err = probeExportTarget(resolved)
	}
	if pathErr, ok := err.(*os.PathError); ok {
		err = &os.PathError{Op: "open", Path: path, Err: pathErr.Err}
	}
	if err != nil {
		return err
	}
	return safefs.WriteFile(resolved, content, safefs.Options{Mode: mode, ExactMode: true})
}

func probeExportTarget(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		return &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
	case !info.Mode().IsRegular():
		return nil
	}
	probe, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	return probe.Close()
}
