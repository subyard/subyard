package uninstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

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
	borrowed, shared, err := BorrowOwnerBarrier(home)
	if err != nil || borrowed == nil || !shared {
		t.Fatalf("observation hold was not lent as shared: shared=%v err=%v", shared, err)
	}
	borrowed.Close()
	releases[2]()
	releases[1]()
	if borrowed, _, err := BorrowOwnerBarrier(home); borrowed != nil || err != nil {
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

func TestInheritedOwnerBarrierKeepsItsMode(t *testing.T) {
	for _, parentShared := range []bool{false, true} {
		name := "exclusive parent"
		if parentShared {
			name = "shared parent"
		}
		t.Run(name, func(t *testing.T) {
			home := filepath.Join(testkit.TempDir(t), "data")
			ctx := context.Background()
			acquire := TryOwnerLock
			if parentShared {
				acquire = TryOwnerSharedLock
			}
			_, release, err := acquire(ctx, home)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			borrowed, shared, err := BorrowOwnerBarrier(home)
			if err != nil || borrowed == nil || shared != parentShared {
				t.Fatalf("borrow: shared=%v err=%v", shared, err)
			}
			defer borrowed.Close()
			t.Setenv("SUBYARD_OWNER_LOCK_FD", strconv.Itoa(int(borrowed.Fd())))
			if parentShared {
				t.Setenv(OwnerLockSharedEnvironment, "1")
			} else {
				t.Setenv(OwnerLockSharedEnvironment, "")
			}
			// A child observation keeps an inherited exclusive hold exclusive.
			_, unlock, err := TryOwnerSharedLock(ctx, home)
			if err != nil {
				t.Fatalf("child observation refused under its inherited barrier: %v", err)
			}
			unlock()
			if parentShared {
				// A writer under an observation hold is refused without converting it.
				if _, unlock, err := OwnerLock(ctx, home, nil); !errors.Is(err, syscall.EWOULDBLOCK) {
					if unlock != nil {
						unlock()
					}
					t.Fatalf("writer admitted under an inherited observation hold: %v", err)
				}
				if err := probeOwnerLock(t, home, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Fatalf("inherited observation hold was dropped: %v", err)
				}
				if err := probeOwnerLock(t, home, syscall.LOCK_SH); err != nil {
					t.Fatalf("inherited observation hold turned exclusive: %v", err)
				}
				return
			}
			if err := probeOwnerLock(t, home, syscall.LOCK_SH); !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatalf("inherited writer barrier was downgraded: %v", err)
			}
		})
	}
}
