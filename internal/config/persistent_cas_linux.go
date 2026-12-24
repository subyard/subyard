package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/safefs"
	"golang.org/x/sys/unix"
)

// CompareAndSwapPersistentFile publishes a complete protected settings file
// only when bytes, inode identity and security metadata still match Inspect.
// Replacements preserve ownership, permission bits and the existing access ACL.
// Every traversal and the final rename are relative to pinned directory FDs.
func CompareAndSwapPersistentFile(
	configHome string,
	path string,
	expected PersistentFileSnapshot,
	desired []byte,
) error {
	return compareAndSwapPersistentFileGuarded(configHome, path, expected, desired, func() error {
		return checkLocalSettingsTargetWritable(configHome, path)
	}, nil, false)
}

// CompareAndSwapLocalSettingsFile preserves existing local metadata and
// can create an exactly absent target without replacing a concurrent file.
func CompareAndSwapLocalSettingsFile(configHome, path string, expected PersistentFileSnapshot, desired []byte) error {
	return compareAndSwapPersistentFileGuarded(configHome, path, expected, desired, func() error { return checkLocalSettingsTargetWritable(configHome, path) }, nil, true)
}

// RemovePersistentFileSnapshot retires only the exact assessed protected file.
// It uses the same root flock and pinned no-follow traversal as publication.
func RemovePersistentFileSnapshot(configHome, path string, expected PersistentFileSnapshot) error {
	if !expected.Exists || expected.Identity == (PersistentFileIdentity{}) {
		return ErrPersistentTargetStale
	}
	return removePersistentFile(configHome, path, &expected)
}

// RemovePersistentFile retires a file whose content no longer matters, also an
// unreadable or symlinked one. An absent file is not an error.
func RemovePersistentFile(configHome, path string) error {
	if err := removePersistentFile(configHome, path, nil); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return nil
}

func removePersistentFile(configHome, path string, expected *PersistentFileSnapshot) error {
	parts, err := persistentRelativeParts(configHome, path)
	if err != nil {
		return err
	}
	root, err := unix.Open(filepath.Clean(configHome), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	if err := validatePersistentDirectoryFD(root); err != nil {
		return err
	}
	if err := unix.Flock(root, unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(root, unix.LOCK_UN)
	parent := "."
	if len(parts) > 1 {
		parent = strings.Join(parts[:len(parts)-1], "/")
	}
	fd, err := openPersistentDirectoryAt(root, parent)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if expected != nil {
		current, err := readPersistentSnapshotAt(fd, parts[len(parts)-1])
		if err != nil {
			return err
		}
		if !samePersistentFileSnapshotExact(current, *expected) {
			return ErrPersistentTargetStale
		}
	}
	if err := unix.Unlinkat(fd, parts[len(parts)-1], 0); err != nil {
		return err
	}
	return unix.Fsync(fd)
}

func compareAndSwapPersistentFileGuarded(
	configHome, path string,
	expected PersistentFileSnapshot,
	desired []byte,
	guard func() error,
	fault func(string) error,
	local bool,
) (result error) {
	defer func() {
		var source *SourceError
		if errors.As(result, &source) && source.Path == "" {
			result = sourceContext(path, 0, "", source.Role, result)
		}
	}()
	if expected.Exists && expected.Identity == (PersistentFileIdentity{}) || !expected.Exists && (!local || expected.Identity != (PersistentFileIdentity{}) || len(expected.Content) != 0) {
		return errors.New("protected persistent CAS requires an exact existing snapshot")
	}
	if len(desired) > 8<<20 {
		return errors.New("persistent setting content exceeds its size bound")
	}
	parts, err := persistentRelativeParts(configHome, path)
	if err != nil {
		return err
	}
	root, err := unix.Open(
		filepath.Clean(configHome),
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW,
		0,
	)
	if err != nil {
		return sourceAccessError(configHome, "persistent settings directory", err)
	}
	defer unix.Close(root)
	if err := validatePersistentDirectoryFD(root); err != nil {
		return sourceContext(filepath.Clean(configHome), 0, "", "persistent settings directory", err)
	}
	if err := unix.Flock(root, unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(root, unix.LOCK_UN)
	return compareAndSwapPersistentFileAt(root, filepath.Clean(configHome), parts, expected, desired, guard, fault, local)
}

func compareAndSwapPersistentFileAt(root int, displayRoot string, parts []string, expected PersistentFileSnapshot, desired []byte, guard func() error, fault func(string) error, local bool) error {
	current := root
	defer func() {
		if current != root {
			_ = unix.Close(current)
		}
	}()
	currentPath := displayRoot
	if guard != nil {
		if err := guard(); err != nil {
			return err
		}
	}
	for _, part := range parts[:len(parts)-1] {
		createdParent := false
		next, openErr := unix.Openat(
			current, part,
			unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW,
			0,
		)
		if local && !expected.Exists && errors.Is(openErr, unix.ENOENT) {
			if err := unix.Mkdirat(current, part, 0o700); err == nil {
				createdParent = true
			} else if !errors.Is(err, unix.EEXIST) {
				return err
			}
			if err := unix.Fsync(current); err != nil {
				return err
			}
			next, openErr = unix.Openat(current, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}
		if openErr != nil {
			return sourceAccessError(filepath.Join(currentPath, part), "persistent settings directory", openErr)
		}
		if createdParent {
			if err := unix.Fchmod(next, 0o700); err != nil {
				unix.Close(next)
				return err
			}
			if err := unix.Fsync(next); err != nil {
				unix.Close(next)
				return err
			}
		}
		nextPath := filepath.Join(currentPath, part)
		if err := validatePersistentDirectoryFD(next); err != nil {
			_ = unix.Close(next)
			return sourceContext(nextPath, 0, "", "persistent settings directory", err)
		}
		if current != root {
			_ = unix.Close(current)
		}
		current = next
		currentPath = nextPath
		if createdParent && fault != nil {
			if err := fault("after-parent-create"); err != nil {
				return err
			}
		}
	}
	name := parts[len(parts)-1]
	observed, err := readPersistentSnapshotAt(current, name)
	if err != nil {
		return err
	}
	if !samePersistentFileSnapshotExact(observed, expected) {
		return ErrPersistentTargetStale
	}
	pending := "." + name + ".release-transition.pending"
	mode := uint32(0o600)
	owner := PersistentFileIdentity{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	var acl []byte
	if expected.Exists {
		mode = expected.Identity.Mode & 0o777
		owner = expected.Identity
		acl, err = persistentAccessACLAt(current, name, expected.Identity)
		if err != nil {
			return err
		}
	}
	if err := preparePersistentPendingAt(current, pending, desired, mode, owner, acl); err != nil {
		return err
	}
	if fault != nil {
		if err := fault("after-pending-fsync"); err != nil {
			return err
		}
	}
	observed, err = readPersistentSnapshotAt(current, name)
	if err != nil {
		return err
	}
	if !samePersistentFileSnapshotExact(observed, expected) {
		return ErrPersistentTargetStale
	}
	if expected.Exists {
		currentACL, err := persistentAccessACLAt(current, name, expected.Identity)
		if err != nil {
			return err
		}
		if !bytes.Equal(currentACL, acl) {
			return ErrPersistentTargetStale
		}
	}
	if fault != nil {
		if err := fault("before-publish"); err != nil {
			return err
		}
	}
	if local && !expected.Exists {
		if err := unix.Renameat2(current, pending, current, name, unix.RENAME_NOREPLACE); err != nil {
			if errors.Is(err, unix.EEXIST) {
				return ErrPersistentTargetStale
			}
			return err
		}
	} else if err := unix.Renameat(current, pending, current, name); err != nil {
		return err
	}
	if fault != nil {
		if err := fault("after-publish-before-dir-fsync"); err != nil {
			return err
		}
	}
	return unix.Fsync(current)
}

func persistentRelativeParts(configHome, path string) ([]string, error) {
	if !filepath.IsAbs(configHome) || !filepath.IsAbs(path) {
		return nil, errors.New("persistent setting paths must be absolute")
	}
	root := filepath.Clean(configHome)
	relative, err := filepath.Rel(root, filepath.Clean(path))
	if err != nil || relative == "." || filepath.IsAbs(relative) || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, errors.New("persistent setting path escaped the configuration root")
	}
	parts := strings.Split(relative, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) {
			return nil, errors.New("persistent setting path has an unsafe component")
		}
	}
	return parts, nil
}

func validatePersistentDirectoryFD(fd int) error {
	// Clear group and other write on the operator's own directory; the
	// checks below report every state this repair leaves.
	_ = safefs.RepairFD(fd, "persistent settings directory", 0o022)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	metadata := fmt.Sprintf("observed type=%#o, mode=%04o, uid=%d, links=%d", stat.Mode&unix.S_IFMT, stat.Mode&0777, stat.Uid, stat.Nlink)
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return sourceError("", 0, "", "persistent settings directory", fmt.Sprintf("directory has unsafe type; %s; required type=%#o", metadata, unix.S_IFDIR), nil)
	}
	if stat.Mode&0o022 != 0 {
		return sourceError("", 0, "", "persistent settings directory", "directory is group/world writable; "+metadata+"; required writable mask=0000 (mask=0022)", nil)
	}
	if stat.Uid != uint32(os.Getuid()) {
		return sourceError("", 0, "", "persistent settings directory", fmt.Sprintf("directory is not operator-owned; %s; required uid=%d", metadata, os.Getuid()), nil)
	}
	return nil
}

func readPersistentSnapshotAt(parent int, name string) (PersistentFileSnapshot, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return PersistentFileSnapshot{}, nil
	}
	if err != nil {
		return PersistentFileSnapshot{}, sourceAccessError("", "persistent settings", err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	_ = safefs.RepairMode(file, 0o022)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return PersistentFileSnapshot{}, sourceAccessError("", "persistent settings", err)
	}
	identity := PersistentFileIdentity{
		Device: uint64(stat.Dev), Inode: stat.Ino, Mode: stat.Mode,
		UID: stat.Uid, GID: stat.Gid, Links: uint64(stat.Nlink),
	}
	metadata := fmt.Sprintf("observed type=%#o, mode=%04o, uid=%d, links=%d", identity.Mode&unix.S_IFMT, identity.Mode&0777, identity.UID, identity.Links)
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return PersistentFileSnapshot{}, sourceError("", 0, "", "persistent settings", fmt.Sprintf("target must be a regular non-symlink file; %s; required type=%#o", metadata, unix.S_IFREG), nil)
	}
	if stat.Mode&0o022 != 0 {
		return PersistentFileSnapshot{}, sourceError("", 0, "", "persistent settings", "target is group/world writable; "+metadata+"; required writable mask=0000 (mask=0022)", nil)
	}
	if stat.Uid != uint32(os.Getuid()) {
		return PersistentFileSnapshot{}, sourceError("", 0, "", "persistent settings", fmt.Sprintf("target is not operator-owned; %s; required uid=%d", metadata, os.Getuid()), nil)
	}
	if stat.Nlink != 1 {
		return PersistentFileSnapshot{}, sourceError("", 0, "", "persistent settings", "target has hard links; "+metadata+"; required links=1", nil)
	}
	if stat.Size > 8<<20 {
		return PersistentFileSnapshot{}, sourceError("", 0, "", "persistent settings", fmt.Sprintf("target exceeds its size bound; observed bytes=%d, required maximum=%d", stat.Size, 8<<20), nil)
	}
	content, err := io.ReadAll(io.LimitReader(file, (8<<20)+1))
	if err != nil {
		return PersistentFileSnapshot{}, sourceAccessError("", "persistent settings", err)
	}
	if len(content) > 8<<20 {
		return PersistentFileSnapshot{}, sourceError("", 0, "", "persistent settings", fmt.Sprintf("target exceeds its size bound; observed bytes=%d, required maximum=%d", len(content), 8<<20), nil)
	}
	return PersistentFileSnapshot{
		Exists: true, Content: content, Identity: identity,
	}, nil
}

// Read ACLs through the same pinned parent and bind them to the observed inode.
// Unsupported ACL filesystems are equivalent to an absent access ACL.
func persistentAccessACLAt(parent int, name string, expected PersistentFileIdentity) ([]byte, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	identity := PersistentFileIdentity{Device: uint64(st.Dev), Inode: st.Ino, Mode: st.Mode, UID: st.Uid, GID: st.Gid, Links: uint64(st.Nlink)}
	if identity != expected {
		return nil, ErrPersistentTargetStale
	}
	data := make([]byte, 64<<10)
	n, err := unix.Fgetxattr(fd, "system.posix_acl_access", data)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return data[:n], nil
}

func preparePersistentPendingAt(parent int, name string, desired []byte, mode uint32, owner PersistentFileIdentity, acl []byte) error {
	fd, err := unix.Openat(
		parent, name,
		unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW,
		0o600,
	)
	if errors.Is(err, unix.EEXIST) {
		pending, readErr := readPersistentSnapshotAt(parent, name)
		if readErr != nil {
			return readErr
		}
		// Staging has no authority. Only a validated prefix of the independently
		// reconstructed payload can be an interrupted attempt at this write.
		if !pending.Exists || !bytes.HasPrefix(desired, pending.Content) {
			return ErrPersistentTargetStale
		}
		current, readErr := readPersistentSnapshotAt(parent, name)
		if readErr != nil {
			return readErr
		}
		if !samePersistentFileSnapshotExact(current, pending) {
			return ErrPersistentTargetStale
		}
		if err := unix.Unlinkat(parent, name, 0); err != nil {
			return err
		}
		if err := unix.Fsync(parent); err != nil {
			return err
		}
		// Start over with private permissions and restore metadata from the target,
		// not from an unbound or only partially initialized staging inode.
		fd, err = unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
		if errors.Is(err, unix.EEXIST) {
			return ErrPersistentTargetStale
		}
	}
	if err != nil {
		return err
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = unix.Close(fd)
		}
	}()
	for remaining := desired; len(remaining) > 0; {
		written, writeErr := unix.Write(fd, remaining)
		if writeErr != nil {
			return writeErr
		}
		remaining = remaining[written:]
	}
	// Keep staging private until all bytes are written. Chown can clear mode
	// bits; install the original access policy only after setting ownership.
	if err := unix.Fchown(fd, int(owner.UID), int(owner.GID)); err != nil {
		return err
	}
	if err := unix.Fremovexattr(fd, "system.posix_acl_access"); err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.ENOTSUP) {
		return err
	}
	if len(acl) != 0 {
		if err := unix.Fsetxattr(fd, "system.posix_acl_access", acl, 0); err != nil {
			return err
		}
	} else if err := unix.Fchmod(fd, mode); err != nil {
		return err
	}
	if err := unix.Fsync(fd); err != nil {
		return err
	}
	if err := unix.Close(fd); err != nil {
		return err
	}
	closeOnError = false
	return unix.Fsync(parent)
}

func samePersistentFileSnapshotExact(left, right PersistentFileSnapshot) bool {
	return left.Exists == right.Exists && left.Identity == right.Identity &&
		bytes.Equal(left.Content, right.Content)
}
