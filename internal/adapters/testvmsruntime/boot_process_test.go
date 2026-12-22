package testvmsruntime

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

func TestKillOwnedQEMURequiresTheInstanceUUID(t *testing.T) {
	for _, owned := range []bool{false, true} {
		process := exec.Command("sleep", "60")
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		pid := strconv.Itoa(process.Process.Pid)
		root := testkit.TempDir(t)
		uuid := bootSnapshotUUID
		if !owned {
			uuid = "00000000-0000-0000-0000-000000000000"
		}
		for path, body := range map[string]string{
			"proc/" + pid + "/cmdline":        "/opt/incus/bin/qemu-system-x86_64\x00-uuid\x00" + uuid + "\x00",
			"run/builder_e2e-base-1/qemu.pid": pid + "\n",
		} {
			path = filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, path, []byte(body), 0o600)
		}
		runtime := Runtime{Config: Config{Incus: "incus", Project: "builder"}, Runner: &fakeRunner{handler: func(string, []string, []string, io.Reader) ([]byte, []byte, error) {
			return []byte(bootSnapshotUUID + "\n"), nil, nil
		}}}
		err := runtime.killOwnedQEMU(context.Background(), filepath.Join(root, "proc"), filepath.Join(root, "run"), "e2e-base-1")
		if (err == nil) != owned {
			t.Errorf("owned=%v: %v", owned, err)
		}
		if !owned {
			if err := process.Process.Signal(syscall.Signal(0)); err != nil {
				t.Errorf("killed a process of another instance: %v", err)
			}
			_ = process.Process.Kill()
		}
		_ = process.Wait()
	}
}
