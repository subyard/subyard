package uninstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/testkit"
)

// probeOwnerLock tries mode on a separate open file description, as another
// process would, and releases it at once.
func probeOwnerLock(t *testing.T, home string, mode int) error {
	t.Helper()
	file, err := os.OpenFile(OwnerLockPath(home), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	return syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
}

func TestOwnerObservationsShareTheBarrierAndWritersExcludeThem(t *testing.T) {
	home := filepath.Join(testkit.TempDir(t), "data")
	ctx := context.Background()
	var releases []func()
	for range 3 {
		_, release, err := TryOwnerSharedLock(ctx, home)
		if err != nil {
			t.Fatalf("parallel observation refused without a writer: %v", err)
		}
		releases = append(releases, release)
	}
	if _, release, err := TryOwnerLock(ctx, home); !errors.Is(err, syscall.EWOULDBLOCK) {
		if release != nil {
			release()
		}
		t.Fatalf("writer entered while observations held the barrier: %v", err)
	}
	if borrowed, err := BorrowOwnerLock(home); borrowed != nil || err != nil {
		t.Fatalf("an observation hold was lent as a mutation barrier: %v", err)
	}
	// Releasing out of order keeps the remaining holds lendable to children.
	releases[0]()
	borrowed, err := BorrowOwnerBarrier(home)
	if err != nil || borrowed == nil {
		t.Fatalf("observation hold was not lent: %v", err)
	}
	if shared, err := inheritedFlockShared(borrowed); err != nil || !shared {
		t.Fatalf("lent observation hold is not shared: shared=%v err=%v", shared, err)
	}
	borrowed.Close()
	releases[2]()
	releases[1]()
	if borrowed, err := BorrowOwnerBarrier(home); borrowed != nil || err != nil {
		t.Fatalf("a released observation hold is still lent: %v", err)
	}
	_, release, err := TryOwnerLock(ctx, home)
	if err != nil {
		t.Fatalf("writer refused after every observation ended: %v", err)
	}
	defer release()
	if _, unlock, err := TryOwnerSharedLock(ctx, home); !errors.Is(err, syscall.EWOULDBLOCK) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("observation entered while a writer held the barrier: %v", err)
	}
}

func TestWorkStartedUnderTheLockKeepsItUntilItEnds(t *testing.T) {
	home := filepath.Join(testkit.TempDir(t), "data")
	_, release, err := TryOwnerLock(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	script, err := childwork.StartScript(t.Context(), exec.Command("sleep", "60"))
	// The kernel closes the holder's descriptor in the same way when the holder is killed.
	release()
	if err != nil {
		t.Fatal(err)
	}
	if err := probeOwnerLock(t, home, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("another command could start beside running work: %v", err)
	}
	script.Stop()
	_ = script.Wait()
	if err := probeOwnerLock(t, home, syscall.LOCK_EX); err != nil {
		t.Errorf("the lock outlived its work: %v", err)
	}
}

// inheritOwnerBarrier lends this process's hold as a child would inherit it.
// A stale shared marker from an earlier release design must not matter.
func inheritOwnerBarrier(t *testing.T, home string) {
	t.Helper()
	borrowed, err := BorrowOwnerBarrier(home)
	if err != nil || borrowed == nil {
		t.Fatalf("borrow: %v", err)
	}
	t.Cleanup(func() { borrowed.Close() })
	t.Setenv("SUBYARD_OWNER_LOCK_FD", strconv.Itoa(int(borrowed.Fd())))
	t.Setenv("SUBYARD_OWNER_LOCK_SHARED", "1")
}

func TestInheritedOwnerBarrierKeepsItsMode(t *testing.T) {
	ctx := context.Background()
	t.Run("exclusive parent", func(t *testing.T) {
		home := filepath.Join(testkit.TempDir(t), "data")
		_, release, err := TryOwnerLock(ctx, home)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		inheritOwnerBarrier(t, home)
		// A child observation keeps an inherited writer barrier exclusive.
		_, unlock, err := TryOwnerSharedLock(ctx, home)
		if err != nil {
			t.Fatalf("child observation refused under its inherited barrier: %v", err)
		}
		unlock()
		if err := probeOwnerLock(t, home, syscall.LOCK_SH); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("inherited writer barrier was downgraded: %v", err)
		}
		_, unlock, err = OwnerLock(ctx, home, nil)
		if err != nil {
			t.Fatalf("child writer refused under its inherited barrier: %v", err)
		}
		unlock()
	})
	t.Run("shared parent and grandchild", func(t *testing.T) {
		home := filepath.Join(testkit.TempDir(t), "data")
		_, release, err := TryOwnerSharedLock(ctx, home)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		inheritOwnerBarrier(t, home)
		// The child's own observation hold is lent on to a grandchild.
		_, unlock, err := TryOwnerSharedLock(ctx, home)
		if err != nil {
			t.Fatalf("child observation refused under its inherited barrier: %v", err)
		}
		inheritOwnerBarrier(t, home)
		unlock()
		for _, writer := range []func(context.Context, string) (Tree, func(), error){
			TryOwnerLock,
			func(ctx context.Context, home string) (Tree, func(), error) { return OwnerLock(ctx, home, nil) },
		} {
			// A writer under an observation hold is refused without converting it.
			if _, unlock, err := writer(ctx, home); !errors.Is(err, syscall.EWOULDBLOCK) {
				if unlock != nil {
					unlock()
				}
				t.Fatalf("writer admitted under an inherited observation hold: %v", err)
			}
		}
		if err := probeOwnerLock(t, home, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("inherited observation hold was dropped: %v", err)
		}
		if err := probeOwnerLock(t, home, syscall.LOCK_SH); err != nil {
			t.Fatalf("inherited observation hold turned exclusive: %v", err)
		}
	})
	t.Run("unlocked descriptor", func(t *testing.T) {
		home := filepath.Join(testkit.TempDir(t), "data")
		_, release, err := TryOwnerLock(ctx, home)
		if err != nil {
			t.Fatal(err)
		}
		release()
		file, err := os.OpenFile(OwnerLockPath(home), os.O_RDWR|syscall.O_NOFOLLOW, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		t.Setenv("SUBYARD_OWNER_LOCK_FD", strconv.Itoa(int(file.Fd())))
		if _, unlock, err := TryOwnerSharedLock(ctx, home); err == nil {
			unlock()
			t.Fatal("an inherited descriptor without a lock was admitted")
		}
		if err := probeOwnerLock(t, home, syscall.LOCK_EX); err != nil {
			t.Fatalf("refusing an unlocked descriptor took the barrier: %v", err)
		}
	})
}

func TestOwnerLockNoticesAWaitOnce(t *testing.T) {
	home := filepath.Join(testkit.TempDir(t), "data")
	notices := make(chan struct{}, 10)
	ctx := WithOwnerLockNotice(context.Background(), func() { notices <- struct{}{} })
	_, release, err := OwnerLock(ctx, home, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(notices) != 0 {
		t.Fatal("a free lock announced a wait")
	}
	acquired := make(chan error, 1)
	started := time.Now()
	go func() {
		// A nested command wraps the context again.
		_, unlock, err := OwnerLock(WithOwnerLockNotice(ctx, func() { t.Error("a nested command announced the wait itself") }), home, nil)
		if err == nil {
			unlock()
		}
		acquired <- err
	}()
	<-notices
	if waited := time.Since(started); waited < ownerLockNoticeDelay {
		t.Fatalf("a wait of %v was announced", waited)
	}
	// The wait goes on for several more attempts and stays quiet.
	time.Sleep(300 * time.Millisecond)
	release()
	if err := <-acquired; err != nil {
		t.Fatal(err)
	}
	if len(notices) != 0 {
		t.Fatal("one wait was announced more than once")
	}
}
