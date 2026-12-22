package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

const bootSnapshotUUID = "12345678-1234-1234-1234-123456789abc"

func bootSnapshotProc(t *testing.T) (string, func(string, string)) {
	t.Helper()
	proc := testkit.TempDir(t)
	write := func(name, payload string) {
		t.Helper()
		path := filepath.Join(proc, "42", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(payload), 0o600)
	}
	write("cmdline", "/usr/bin/qemu-system-x86_64\x00-uuid\x00"+bootSnapshotUUID+"\x00-private-argument\x00")
	write("stat", bootSnapshotStat("42", "qemu-system-x86", 25))
	return proc, write
}

func bootSnapshotStat(pid, comm string, user int) string {
	return fmt.Sprintf("%s (%s) S 0 0 0 0 0 0 0 0 0 0 %d 2 0 0 0 0 0 0 100\n", pid, comm, user)
}

func TestQEMUBootSnapshotSamplesAndFilters(t *testing.T) {
	proc, write := bootSnapshotProc(t)
	write("status", "Name:\tprivate-status\nState:\tS (sleeping)\nCoreDumping:\t1\n")
	write("../sys/kernel/core_pattern", "|/usr/share/handler %p\n")
	write("../cpuinfo", "processor\t: 0\nmodel name\t: Fixture CPU\nflags\t\t: private-flags\n")
	for id := 100; id < 230; id++ {
		pid := fmt.Sprint(id)
		write("task/"+pid+"/stat", bootSnapshotStat(pid, "CPU 0/KVM", 9))
	}
	calls := 0
	got := qemuBootSnapshot(context.Background(), proc, "42", bootSnapshotUUID, func(_ context.Context, interval time.Duration) error {
		calls++
		if interval != time.Second {
			t.Fatalf("sampling interval = %s", interval)
		}
		for id := 100; id < 230; id++ {
			pid := fmt.Sprint(id)
			write("task/"+pid+"/stat", bootSnapshotStat(pid, "CPU 0/KVM", 17))
		}
		return nil
	})
	if calls != 1 || len(got) > 64<<10 || strings.Contains(got, "private-") ||
		!strings.Contains(got, "State: S (sleeping)\nCoreDumping: 1\ncore_pattern: |/usr/share/handler %p\nhost CPU: Fixture CPU\n") || !strings.Contains(got, "task list truncated after 128 entries") ||
		strings.Count(got, "user=9 system=2") != 128 || strings.Count(got, "user=17 system=2") != 128 {
		t.Fatalf("unexpected snapshot (%d bytes, %d waits):\n%.300s", len(got), calls, got)
	}
}

func TestQEMUBootSnapshotUnreadable(t *testing.T) {
	proc, write := bootSnapshotProc(t)
	write("task/43/comm", "missing stat")
	write("task/44/stat", bootSnapshotStat("44", "CPU 1/TCG", 999))
	got := qemuBootSnapshot(context.Background(), proc, "42", bootSnapshotUUID, func(context.Context, time.Duration) error { return context.DeadlineExceeded })
	for _, marker := range []string{"State: unreadable:", "task 43 unreadable:", "CPU sample 2 unreadable: sampling interval interrupted"} {
		if !strings.Contains(got, marker) || strings.Contains(got, "TCG") {
			t.Fatalf("missing %q or unfiltered thread in snapshot:\n%s", marker, got)
		}
	}
	got = qemuBootSnapshot(context.Background(), proc, "42", bootSnapshotUUID, func(context.Context, time.Duration) error {
		write("stat", strings.Replace(bootSnapshotStat("42", "qemu-system-x86", 25), "100\n", "200\n", 1))
		return nil
	})
	if got != "unreadable: QEMU exited or changed during sampling" {
		t.Fatalf("snapshot mixed process identities: %q", got)
	}
}

// startFixtureQEMU runs a child whose command line is a QEMU's, with its pid file under root.
func startFixtureQEMU(t *testing.T, root, project, uuid string) *exec.Cmd {
	t.Helper()
	child := exec.Command("/bin/sh")
	child.Args = []string{"/opt/incus/bin/qemu-system-x86_64", "-c", "read forever", "-uuid", uuid}
	if _, err := child.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// Start returns while the kernel still sets the command line up.
	for deadline := time.Now().Add(10 * time.Second); !ownedQEMUProcess("/proc", strconv.Itoa(child.Process.Pid), uuid); {
		if time.Now().After(deadline) {
			t.Fatal("fixture QEMU has no command line")
		}
		time.Sleep(time.Millisecond)
	}
	pidFile := filepath.Join(root, "run/incus", project+"_e2e-base-1", "qemu.pid")
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, pidFile, []byte(strconv.Itoa(child.Process.Pid)+"\n"), 0o600)
	if err := os.Symlink("/proc", filepath.Join(root, "proc")); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	return child
}

func TestEndQEMURequiresTheInstanceUUID(t *testing.T) {
	root := testkit.TempDir(t)
	runtime := Runtime{Config: Config{Project: "builder"}, qemuRoot: root}
	child := startFixtureQEMU(t, root, "builder", bootSnapshotUUID)
	defer child.Wait()
	defer child.Process.Kill()
	for _, uuid := range []string{"", "00000000-0000-0000-0000-000000000000"} {
		if _, err := runtime.ownedQEMU("e2e-base-1", uuid); err == nil {
			t.Errorf("opened a QEMU for UUID %q", uuid)
		}
	}
	qemu, err := runtime.ownedQEMU("e2e-base-1", bootSnapshotUUID)
	if err != nil {
		t.Fatal(err)
	}
	defer qemu.Release()
	if runtime.qemuGone(qemu) {
		t.Fatal("a running QEMU counts as gone")
	}
	// The child is not reaped yet, as when Incus is slow to collect its QEMU.
	if err := runtime.endQEMU(context.Background(), qemu); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if !runtime.qemuGone(qemu) || runtime.endQEMU(context.Background(), qemu) != nil {
		t.Fatal("an exited QEMU does not count as gone")
	}
}
