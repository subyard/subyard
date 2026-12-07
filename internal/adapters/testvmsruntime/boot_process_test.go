package testvmsruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	write("stat", bootSnapshotStat("42", "qemu-system-x86", "S", 25))
	return proc, write
}

func bootSnapshotStat(pid, comm, state string, user int) string {
	return fmt.Sprintf("%s (%s) %s 0 0 0 0 0 0 0 0 0 0 %d 2 0 0 0 0 0 0 100\n", pid, comm, state, user)
}

func TestQEMUBootSnapshotSamplesAndFilters(t *testing.T) {
	proc, write := bootSnapshotProc(t)
	write("status", "Name:\tqemu-system-x86\nState:\tS (sleeping)\nThreads:\t3\nVmRSS:\t123 kB\nIgnored:\tprivate-status\n")
	write("task/43/stat", bootSnapshotStat("43", "CPU 0/KVM", "R", 9))
	write("task/44/stat", bootSnapshotStat("44", "io-worker", "S", 3))
	write("task/45/comm", "vanished before stat read")
	write("fd/0", "not a link")
	for i, target := range []string{"/dev/kvm", "anon_inode:kvm-vm", "anon_inode:kvm-vcpu:0", "anon_inode:[kvm-vcpu:1]", "/private-target"} {
		if err := os.Symlink(target, filepath.Join(proc, "42", "fd", fmt.Sprint(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	got := qemuBootSnapshot(proc, "42", bootSnapshotUUID, func() error {
		calls++
		write("task/43/stat", bootSnapshotStat("43", "CPU 0/KVM", "S", 17))
		return nil
	})
	for _, line := range []string{
		"State:\tS (sleeping)", "Threads:\t3", "VmRSS:\t123 kB", "CPU sample 1", "CPU sample 2",
		"43 \"CPU 0/KVM\" state=R user=9 system=2 start=100", "43 \"CPU 0/KVM\" state=S user=17 system=2 start=100",
		"/dev/kvm=1 kvm-vm=1 kvm-vcpu=2", "fd counts partial; targets unreadable: readlink", "45 stat unreadable: open",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("missing %q in snapshot:\n%s", line, got)
		}
	}
	if calls != 1 || strings.Contains(got, "private-") || strings.Contains(got, "io-worker") {
		t.Fatalf("unexpected sampling or unfiltered output (wait calls=%d):\n%s", calls, got)
	}
}

func TestQEMUBootSnapshotBounds(t *testing.T) {
	proc, write := bootSnapshotProc(t)
	for id := 100; id < 230; id++ {
		pid := fmt.Sprint(id)
		write("task/"+pid+"/stat", bootSnapshotStat(pid, "CPU 0/KVM", "S", 0))
	}
	write("fd/0", "")
	for fd := 1; fd <= 1025; fd++ {
		if err := os.Symlink("/dev/kvm", filepath.Join(proc, "42", "fd", fmt.Sprint(fd))); err != nil {
			t.Fatal(err)
		}
	}
	got := qemuBootSnapshot(proc, "42", bootSnapshotUUID, func() error { return nil })
	if strings.Count(got, "CPU 0/KVM") != 256 || len(got) > 64<<10 ||
		strings.Count(got, "task truncated after 128 entries") != 2 || !strings.Contains(got, "fd truncated after 1024 entries") {
		t.Fatalf("snapshot exceeded a bound or omitted its marker (bytes=%d, thread samples=%d)", len(got), strings.Count(got, "CPU 0/KVM"))
	}
}

func TestQEMUBootSnapshotUnreadable(t *testing.T) {
	proc, write := bootSnapshotProc(t)
	got := qemuBootSnapshot(proc, "42", bootSnapshotUUID, func() error { return context.DeadlineExceeded })
	for _, marker := range []string{"status unreadable: open", "fd unreadable: open", "task unreadable: open", "CPU sample 2 unreadable: context deadline exceeded"} {
		if !strings.Contains(got, marker) {
			t.Errorf("missing %q in snapshot:\n%s", marker, got)
		}
	}
	got = qemuBootSnapshot(proc, "42", bootSnapshotUUID, func() error {
		write("stat", strings.Replace(bootSnapshotStat("42", "qemu-system-x86", "S", 25), "100\n", "200\n", 1))
		return nil
	})
	if got != "unreadable: QEMU exited or changed during sampling" {
		t.Fatalf("snapshot mixed process identities: %q", got)
	}
}
