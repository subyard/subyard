package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardstate"
)

const earlierBoot = "11111111-1111-4111-8111-111111111111"

// interruptedFullUninstall saves a plan whose file removal is pending, as an
// interruption in boot leaves it, then clears the owner coordination files.
func interruptedFullUninstall(t *testing.T, fixture *cliFixture, boot string, cleared bool) (uninstall.RecoveryStore, uninstall.RecoveryPlan) {
	t.Helper()
	home := fixture.DataHome
	fixture.Write(filepath.Join(home, "state"), "approved", 0600)
	tree, err := uninstall.Capture(filepath.Join(home, "state"))
	if err != nil {
		t.Fatal(err)
	}
	lock, unlock, err := uninstall.OwnerLock(t.Context(), home, nil)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if cleared {
		// A held descriptor keeps the original inode from being reused.
		held, err := os.Open(lock.Path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { held.Close() })
		if err := os.Remove(lock.Path); err != nil {
			t.Fatal(err)
		}
	} else {
		testkit.WriteFile(t, uninstall.OwnerEpochPath(home), []byte("2\n"), 0600)
	}
	store := uninstall.RecoveryStore{Directory: home + ".uninstall", UID: uint32(os.Getuid())}
	if err := os.Rename(testkit.TempDir(t), store.Directory); err != nil {
		t.Fatal(err)
	}
	plan := uninstall.RecoveryPlan{Schema: uninstall.RecoverySchema, Stage: uninstall.RecoveryYardsRemoved, AssetsReady: true,
		Installation: uninstall.Installation{Schema: 1, OperatorUID: store.UID, DataHome: home, ConfigHome: fixture.ConfigHome,
			RuntimeRoot: filepath.Join(fixture.Root, "runtime"), CacheRoot: filepath.Join(fixture.Root, "cache")},
		Trees: []uninstall.Tree{tree}, OwnerLock: &lock, OwnerLockBoot: boot, EpochBefore: 2}
	if _, err := store.Save(plan, nil); err != nil {
		t.Fatal(err)
	}
	return store, plan
}

func removeFilesStep(apply func()) testkit.AdapterStep {
	return testkit.AdapterStep{Result: domain.AdapterResult{Schema: 1, OperationID: "resume", Status: "ok"},
		Apply: func(domain.AdapterRequest) { apply() }}
}

func TestFullTeardownResumesAcrossHostReboot(t *testing.T) {
	boot := yardstate.BootID()
	if boot == "" {
		t.Skip("this host exposes no boot ID")
	}
	for _, test := range []struct {
		name, boot, epoch, sidecar string
		cleared                    bool
		refusal                    string
	}{
		{name: "rebooted with a cleared /tmp", boot: earlierBoot, cleared: true},
		{name: "rebooted during a plan publication", boot: earlierBoot, cleared: true, sidecar: `{"Schema":2,"Installation"`},
		{name: "rebooted with a persistent /tmp", boot: earlierBoot},
		{name: "rebooted with a foreign epoch", boot: earlierBoot, cleared: true, epoch: "7\n", refusal: "owner epoch changed outside approved cleanup"},
		{name: "cleared without a reboot", boot: boot, cleared: true, refusal: "reboot this host, then run the same command again"},
		{name: "same boot", boot: boot},
		{name: "released plan", boot: ""},
		{name: "released plan with a cleared /tmp", boot: "", cleared: true, refusal: "no recorded boot ID proves a host reboot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
			store, plan := interruptedFullUninstall(t, fixture, test.boot, test.cleared)
			if test.epoch != "" {
				testkit.WriteFile(t, uninstall.OwnerEpochPath(fixture.DataHome), []byte(test.epoch), 0600)
			}
			if test.sidecar != "" {
				for _, name := range []string{".plan-next", ".refined-plan-next"} {
					testkit.WriteFile(t, filepath.Join(store.Directory, name), []byte(test.sidecar), 0600)
				}
			}
			var removing uninstall.RecoveryPlan
			var bound error
			runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{removeFilesStep(func() {
				// The privileged helper reads the lock from the published plan.
				removing, _, bound = store.Read()
				if bound == nil {
					bound = uninstall.CheckOwnerLockIdentity(*removing.OwnerLock)
				}
				if _, err := os.Lstat(filepath.Join(store.Directory, ".refined-plan-next")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the earlier boot's refinement remains: %v", err)
				}
				if err := os.Remove(plan.Trees[0].Path); err != nil {
					t.Error(err)
				}
			})}}
			run := fixture.Run(Options{AdapterRunner: runner}, "teardown", "--full", "--yes")
			if test.refusal != "" {
				if run.Code == 0 || !strings.Contains(run.Stderr, test.refusal) || len(runner.Requests) != 0 {
					t.Fatalf("exit=%d removals=%d stderr=%s", run.Code, len(runner.Requests), run.Stderr)
				}
				if saved, _, err := store.Read(); err != nil || saved.OwnerLockBoot != test.boot {
					t.Fatalf("refusal changed the saved plan: %v", err)
				}
				return
			}
			if run.Code != 0 || len(runner.Requests) != 1 {
				t.Fatalf("exit=%d removals=%d stderr=%s", run.Code, len(runner.Requests), run.Stderr)
			}
			want := boot
			if test.boot == "" {
				want = "" // its retained engine still has to read it
			}
			if bound != nil || removing.OwnerLockBoot != want {
				t.Fatalf("removal started under boot %q, want %q: %v", removing.OwnerLockBoot, want, bound)
			}
			if epoch, err := uninstall.ReadOwnerEpoch(fixture.DataHome); err != nil || epoch != plan.EpochBefore+1 {
				t.Fatalf("epoch=%d: %v", epoch, err)
			}
			if _, err := os.Lstat(store.Directory); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery directory remains: %v", err)
			}
		})
	}
}

type promptFunc func() bool

func (prompt promptFunc) Confirm(context.Context, domain.ConfirmationRequest) (bool, error) {
	return prompt(), nil
}

// A resume confirmed after another one rebound the plan must not act on the
// plan it read before.
func TestConcurrentFullTeardownResumesAfterRebootRunOnce(t *testing.T) {
	if yardstate.BootID() == "" {
		t.Skip("this host exposes no boot ID")
	}
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
	store, plan := interruptedFullUninstall(t, fixture, earlierBoot, true)
	first := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Err: errors.New("interrupted removal")}}}
	second := &testkit.ScriptedAdapter{}
	run := fixture.Run(Options{AdapterRunner: second, Prompt: promptFunc(func() bool {
		if run := fixture.Run(Options{AdapterRunner: first}, "teardown", "--full", "--yes"); run.Code == 0 || len(first.Requests) != 1 {
			t.Errorf("first resume: exit=%d removals=%d stderr=%s", run.Code, len(first.Requests), run.Stderr)
		}
		return true
	})}, "teardown", "--full")
	if run.Code == 0 || len(second.Requests) != 0 {
		t.Fatalf("second resume: exit=%d removals=%d stderr=%s", run.Code, len(second.Requests), run.Stderr)
	}
	saved, _, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := uninstall.CheckOwnerLockIdentity(*saved.OwnerLock); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(plan.Trees)
	after, _ := json.Marshal(saved.Trees)
	if string(before) != string(after) {
		t.Fatal("approved targets changed")
	}
}
