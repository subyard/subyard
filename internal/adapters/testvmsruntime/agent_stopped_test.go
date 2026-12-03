package testvmsruntime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

// A VM that stays STOPPED ends the agent wait at once with that cause; a reboot's brief
// STOPPED and an unreadable state keep waiting for the agent.
func TestWaitAgentStopsOnHeldStoppedState(t *testing.T) {
	for _, tc := range []struct {
		name string
		// states maps each probe tick to the Incus status column, or "" for a failed read.
		states       func(tick int) string
		ready        bool
		stopped      bool
		losesConsole bool
	}{
		{name: "stopped during boot", states: func(int) string { return "STOPPED" }, stopped: true},
		{name: "stop discards console ring", stopped: true, losesConsole: true, states: func(tick int) string {
			if tick == 0 {
				return "RUNNING"
			}
			return "STOPPED"
		}},
		{name: "reboot passes through stopped", ready: true, states: func(tick int) string {
			if tick < 3 {
				return "STOPPED"
			}
			return "RUNNING"
		}},
		{name: "stopped then running resets the window", states: func(tick int) string {
			if tick%10 == 9 {
				return "RUNNING"
			}
			return "STOPPED"
		}},
		{name: "unreadable state", states: func(int) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.BootTimeout = 5 * time.Minute
			now := time.Unix(1_700_000_000, 0)
			tick := 0
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch {
				case strings.HasPrefix(command, "console e2e-vm-1 --show-log "):
					if tc.losesConsole && tc.states(tick) == "STOPPED" {
						return nil, nil, errors.New("console ring discarded")
					}
					return []byte(strings.Repeat("x", 70<<10) + "\nconsole tail token=console-secret\n"), nil, nil
				case strings.Contains(command, "/logs/qemu.log?project="):
					return []byte("QEMU exit private_key=qemu-secret\n"), nil, nil
				case strings.Contains(command, "cloud-init status"):
					return []byte(`{"status":"done"}`), nil, nil
				case strings.HasPrefix(command, "exec e2e-vm-1"):
					if tc.ready && tc.states(tick) == "RUNNING" {
						return nil, nil, nil
					}
					return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "agent unavailable"}
				case strings.HasPrefix(command, "list e2e-vm-1"):
					state := tc.states(tick)
					if state == "" {
						return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "state unavailable"}
					}
					return []byte("e2e-vm-1," + state + "\n"), nil, nil
				}
				return nil, nil, nil
			}}
			rt := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard,
				Now: func() time.Time { return now },
				Sleep: func(_ context.Context, duration time.Duration) error {
					now = now.Add(duration)
					tick++
					return nil
				}}
			started := now
			err := rt.waitAgent(context.Background(), "e2e-vm-1")
			if tc.ready {
				if err != nil {
					t.Fatalf("reboot was treated as a stop: %v", err)
				}
				return
			}
			var failure *readinessFailure
			if !errors.As(err, &failure) {
				t.Fatalf("wait error = %v, want readiness failure", err)
			}
			if got := strings.Contains(err.Error(), "VM stopped during boot"); got != tc.stopped {
				t.Fatalf("stopped cause reported=%v, want %v: %v", got, tc.stopped, err)
			}
			if tc.stopped {
				if failure.Expired || failure.Phase != "incus-agent" || failure.VM != "e2e-vm-1" ||
					!strings.HasPrefix(failure.LastProbe, "error_kind=vm_stopped status=STOPPED held=30s") {
					t.Fatalf("stopped failure = %+v", failure)
				}
				if waited := now.Sub(started); waited > vmStoppedWindow+2*time.Second {
					t.Fatalf("stopped VM waited %s, want about %s", waited, vmStoppedWindow)
				}
				if failureOutcome(err) != "error" {
					t.Fatalf("stopped VM outcome = %s", failureOutcome(err))
				}
				recorder := EventRecorder{StateDir: testkit.TempDir(t)}
				incident, saveErr := recorder.SaveIncident(LeaseSlot{SlotID: "slot-001"}, err, nil)
				if saveErr != nil {
					t.Fatal(saveErr)
				}
				console, qemu := incident.Diagnostics["boot_console_log"], incident.Diagnostics["boot_qemu_log"]
				if len(console) > 64<<10 || !strings.Contains(console, "console tail token=[redacted]") ||
					!strings.Contains(qemu, "QEMU exit private_key=[redacted]") {
					t.Fatalf("missing bounded, sanitized startup logs: console bytes=%d; QEMU=%q", len(console), qemu)
				}
				return
			}
			if !failure.Expired || now.Sub(started) < cfg.BootTimeout {
				t.Fatalf("wait ended before the agent budget: %+v after %s", failure, now.Sub(started))
			}
		})
	}
}
