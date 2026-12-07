package testvmsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (runtime *Runtime) runningVMDiagnostics(ctx context.Context, vm, console string) map[string]string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	diagnostics := map[string]string{"boot_console_log": redactBrokerLogTail(console)}
	if diagnostics["boot_console_log"] == "" {
		diagnostics["boot_console_log"] = "unreadable: no console output collected during agent wait"
	}
	path := "/1.0/instances/" + url.PathEscape(vm) + "/state?project=" + url.QueryEscape(runtime.Config.Project)
	body, err := runtime.incus(ctx, "query", path)
	var state struct {
		Status string
		PID    int
	}
	if err != nil || json.Unmarshal([]byte(body), &state) != nil || state.Status == "" {
		diagnostics["boot_qemu_process"] = "unreadable: Incus instance state unavailable"
		return diagnostics
	}
	if !strings.EqualFold(state.Status, "running") {
		if console == "" {
			return nil
		}
		diagnostics["boot_qemu_process"] = "unreadable: Incus instance no longer running"
		return diagnostics
	}
	diagnostics["boot_qemu_process"] = "unreadable: Incus QEMU PID unavailable"
	if state.PID > 1 {
		uuid, err := runtime.incus(ctx, "config", "get", vm, "volatile.uuid", "--project", runtime.Config.Project)
		diagnostics["boot_qemu_process"] = "unreadable: Incus instance UUID unavailable"
		if err == nil && strings.TrimSpace(uuid) != "" {
			diagnostics["boot_qemu_process"] = qemuBootSnapshot("/proc", strconv.Itoa(state.PID), strings.TrimSpace(uuid),
				func() error { return runtime.Sleep(ctx, time.Second) })
		}
	}
	return diagnostics
}

func qemuBootSnapshot(proc, pid, uuid string, wait func() error) string {
	dir := filepath.Join(proc, pid)
	initial, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return "unreadable: " + err.Error()
	}
	start := brokerProcessStart(initial)
	if start == "" || !ownedQEMUProcess(proc, pid, uuid) {
		return "unreadable: cannot verify QEMU PID against Incus UUID"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "QEMU PID %s\n", pid)
	entries := func(name string, limit int) []string {
		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			fmt.Fprintf(&out, "%s unreadable: %v\n", name, err)
			return nil
		}
		defer file.Close()
		items, err := file.Readdirnames(limit + 1)
		if errors.Is(err, io.EOF) {
			return []string{}
		}
		if err != nil {
			fmt.Fprintf(&out, "%s unreadable: %v\n", name, err)
			return nil
		}
		if len(items) > limit {
			fmt.Fprintf(&out, "%s truncated after %d entries\n", name, limit)
		}
		return items[:min(len(items), limit)]
	}
	if status, err := os.ReadFile(filepath.Join(dir, "status")); err != nil {
		fmt.Fprintf(&out, "status unreadable: %v\n", err)
	} else {
		for line := range strings.SplitSeq(string(status), "\n") {
			switch field, _, _ := strings.Cut(line, ":"); field {
			case "Name", "State", "Threads", "VmRSS", "voluntary_ctxt_switches", "nonvoluntary_ctxt_switches":
				fmt.Fprintln(&out, line)
			}
		}
	}
	if fds := entries("fd", 1024); fds != nil {
		counts := map[string]int{}
		var firstError error
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(dir, "fd", fd))
			if firstError == nil {
				firstError = err
			}
			if inode, ok := strings.CutPrefix(target, "anon_inode:"); ok {
				kind, _, _ := strings.Cut(strings.Trim(inode, "[]"), ":")
				target = "anon_inode:" + kind
			}
			counts[target]++
		}
		fmt.Fprintf(&out, "KVM fd counts: /dev/kvm=%d kvm-vm=%d kvm-vcpu=%d\n", counts["/dev/kvm"], counts["anon_inode:kvm-vm"], counts["anon_inode:kvm-vcpu"])
		if firstError != nil {
			fmt.Fprintf(&out, "fd counts partial; targets unreadable: %v\n", firstError)
		}
	}
	for sample := 1; sample <= 2; sample++ {
		fmt.Fprintf(&out, "CPU sample %d (clock ticks)\n", sample)
		qemuBootCPU(&out, filepath.Join(dir, "stat"), pid, false)
		for _, task := range entries("task", 128) {
			qemuBootCPU(&out, filepath.Join(dir, "task", task, "stat"), task, true)
		}
		if sample == 2 {
			break
		}
		if err := wait(); err != nil {
			fmt.Fprintf(&out, "CPU sample 2 unreadable: %v\n", err)
			break
		}
	}
	final, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil || brokerProcessStart(final) != start {
		return "unreadable: QEMU exited or changed during sampling"
	}
	return redactBrokerText(out.String(), 64<<10)
}

func qemuBootCPU(out *strings.Builder, path, id string, thread bool) {
	body, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(out, "%s stat unreadable: %v\n", id, err)
		return
	}
	record := string(body)
	open, close := strings.Index(record, "("), strings.LastIndex(record, ") ")
	if open < 0 || close <= open {
		fmt.Fprintf(out, "%s stat unreadable: invalid process stat\n", id)
		return
	}
	name := record[open+1 : close]
	if thread && !strings.HasPrefix(name, "CPU ") {
		return
	}
	fields := strings.Fields(record[close+2:])
	if len(fields) < 20 {
		fmt.Fprintf(out, "%s stat unreadable: incomplete process stat\n", id)
		return
	}
	fmt.Fprintf(out, "%s %q state=%s user=%s system=%s start=%s\n", id, name, fields[0], fields[11], fields[12], fields[19])
}
