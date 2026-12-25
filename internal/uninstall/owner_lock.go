package uninstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ownerFiles keeps this process's held barriers: the exclusive writer hold and
// any number of shared observation holds, each its own open file description.
var ownerFiles = struct {
	sync.Mutex
	files  map[string]*os.File
	shared map[string][]*os.File
}{files: map[string]*os.File{}, shared: map[string][]*os.File{}}

// BorrowOwnerLock transfers the already-held exclusive open file description to
// a native delegated installer/candidate. It survives parent death without a
// new inode. A shared observation hold is never lent as a mutation barrier.
func BorrowOwnerLock(dataHome string) (*os.File, error) {
	ownerFiles.Lock()
	defer ownerFiles.Unlock()
	return duplicateOwnerFile(ownerFiles.files[OwnerLockPath(dataHome)])
}

// BorrowOwnerBarrier lends the exclusive hold or, without one, a shared
// observation hold to a release child. The child reads the inherited mode from
// the descriptor itself, so no marker can disagree with the held lock.
func BorrowOwnerBarrier(dataHome string) (*os.File, error) {
	ownerFiles.Lock()
	defer ownerFiles.Unlock()
	path := OwnerLockPath(dataHome)
	if file := ownerFiles.files[path]; file != nil {
		return duplicateOwnerFile(file)
	}
	held := ownerFiles.shared[path]
	if len(held) == 0 {
		return nil, nil
	}
	return duplicateOwnerFile(held[len(held)-1])
}

// inheritedFlockShared reads the flock mode an open file description holds
// from /proc/self/fdinfo: READ is a shared hold and WRITE an exclusive one.
func inheritedFlockShared(file *os.File) (bool, error) {
	body, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(int(file.Fd())))
	if err != nil {
		return false, err
	}
	var modes []string
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 5 && fields[0] == "lock:" && fields[2] == "FLOCK" {
			modes = append(modes, fields[4])
		}
	}
	switch {
	case len(modes) == 1 && modes[0] == "READ":
		return true, nil
	case len(modes) == 1 && modes[0] == "WRITE":
		return false, nil
	}
	return false, fmt.Errorf("inherited owner barrier holds no single known lock (observed %q): %w", modes, syscall.EWOULDBLOCK)
}

func duplicateOwnerFile(file *os.File) (*os.File, error) {
	if file == nil {
		return nil, nil
	}
	fd, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), file.Name()), nil
}

// OwnerLock is stable account coordination state outside installation removal
// roots. Never unlink it: an already-waiting setup must keep the same inode.
func OwnerLock(ctx context.Context, dataHome string, expected *Tree) (Tree, func(), error) {
	return ownerLock(ctx, dataHome, expected, true, false)
}

// TryOwnerLock attempts the owner barrier once and returns EWOULDBLOCK on contention.
func TryOwnerLock(ctx context.Context, dataHome string) (Tree, func(), error) {
	return ownerLock(ctx, dataHome, nil, false, false)
}

// TryOwnerSharedLock attempts a read-only observation hold once. Observers
// share the barrier with each other; it returns EWOULDBLOCK only while a writer
// holds it, and a writer waits until every observation hold is released.
func TryOwnerSharedLock(ctx context.Context, dataHome string) (Tree, func(), error) {
	return ownerLock(ctx, dataHome, nil, false, true)
}

// OwnerSharedLock waits until ctx ends for an observation hold: it shares the
// barrier with other observations and waits out a writer.
func OwnerSharedLock(ctx context.Context, dataHome string) (Tree, func(), error) {
	return ownerLock(ctx, dataHome, nil, true, true)
}

type ownerLockNoticeKey struct{}

// ownerLockNoticeDelay keeps the ordinary short waits between commands silent.
const ownerLockNoticeDelay = time.Second

// WithOwnerLockNotice makes the first lock call that has to wait for another
// holder call notice. A nested command keeps the notice of its caller.
func WithOwnerLockNotice(ctx context.Context, notice func()) context.Context {
	if ctx.Value(ownerLockNoticeKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, ownerLockNoticeKey{}, notice)
}

// OwnerLockRootEnvironment relocates owner coordination for test runs only.
// Every release coordinates under /tmp; a run root removes its own copies.
const OwnerLockRootEnvironment = "SUBYARD_OWNER_LOCK_ROOT"

func ownerLockRoot() string {
	if root := os.Getenv(OwnerLockRootEnvironment); root != "" {
		return root
	}
	return "/tmp"
}

// ownerLockDirectory refuses a test binary that would create coordination
// files in the shared /tmp namespace, where nothing removes them.
func ownerLockDirectory() (string, error) {
	root := os.Getenv(OwnerLockRootEnvironment)
	switch {
	case root == "" && testing.Testing():
		return "", errors.New("owner coordination in a test binary needs a private root: run the package through testkit.RunWithOwnerLockRoot")
	case root != "" && (!filepath.IsAbs(root) || filepath.Clean(root) != root):
		return "", fmt.Errorf("%s must be a clean absolute path", OwnerLockRootEnvironment)
	}
	return ownerLockParent(), nil
}

func ownerLockParent() string {
	return filepath.Join(ownerLockRoot(), "subyard-owner-locks-"+strconv.Itoa(os.Getuid()))
}

func ownerLock(ctx context.Context, dataHome string, expected *Tree, wait, shared bool) (Tree, func(), error) {
	uid := uint32(os.Getuid())
	directory, err := ownerLockDirectory()
	if err != nil {
		return Tree{}, nil, err
	}
	if err := privateDirectory(directory); err != nil {
		return Tree{}, nil, err
	}
	path := OwnerLockPath(dataHome)
	if expected != nil {
		if expected.Path != path {
			return Tree{}, nil, errors.New("saved owner lock belongs to another installation")
		}
		if err := CheckOwnerLockIdentity(*expected); err != nil {
			return Tree{}, nil, err
		}
	}
	parent, err := openParent(directory)
	if err != nil {
		return Tree{}, nil, err
	}
	defer parent.Close()
	name := filepath.Base(path)
	var file *os.File
	inherited := os.Getenv("SUBYARD_OWNER_LOCK_FD")
	if inherited != "" {
		fd, parseErr := strconv.Atoi(inherited)
		if parseErr != nil || fd < 3 {
			return Tree{}, nil, errors.New("invalid inherited owner barrier descriptor")
		}
		duplicate, dupErr := syscall.Dup(fd)
		if dupErr != nil {
			return Tree{}, nil, dupErr
		}
		syscall.CloseOnExec(duplicate)
		file = os.NewFile(uintptr(duplicate), path)
		current, statErr := parent.Lstat(name)
		inheritedInfo, infoErr := file.Stat()
		if cause := errors.Join(statErr, infoErr); cause != nil {
			file.Close()
			return Tree{}, nil, config.OwnerMetadataError(path, "inherited owner barrier", config.MetadataAccessReason(cause), "", cause)
		}
		if !os.SameFile(current, inheritedInfo) {
			file.Close()
			return Tree{}, nil, config.OwnerMetadataError(path, "inherited owner barrier", "belongs to another installation (inode identity differs)", "", nil)
		}
	} else {
		file, err = parent.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
		if err == nil {
			err = file.Chmod(0600)
		} else if errors.Is(err, os.ErrExist) {
			file, err = parent.OpenFile(name, os.O_RDWR|syscall.O_NOFOLLOW, 0)
		}
	}
	if err != nil {
		if file != nil {
			file.Close()
		}
		return Tree{}, nil, err
	}
	_ = safefs.RepairMode(file, 0o077)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return Tree{}, nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || stat.Uid != uid || stat.Nlink != 1 {
		file.Close()
		return Tree{}, nil, config.OwnerMetadataError(path, "owner mutation lock", "must be an operator-owned private real file; "+ownerLockFacts(info), fmt.Sprintf("required type=regular, no group or other access, uid=%d, links=1", uid), nil)
	}
	// flock converts the mode of an open file description in place, and a failed
	// conversion drops the lock it held. Keep an inherited hold's actual mode: an
	// exclusive hold also admits observers, and a shared one admits no writer.
	// A descriptor whose mode cannot be read is refused rather than locked.
	if inherited != "" {
		inheritedShared, modeErr := inheritedFlockShared(file)
		if modeErr != nil {
			file.Close()
			return Tree{}, nil, modeErr
		}
		if inheritedShared && !shared {
			file.Close()
			return Tree{}, nil, fmt.Errorf("inherited owner barrier is a read-only observation hold and admits no writer: %w", syscall.EWOULDBLOCK)
		}
		shared = inheritedShared
	}
	mode := syscall.LOCK_EX
	if shared {
		mode = syscall.LOCK_SH
	}
	notice, _ := ctx.Value(ownerLockNoticeKey{}).(func())
	started := time.Now()
	for {
		err = syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			file.Close()
			return Tree{}, nil, err
		}
		if !wait {
			file.Close()
			return Tree{}, nil, syscall.EWOULDBLOCK
		}
		if notice != nil && time.Since(started) >= ownerLockNoticeDelay {
			notice()
			notice = nil
		}
		select {
		case <-ctx.Done():
			file.Close()
			return Tree{}, nil, fmt.Errorf("waiting for owner mutation lock: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	binding, err := Capture(path)
	if err == nil {
		current, statErr := parent.Lstat(name)
		if statErr != nil {
			err = config.OwnerMetadataError(path, "owner coordination lock", "changed while acquiring its barrier: "+config.MetadataAccessReason(statErr), "", statErr)
		} else if !os.SameFile(info, current) {
			err = config.OwnerMetadataError(path, "owner coordination lock", "changed while acquiring its barrier (inode identity differs)", "", nil)
		}
	}
	if err == nil && expected != nil {
		err = CheckOwnerLockIdentity(*expected)
	}
	if err != nil {
		file.Close()
		return Tree{}, nil, err
	}
	ownerFiles.Lock()
	if shared {
		ownerFiles.shared[path] = append(ownerFiles.shared[path], file)
		ownerFiles.Unlock()
		return binding, func() {
			ownerFiles.Lock()
			held := slices.DeleteFunc(ownerFiles.shared[path], func(candidate *os.File) bool { return candidate == file })
			if len(held) == 0 {
				delete(ownerFiles.shared, path)
			} else {
				ownerFiles.shared[path] = held
			}
			ownerFiles.Unlock()
			file.Close()
		}, nil
	}
	previous := ownerFiles.files[path]
	ownerFiles.files[path] = file
	ownerFiles.Unlock()
	// Work started under the lock keeps it until its processes are gone.
	releaseWork := childwork.Hold(file)
	return binding, func() {
		releaseWork()
		ownerFiles.Lock()
		if ownerFiles.files[path] == file {
			if previous != nil {
				ownerFiles.files[path] = previous
			} else {
				delete(ownerFiles.files, path)
			}
		}
		ownerFiles.Unlock()
		// SCM_RIGHTS/Dup borrowers share this open file description. Explicit
		// LOCK_UN would release their barrier while accepted work still owns it.
		file.Close()
	}, nil
}

// OwnerLockPath names shared coordination without creating it.
func OwnerLockPath(dataHome string) string {
	digest := sha256.Sum256([]byte(filepath.Clean(dataHome)))
	return filepath.Join(ownerLockParent(), hex.EncodeToString(digest[:])+".lock")
}

func ReadOwnerEpoch(dataHome string) (uint64, error) {
	path := OwnerEpochPath(dataHome)
	if err := safePath(path); err != nil {
		return 0, err
	}
	_ = safefs.RepairPath(path, 0o077)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || stat.Uid != uint32(os.Getuid()) {
		return 0, config.OwnerMetadataError(path, "owner coordination epoch", fmt.Sprintf("unsafe owner coordination epoch; %s; required type=regular, no group or other access, uid=%d", config.FileMetadata(info), os.Getuid()), "", nil)
	}
	parent, err := openParent(filepath.Dir(path))
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	file, err := parent.OpenFile(filepath.Base(path), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, 32))
	if err != nil {
		return 0, err
	}
	epoch, err := strconv.ParseUint(strings.TrimSuffix(string(body), "\n"), 10, 64)
	if err != nil || string(body) != strconv.FormatUint(epoch, 10)+"\n" {
		return 0, config.OwnerMetadataError(path, "owner coordination epoch", "invalid owner coordination epoch (expected canonical unsigned integer and newline)", "", err)
	}
	return epoch, nil
}

// OwnerEpochPath is nonsecret coordination alongside the stable lock. Atomic
// epoch publication never renames the live lock inode used by queued processes.
func OwnerEpochPath(dataHome string) string { return OwnerLockPath(dataHome) + ".epoch" }

// HasOwnerInstallation admits read/session writers only to a still-established
// install after a completed uninstall epoch. Explicit setup can establish fresh
// ownership; observing a retained foreign directory cannot do so.
func HasOwnerInstallation(dataHome string) bool {
	if _, err := ReadInstallation(dataHome, uint32(os.Getuid())); err == nil {
		return true
	}
	records, err := ReadHostPaths(Installation{DataHome: dataHome, OperatorUID: uint32(os.Getuid())})
	return err == nil && len(records) > 0
}

// AdvanceOwnerEpoch is called with the stable lock held and the before/after
// intent durably saved in recovery. A partial private publication can resume,
// while readers observe only the old or complete new epoch.
func AdvanceOwnerEpoch(dataHome string, before, after uint64) error {
	if after != before+1 || after == 0 {
		return errors.New("invalid owner epoch advancement")
	}
	current, err := ReadOwnerEpoch(dataHome)
	if err != nil {
		return err
	}
	if current == after {
		return nil
	}
	if current != before {
		return fmt.Errorf("owner installation epoch changed outside the approved cleanup; observed epoch=%d, required epoch=%d", current, before)
	}
	return classify("advance-epoch", publishEpoch(OwnerEpochPath(dataHome), before, after, uint32(os.Getuid())))
}

func CheckOwnerLockIdentity(expected Tree) error {
	current, err := Capture(expected.Path)
	if err != nil {
		return err
	}
	if len(current.Entries) != 1 || len(expected.Entries) != 1 {
		return config.OwnerMetadataError(expected.Path, "owner coordination lock", "identity is missing", fmt.Sprintf("stored entries=%d, current entries=%d; required entries=1", len(expected.Entries), len(current.Entries)), nil)
	}
	old, fresh := expected.Entries[0], current.Entries[0]
	old.Size, fresh.Size = 0, 0
	old.Modified, fresh.Modified = 0, 0
	old.Changed, fresh.Changed = 0, 0
	if old != fresh {
		return config.OwnerMetadataError(expected.Path, "owner coordination lock", "inode or permissions changed", entryIdentityFacts(old, fresh), nil)
	}
	return nil
}

// Admit checks the originally prepared generation after acquiring the stable
// owner barrier. A protected pending store blocks new writers even before its
// first plan is fully published; only that original recovery may continue.
func Admit(home string, generation []Tree, epoch uint64, recovery, established bool) error {
	current, err := ReadOwnerEpoch(home)
	if err != nil {
		return err
	}
	if current != epoch {
		return fmt.Errorf("%w: owner installation epoch changed while waiting for mutation lock; observed epoch=%d, required epoch=%d", domain.ErrPlanStale, current, epoch)
	}
	if !recovery {
		if _, err := os.Lstat(home + ".uninstall"); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("full uninstall recovery is pending at %s; retain and resume its original saved plan before setup or writes", home+".uninstall")
		}
	}
	// Legacy installations predate ownership records; a completed uninstall is
	// identified by its epoch, after which reads need newly established ownership.
	if established && epoch > 0 && !HasOwnerInstallation(home) {
		return errors.New("installation has been fully removed; no state was written")
	}
	return CheckGeneration(generation)
}

func ownerLockFacts(info os.FileInfo) string {
	links := "unavailable"
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		links = fmt.Sprintf("%d", stat.Nlink)
	}
	return config.FileMetadata(info) + ", links=" + links
}
