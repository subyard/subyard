package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/shellquote"
)

func ValidateTree(root string) error {
	repairTree(root)
	return domain.CollectRefusals(InspectTree(root)...)
}

// repairTree clears group and other write on the operator's own
// config entries before the permission predicate runs. Secrets keep their
// refusal: a writable secret may already have been replaced. Every state the
// repair leaves is reported by InspectTree.
func repairTree(root string) {
	if safefs.RepairPath(root, 0o022) != nil {
		return
	}
	for _, relative := range []string{"config.env", "overrides", "yards", "generated"} {
		_ = filepath.WalkDir(filepath.Join(root, relative), func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if err := safefs.RepairPath(path, 0o022); err != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		})
	}
}

// PermissionError is a refused managed config path. Only a group- or
// world-writable path the operator owns has the exact repair chmod go-w.
type PermissionError struct {
	Path      string
	cause     error
	writeable bool
}

func (err *PermissionError) Error() string { return err.cause.Error() }

func (err *PermissionError) Repair() string {
	if err.writeable {
		return "chmod go-w -- " + shellquote.Word(err.Path)
	}
	return ""
}

// ReadError is a managed config path that could not be read; no mode
// repair applies to it.
type ReadError struct {
	Path  string
	cause error
}

func (err *ReadError) Error() string { return err.cause.Error() }

func (err *ReadError) Unwrap() error { return err.cause }

// InspectTree applies the config status/apply permission
// predicate and keeps every independent refusal instead of the first one.
func InspectTree(root string) []error {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []error{err}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return []error{errors.New("config root must be a real directory")}
	}
	uid := uint32(os.Getuid())
	var findings []error
	check := func(path string, info os.FileInfo, directory bool) {
		if err := validateOwnerMode(path, info, directory, uid); err != nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			kind := directory && info.IsDir() || !directory && info.Mode().IsRegular() && ok && stat.Nlink == 1
			findings = append(findings, &PermissionError{path, err, ok && stat.Uid == uid && kind && info.Mode().Perm()&0o022 != 0})
		}
	}
	check(root, info, true)
	for _, relative := range []string{"config.env", "overrides", "yards", "secrets", "generated"} {
		_ = filepath.WalkDir(filepath.Join(root, relative), func(path string, entry os.DirEntry, walkErr error) error {
			if errors.Is(walkErr, os.ErrNotExist) {
				return filepath.SkipDir
			}
			info, err := os.Lstat(path)
			if walkErr != nil || err != nil {
				findings = append(findings, &ReadError{path, domain.CollectRefusals(walkErr, err)})
				return nil
			}
			check(path, info, entry.IsDir())
			return nil
		})
	}
	return findings
}

func validateOwnerMode(path string, info os.FileInfo, directory bool, uid uint32) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uid {
		return fmt.Errorf("config path is not operator-owned: %s", path)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("config path is a symlink: %s", path)
	}
	if directory {
		if !info.IsDir() {
			return fmt.Errorf("config path is not a directory: %s", path)
		}
		if info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("config directory is group/world writable: %s", path)
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("config path is not a regular file: %s", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("config file is group/world writable: %s", path)
	}
	return nil
}

func LegacyInputs(loaded config.Loaded) ([]string, error) {
	return LegacyInputsAt(loaded.Context.Paths.ConfigHome, loaded.Context.Paths.DataHome)
}

// LegacyInputsAt lists legacy inputs relative to configHome; it needs
// no loaded yard configuration.
func LegacyInputsAt(configHome, dataHome string) ([]string, error) {
	var result []string
	legacyRoot := filepath.Join(configHome, "secrets", "legacy")
	if err := filepath.WalkDir(legacyRoot, func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			relative, _ := filepath.Rel(configHome, path)
			result = append(result, relative)
		}
		return nil
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	flat, _ := filepath.Glob(filepath.Join(configHome, "yards", "*.env"))
	for _, path := range flat {
		relative, _ := filepath.Rel(configHome, path)
		result = append(result, relative)
	}
	if info, err := os.Lstat(filepath.Join(dataHome, "operator-overlay")); err == nil && info.IsDir() {
		result = append(result, "legacy-data:operator-overlay (ignored)")
	}
	sort.Strings(result)
	return result, nil
}
