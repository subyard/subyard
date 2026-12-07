package testvmsruntime

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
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
		states         func(tick int) string
		ready          bool
		stopped        bool
		losesConsole   bool
		runningTimeout bool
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
		{name: "running at timeout", states: func(int) string { return "RUNNING" }, runningTimeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.BootTimeout = 5 * time.Minute
			now := time.Unix(1_700_000_000, 0)
			tick := 0
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch {
				case strings.Contains(command, "/state?project="):
					return []byte(`{"status":"Running","pid":0}`), nil, nil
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
			err := rt.waitAgent(context.Background(), "e2e-vm-1", nil, true)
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
			if tc.runningTimeout {
				recorder := EventRecorder{StateDir: testkit.TempDir(t)}
				incident, saveErr := recorder.SaveIncident(LeaseSlot{SlotID: "slot-001"}, err, nil)
				if saveErr != nil {
					t.Fatal(saveErr)
				}
				console, qemu := incident.Diagnostics["boot_console_log"], incident.Diagnostics["boot_qemu_process"]
				if len(console) > 64<<10 || !strings.Contains(console, "console tail token=[redacted]") || !strings.HasPrefix(qemu, "unreadable: ") {
					t.Fatalf("missing timeout evidence: console bytes=%d; QEMU=%q", len(console), qemu)
				}
			}
		})
	}
}

func TestPairPreservesSecondVMBootConsoleWhileFirstVMPrepares(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.BootTimeout = time.Minute
	vm1, vm2 := cfg.vm(1), cfg.vm(2)
	var secondRunning, firstPreparing atomic.Bool
	ringRead := make(chan struct{})
	now := time.Unix(1_700_000_000, 0)
	runner := &fakeRunner{contextHandler: func(ctx context.Context, _ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch args[0] {
		case "list":
			state := "STOPPED"
			if args[1] == vm1 || secondRunning.Load() {
				state = "RUNNING"
			}
			return []byte(args[1] + "," + state), nil, nil
		case "query":
			if strings.Contains(args[1], "/logs/qemu.log") {
				return []byte("second QEMU exit"), nil, nil
			}
			return []byte(`{"type":"virtual-machine","config":{"user.subyard.managed":"` + managedMarker +
				`"},"devices":{"` + cloudInitDevice + `":{"type":"disk","source":"cloud-init:config"}},` +
				`"expanded_devices":{"` + cloudInitDevice + `":{"type":"disk","source":"cloud-init:config"}}}`), nil, nil
		case "start":
			secondRunning.Store(true)
			return nil, nil, nil
		case "console":
			if args[1] == vm2 && firstPreparing.Load() && secondRunning.CompareAndSwap(true, false) {
				close(ringRead)
				return []byte("second console token=private"), nil, nil
			}
			return nil, nil, errors.New("console ring unavailable")
		case "exec":
			if args[1] == vm2 {
				return nil, nil, errors.New("agent unavailable")
			}
			if strings.Contains(strings.Join(args, " "), "cloud-init status") {
				firstPreparing.Store(true)
				select {
				case <-ringRead:
					return []byte(`{"status":"done"}`), nil, nil
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
			return nil, nil, nil
		default:
			return nil, nil, errors.New("unexpected pair fixture command")
		}
	}}
	rt := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard,
		Now:   func() time.Time { return now },
		Sleep: func(_ context.Context, duration time.Duration) error { now = now.Add(duration); return nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, err := rt.launchSlotVM(ctx, vm1)
	if first != nil {
		defer first()
	}
	if err != nil {
		t.Fatal(err)
	}
	second, err := rt.launchSlotVM(ctx, vm2)
	if second != nil {
		defer second()
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.waitAgent(ctx, vm1, first, true); err != nil {
		t.Fatalf("first VM could not prepare while the second VM console was open: %v", err)
	}
	err = rt.waitAgent(ctx, vm2, second, true)
	var failure *readinessFailure
	if !errors.As(err, &failure) || !failure.stoppedDuringBoot() ||
		failure.bootDiagnostics["boot_console_log"] != "second console token=[redacted]" ||
		failure.bootDiagnostics["boot_qemu_log"] != "second QEMU exit" {
		t.Fatalf("second VM stop lost its boot diagnostics: %v", err)
	}
}
