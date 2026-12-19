package testvmsruntime

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// qmpRun is the QMP log of a QEMU run started at start whose last events end at stop.
func qmpRun(start, stop time.Time, endings ...string) string {
	event := func(at time.Time, body string) string {
		return fmt.Sprintf(`[x] Event: {"timestamp": {"seconds": %d, "microseconds": %d}, %s}`+"\n",
			at.Unix(), at.Nanosecond()/1000, body)
	}
	log := event(start, `"event": "RESET", "data": {"guest": false, "reason": "host-qmp-system-reset"}`) +
		event(start, `"event": "RESUME"`)
	for index, ending := range endings {
		log += event(stop.Add(time.Duration(index)*time.Millisecond), ending)
	}
	return log
}

const (
	qmpGuestReset = `"event": "RESET", "data": {"guest": true, "reason": "guest-reset"}`
	qmpHostQuit   = `"event": "SHUTDOWN", "data": {"guest": false, "reason": "host-qmp-quit"}`
	qmpPoweroff   = `"event": "SHUTDOWN", "data": {"guest": true, "reason": "guest-shutdown"}`
)

// A held lease's VM that Incus left STOPPED at its guest's reboot is started again by the
// reaper; guest poweroff, host stop and unreadable logs are left alone.
func TestReaperRestartsHeldVMStoppedAtGuestReset(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stoppedFor  time.Duration
		endings     []string
		unreadable  bool
		wantRunning bool
		wantKind    string
	}{
		{name: "lost reboot", stoppedFor: time.Minute, endings: []string{qmpGuestReset, qmpHostQuit},
			wantRunning: true, wantKind: "guest.reset-restart"},
		{name: "recent lost reboot settles within the tick", stoppedFor: 5 * time.Second,
			endings: []string{qmpGuestReset, qmpHostQuit}, wantRunning: true, wantKind: "guest.reset-restart"},
		{name: "guest poweroff", stoppedFor: time.Minute, endings: []string{qmpPoweroff}},
		{name: "host stop", stoppedFor: time.Minute, endings: []string{qmpHostQuit}},
		{name: "unreadable log", stoppedFor: time.Minute, endings: []string{qmpGuestReset, qmpHostQuit}, unreadable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokerPoolFixture(t, 1)
			f.rt.Sleep = func(_ context.Context, wait time.Duration) error { f.now = f.now.Add(wait); return nil }
			f.acquire(1, "reboot")
			cfg := f.rt.slotRuntime(1, "").Config
			vm := f.incus.projects[cfg.Project].instances[cfg.vm(1)]
			vm.status = "STOPPED"
			vm.qmpLog = qmpRun(f.now.Add(-time.Hour), f.now.Add(-tc.stoppedFor), tc.endings...)
			if tc.unreadable {
				f.incus.fault = []string{"query", "/1.0/instances/" + url.PathEscape(cfg.vm(1)) +
					"/logs/qemu.qmp.log?project=" + url.QueryEscape(cfg.Project)}
			}
			brokerMust(t, f.rt.ReapExpired(f.ctx, f.store))
			if got := vm.status == "RUNNING"; got != tc.wantRunning {
				t.Errorf("VM running = %v, want %v", got, tc.wantRunning)
			}
			if kinds := guestResetEventKinds(t, f); fmt.Sprint(kinds) != fmt.Sprint(nonEmpty(tc.wantKind)) {
				t.Errorf("guest reset events = %v, want %q", kinds, tc.wantKind)
			}
		})
	}
}

// A guest that keeps resetting right after each restart is restarted a bounded number of times;
// the refusal of a stop is recorded once.
func TestReaperBoundsGuestResetRestarts(t *testing.T) {
	f := newBrokerPoolFixture(t, 1)
	f.acquire(1, "reset-loop")
	cfg := f.rt.slotRuntime(1, "").Config
	vm := f.incus.projects[cfg.Project].instances[cfg.vm(1)]
	for range guestResetRestartLimit + 1 {
		f.now = f.now.Add(time.Minute)
		vm.status = "STOPPED"
		vm.qmpLog = qmpRun(f.now.Add(-50*time.Second), f.now.Add(-40*time.Second), qmpGuestReset, qmpHostQuit)
		brokerMust(t, f.rt.ReapExpired(f.ctx, f.store))
	}
	f.now = f.now.Add(time.Minute)
	brokerMust(t, f.rt.ReapExpired(f.ctx, f.store))
	if vm.status != "STOPPED" {
		t.Error("reaper restarted a VM beyond its restart limit")
	}
	var want []string
	for range guestResetRestartLimit {
		want = append(want, "guest.reset-restart")
	}
	want = append(want, "guest.reset-restart-refused")
	if kinds := guestResetEventKinds(t, f); fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Errorf("guest reset events = %v, want %v", kinds, want)
	}

	// A guest that ran long enough before its next lost reboot is restarted again.
	f.now = f.now.Add(time.Minute)
	vm.qmpLog = qmpRun(f.now.Add(-time.Hour), f.now.Add(-time.Minute), qmpGuestReset, qmpHostQuit)
	brokerMust(t, f.rt.ReapExpired(f.ctx, f.store))
	if vm.status != "RUNNING" {
		t.Error("reaper did not restart a VM whose guest ran stably before its reboot")
	}
}

// A start that keeps failing leaves the same log of a long run; it does not reset the count.
func TestReaperBoundsFailingGuestResetStarts(t *testing.T) {
	f := newBrokerPoolFixture(t, 1)
	f.acquire(1, "failing-start")
	cfg := f.rt.slotRuntime(1, "").Config
	vm := f.incus.projects[cfg.Project].instances[cfg.vm(1)]
	vm.status, vm.failStart = "STOPPED", true
	vm.qmpLog = qmpRun(f.now.Add(-time.Hour), f.now.Add(-time.Minute), qmpGuestReset, qmpHostQuit)
	for range guestResetRestartLimit + 2 {
		brokerMust(t, f.rt.ReapExpired(f.ctx, f.store))
		f.now = f.now.Add(time.Minute)
	}
	var want []string
	for range guestResetRestartLimit {
		want = append(want, "guest.reset-restart-failed")
	}
	want = append(want, "guest.reset-restart-refused")
	if kinds := guestResetEventKinds(t, f); fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Errorf("guest reset events = %v, want %v", kinds, want)
	}
}

func guestResetEventKinds(t *testing.T, f *brokerPoolFixture) []string {
	t.Helper()
	batch, err := f.rt.Events.Export()
	brokerMust(t, err)
	var kinds []string
	for _, event := range batch.Events {
		if strings.HasPrefix(event.Kind, "guest.reset-") {
			if event.SlotID != "slot-001" || event.Context == nil {
				t.Errorf("event %s lacks its lease attribution", event.Kind)
			}
			kinds = append(kinds, event.Kind)
		}
	}
	return kinds
}

func nonEmpty(values ...string) []string {
	var result []string
	for _, value := range values {
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}
