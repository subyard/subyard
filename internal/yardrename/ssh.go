package yardrename

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/domain"
)

// The SSH client config follows the yard in additive form: the Include of the
// new snippet is prepended before the commit point, where ssh ignores it until
// the snippet exists; after the commit the snippet moves and the old Include
// goes. Edits take the lock and the replace-by-rename of ssh_config_prepend_once,
// which reads a symlinked config through its link and replaces the link.

const sshConfigLockName = ".subyard-config.lock"

func sshConfigPath(operatorHome string) string {
	return filepath.Join(operatorHome, ".ssh", "config")
}

func sshIncludeLine(yard string) string { return "Include " + domain.YardSSHSnippetName(yard) }

// inspectSSHConfig reports whether the config includes the old snippet and
// every reason the rename could not edit it.
func inspectSSHConfig(operatorHome, old, renamed string) (bool, []error) {
	path := sshConfigPath(operatorHome)
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, linkErr := os.Lstat(path); linkErr == nil {
			return false, []error{fmt.Errorf("%s is a dangling symlink; repair or remove it first", path)}
		}
		return false, nil
	}
	if err != nil {
		return false, []error{fmt.Errorf("read %s: %w", path, err)}
	}
	var refusals []error
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		refusals = append(refusals, fmt.Errorf("%s is not a regular file", path))
	}
	if info, err := os.Lstat(filepath.Join(filepath.Dir(path), sshConfigLockName)); err == nil && !info.Mode().IsRegular() {
		refusals = append(refusals, fmt.Errorf("%s is not a regular file", filepath.Join(filepath.Dir(path), sshConfigLockName)))
	}
	lines := sshConfigLines(content)
	if hasLine(lines, sshIncludeLine(renamed)) {
		refusals = append(refusals, fmt.Errorf("yard name %s is already used by %s in %s", renamed, sshIncludeLine(renamed), path))
	}
	return hasLine(lines, sshIncludeLine(old)), refusals
}

func sshConfigLines(content []byte) []string {
	return strings.SplitAfter(string(content), "\n")
}

func hasLine(lines []string, line string) bool {
	for _, current := range lines {
		if strings.TrimRight(current, "\n") == line {
			return true
		}
	}
	return false
}

// editSSHConfig rewrites the config under its lock. An absent config has
// nothing to edit; edit reports false when the config is already done.
func (engine Engine) editSSHConfig(operatorHome, point string, edit func([]string) ([]string, bool)) error {
	path := sshConfigPath(operatorHome)
	directory := filepath.Dir(path)
	if _, err := os.Stat(directory); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(directory, sshConfigLockName), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	lines, changed := edit(sshConfigLines(content))
	if !changed {
		return nil
	}
	if err := engine.hit(point); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".subyard-ssh-config.")
	if err != nil {
		return err
	}
	name := temporary.Name()
	defer os.Remove(name)
	_, writeErr := temporary.WriteString(strings.Join(lines, ""))
	if err := errors.Join(writeErr, temporary.Chmod(0o600), temporary.Sync(), temporary.Close()); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDirectory(directory)
}

// addSSHInclude prepends the new Include once, before the commit point.
func (engine Engine) addSSHInclude(plan Plan) error {
	line := sshIncludeLine(plan.New)
	return engine.editSSHConfig(plan.OperatorHome, "ssh-include-add", func(lines []string) ([]string, bool) {
		if hasLine(lines, line) || !hasLine(lines, sshIncludeLine(plan.Old)) {
			return lines, false
		}
		return append([]string{line + "\n"}, lines...), true
	})
}

// removeSSHInclude drops every exact copy of the yard's Include line.
func (engine Engine) removeSSHInclude(operatorHome, yard, point string) error {
	line := sshIncludeLine(yard)
	return engine.editSSHConfig(operatorHome, point, func(lines []string) ([]string, bool) {
		kept := lines[:0:0]
		for _, current := range lines {
			if strings.TrimRight(current, "\n") != line {
				kept = append(kept, current)
			}
		}
		return kept, len(kept) != len(lines)
	})
}

// moveSSHSnippet renames the snippet file after the commit point; an absent
// old snippet is done, and a new one already present wins.
func (engine Engine) moveSSHSnippet(plan Plan) error {
	oldPath := domain.NameArtifacts(plan.OperatorHome, plan.DataHome, plan.Old).SSHSnippet
	newPath := domain.NameArtifacts(plan.OperatorHome, plan.DataHome, plan.New).SSHSnippet
	if _, err := os.Lstat(oldPath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := engine.hit("ssh-snippet"); err != nil {
		return err
	}
	if _, err := os.Lstat(newPath); err == nil {
		if err := os.Remove(oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if err := unix.Renameat2(unix.AT_FDCWD, oldPath, unix.AT_FDCWD, newPath, unix.RENAME_NOREPLACE); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectory(filepath.Dir(newPath))
}
