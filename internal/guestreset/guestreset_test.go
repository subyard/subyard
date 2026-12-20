package guestreset

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

var boot = time.Unix(1797720104, 0)

func qmpEvent(at time.Time, event string, guest bool, reason string) string {
	return fmt.Sprintf(`[x] Event: {"timestamp": {"seconds": %d, "microseconds": %d}, "event": %q, "data": {"guest": %t, "reason": %q}}`+"\n",
		at.Unix(), at.Nanosecond()/1000, event, guest, reason)
}

// lostReboot is the QMP log of a run started at boot that Incus quit at its guest's reset.
func lostReboot(ran time.Duration) string {
	reset := boot.Add(ran)
	return qmpEvent(boot, "RESET", false, "host-qmp-system-reset") +
		qmpEvent(reset, "RESET", true, "guest-reset") +
		qmpEvent(reset.Add(5*time.Millisecond), "SHUTDOWN", false, "host-qmp-quit")
}

func vmYard(status string) ports.InstanceInfo {
	return ports.InstanceInfo{Project: "subyard", Name: "yard", Type: domain.YardVM, Status: status, Config: map[string]string{
		"user.subyard.managed": "true", "user.subyard.initialized": "true",
		"user.subyard.desired_power": "running", "volatile.uuid": "uuid-1",
	}}
}

func TestAdmissionStartsOnlyVMsIncusLostAtAGuestReboot(t *testing.T) {
	poweroff := qmpEvent(boot, "RESET", false, "host-qmp-system-reset") +
		qmpEvent(boot.Add(time.Minute), "SHUTDOWN", true, "guest-shutdown")
	for _, test := range []struct {
		name   string
		change func(*ports.InstanceInfo)
		log    string
		logErr error
		want   bool
	}{
		{name: "lost reboot", want: true},
		{name: "guest poweroff", log: poweroff},
		{name: "unreadable log", logErr: errors.New("denied")},
		{name: "running", change: func(instance *ports.InstanceInfo) { instance.Status = "Running" }},
		{name: "container", change: func(instance *ports.InstanceInfo) { instance.Type = domain.YardContainer }},
		{name: "desired stopped", change: func(instance *ports.InstanceInfo) { instance.Config["user.subyard.desired_power"] = "stopped" }},
		{name: "uninitialized", change: func(instance *ports.InstanceInfo) { instance.Config["user.subyard.initialized"] = "false" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			instance := vmYard("Stopped")
			if test.change != nil {
				test.change(&instance)
			}
			log := test.log
			if log == "" {
				log = lostReboot(time.Minute)
			}
			admission := &Admission{
				Log:   func(context.Context, string, string) (string, bool, error) { return log, false, test.logErr },
				Store: Store{Dir: testkit.TempDir(t)}, Now: func() time.Time { return boot.Add(time.Hour) },
			}
			for _, starting := range []bool{false, true} {
				if admitted, err := admission.Admit(context.Background(), instance, starting); err != nil || admitted != test.want {
					t.Fatalf("Admit(starting=%v) = %v, %v; want %v", starting, admitted, err, test.want)
				}
			}
		})
	}
}

func TestAdmissionWaitsForTheStopToSettle(t *testing.T) {
	stopped := boot.Add(time.Minute + 5*time.Millisecond)
	now := stopped.Add(10 * time.Second)
	admission := &Admission{
		Log: func(context.Context, string, string) (string, bool, error) {
			return lostReboot(time.Minute), false, nil
		},
		Store: Store{Dir: testkit.TempDir(t)}, Now: func() time.Time { return now },
	}
	if admitted, err := admission.Admit(context.Background(), vmYard("Stopped"), true); err != nil || admitted {
		t.Fatalf("a stop younger than Settle was admitted: %v, %v", admitted, err)
	}
	if next := admission.TakeNextCheck(); next.Sub(stopped) != Settle {
		t.Fatalf("next check %s after the stop, want %s", next.Sub(stopped), Settle)
	}
	if next := admission.TakeNextCheck(); !next.IsZero() {
		t.Fatalf("next check was not taken: %s", next)
	}
}

// A guest that loses its reboot again right after each restart is left stopped after
// RestartLimit restarts, which yard status reports; a stable run counts afresh.
func TestAdmissionBoundsRestartsInARow(t *testing.T) {
	log, truncated := lostReboot(time.Minute), false
	now := boot.Add(time.Hour)
	var out strings.Builder
	admission := &Admission{
		Log:   func(context.Context, string, string) (string, bool, error) { return log, truncated, nil },
		Store: Store{Dir: testkit.TempDir(t)}, Now: func() time.Time { return now }, Out: &out,
	}
	instance := vmYard("Stopped")
	for restart := 1; restart <= RestartLimit; restart++ {
		if admitted, err := admission.Admit(context.Background(), instance, true); err != nil || !admitted {
			t.Fatalf("restart %d refused: %v", restart, err)
		}
	}
	for range 2 {
		if admitted, err := admission.Admit(context.Background(), instance, false); err != nil || admitted {
			t.Fatalf("restart beyond the limit: %v, %v", admitted, err)
		}
	}
	if refusals := strings.Count(out.String(), "left stopped"); refusals != 1 {
		t.Fatalf("the limit was logged %d times:\n%s", refusals, out.String())
	}
	recreated := vmYard("Stopped")
	recreated.Config["volatile.uuid"] = "uuid-2"
	if admitted, err := admission.Admit(context.Background(), recreated, true); err != nil || !admitted {
		t.Fatalf("a recreated yard inherited the count: %v, %v", admitted, err)
	}
	log = lostReboot(StableRun)
	if admitted, err := admission.Admit(context.Background(), instance, true); err != nil || !admitted {
		t.Fatalf("a stable run did not count afresh: %v, %v", admitted, err)
	}
	// A cut log lost its run's start; only a long run fills it.
	for range RestartLimit - 1 {
		if _, err := admission.Admit(context.Background(), instance, true); err != nil {
			t.Fatal(err)
		}
	}
	log, truncated = lostReboot(time.Minute), true
	if admitted, err := admission.Admit(context.Background(), instance, true); err != nil || !admitted {
		t.Fatalf("a truncated log did not count as a stable run: %v, %v", admitted, err)
	}
}

func TestStatusLineNamesALostRebootTheWatcherLeft(t *testing.T) {
	stopped := boot.Add(time.Minute + 5*time.Millisecond)
	for _, test := range []struct {
		name   string
		change func(*ports.InstanceInfo)
		log    string
		now    time.Time
		want   bool
	}{
		{name: "left stopped", now: stopped.Add(2 * Settle), want: true},
		{name: "watcher may still start it", now: stopped.Add(Settle)},
		{name: "guest poweroff", log: qmpEvent(boot, "SHUTDOWN", true, "guest-shutdown"), now: stopped.Add(time.Hour)},
		{name: "running", change: func(instance *ports.InstanceInfo) { instance.Status = "Running" }, now: stopped.Add(time.Hour)},
		{name: "desired stopped", change: func(instance *ports.InstanceInfo) { instance.Config["user.subyard.desired_power"] = "stopped" }, now: stopped.Add(time.Hour)},
	} {
		t.Run(test.name, func(t *testing.T) {
			instance := vmYard("Stopped")
			if test.change != nil {
				test.change(&instance)
			}
			log := test.log
			if log == "" {
				log = lostReboot(time.Minute)
			}
			line := StatusLine(instance, log, test.now, "work")
			if (line != "") != test.want || test.want && !strings.HasSuffix(line, "next: yard -Y work start") {
				t.Fatalf("status line = %q", line)
			}
		})
	}
}
