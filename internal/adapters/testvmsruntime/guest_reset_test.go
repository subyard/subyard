package testvmsruntime

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

const guestResetQMPLog = `[2026-12-06T11:49:26Z] Event: {"timestamp": {"seconds": 1796557766, "microseconds": 150000}, "event": "RESET", "data": {"guest": true, "reason": "guest-reset"}}
`

// guestResetRecord is Incus 6.0.7's record of a guest reset it serves with a new QEMU process.
var guestResetRecord = builderLogRecord("11:49:26.15", "Instance stopped", `,"reason":"guest-reset","target":"reboot"`)

// A builder step cut off by a guest reset runs once more on the restarted VM. The evidence is
// read before the restart; a second reset, or an exit 255 without a reset, is a normal failure.
func TestGuestResetGuardRerunsStepOnce(t *testing.T) {
	vsockReset := &CommandError{Name: "incus", ExitCode: 255,
		Message: "Error: read vsock vm(4294967295):2391422879->vm(1447790895):8443: connection reset by peer"}
	for _, tc := range []struct {
		name string
		// resets lists, per step run, whether the run ends with a guest reset.
		resets []bool
		// exit is the failed run's native exit status; recorded says Incus logged the reset.
		exit        int
		recorded    bool
		incusBoots  bool // Incus completes its own restart, so the VM comes back by itself.
		noStream    bool
		wantRuns    int
		wantStarts  int
		wantRecords int
		wantErr     bool
		wantResets  int
	}{
		{name: "Incus leaves the VM stopped", resets: []bool{true, false}, exit: 255, recorded: true,
			wantRuns: 2, wantStarts: 1, wantRecords: 1, wantResets: 1},
		{name: "Incus restarts the VM", resets: []bool{true, false}, exit: 255, recorded: true, incusBoots: true,
			wantRuns: 2, wantRecords: 1, wantResets: 1},
		{name: "second reset fails with evidence", resets: []bool{true, true}, exit: 255, recorded: true,
			wantRuns: 2, wantStarts: 1, wantRecords: 1, wantErr: true, wantResets: 2},
		{name: "exit 255 without a guest reset", resets: []bool{true}, exit: 255,
			wantRuns: 1, wantErr: true},
		{name: "other failure during a guest reset", resets: []bool{true}, exit: 1, recorded: true,
			wantRuns: 1, wantErr: true},
		{name: "no event stream", resets: []bool{true}, exit: 255, recorded: true, noStream: true,
			wantRuns: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.Project = eventBuilderProject
			cfg.BootTimeout = 5 * time.Minute
			vm := eventBuilderVM
			now := time.Unix(1_796_557_700, 0)
			var mu sync.Mutex
			running, starts, repairs := true, 0, 0
			var commands []string
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				mu.Lock()
				defer mu.Unlock()
				command := strings.Join(args, " ")
				switch {
				case strings.HasPrefix(command, "console "+vm):
					if running {
						return []byte("[    1.284808] RETBleed: WARNING\nwatched kernel line\n"), nil, nil
					}
					return []byte("[    1.284808] RETBleed: WARNING\n"), nil, nil
				case strings.HasPrefix(command, "list "+vm):
					state := "STOPPED"
					if running {
						state = "RUNNING"
					}
					return []byte(vm + "," + state + "\n"), nil, nil
				case strings.Contains(command, "/logs/qemu.qmp.log?project="):
					commands = append(commands, "qmp")
					return []byte(guestResetQMPLog), nil, nil
				case strings.Contains(command, "/logs/qemu.log?project="):
					return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "not found"}
				case strings.HasPrefix(command, "query /1.0/instances/"+vm+"?"):
					return []byte(`{"type":"virtual-machine","config":{"user.subyard.managed":"` + managedMarker +
						`"},"devices":{"` + cloudInitDevice + `":{"type":"disk","source":"cloud-init:config"}},` +
						`"expanded_devices":{"` + cloudInitDevice + `":{"type":"disk","source":"cloud-init:config"}}}`), nil, nil
				case strings.HasPrefix(command, "start "+vm):
					commands = append(commands, "start")
					starts++
					running = true
					return nil, nil, nil
				case strings.HasPrefix(command, "exec "+vm):
					if !running {
						return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "agent unavailable"}
					}
					switch {
					case strings.Contains(command, "cloud-init status"):
						return []byte(`{"status":"done"}`), nil, nil
					case strings.Contains(command, "journalctl -k -b -1"):
						return []byte("kernel: previous boot line\n"), nil, nil
					case strings.Contains(command, "dpkg --force-confdef --force-confold --configure -a"):
						commands = append(commands, "repair")
						repairs++
					}
					return nil, nil, nil
				}
				t.Errorf("unexpected command %q", command)
				return nil, nil, nil
			}}
			var stdout strings.Builder
			rt := &Runtime{Config: cfg, Runner: runner, Stdout: &stdout,
				Now: func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return now
				},
				Sleep: func(ctx context.Context, duration time.Duration) error {
					mu.Lock()
					now = now.Add(duration)
					mu.Unlock()
					return ctx.Err()
				}}
			events := &vmEventLog{project: cfg.Project, vm: vm, done: make(chan struct{})}
			if !tc.noStream {
				events.cancel = func() {}
			}
			console := rt.watchConsole(context.Background(), vm, time.Millisecond)
			defer console.end()
			for console.peek() == "" {
				time.Sleep(time.Millisecond)
			}
			recorder := EventRecorder{StateDir: testkit.TempDir(t), Source: "test-yard"}
			var recorded []*guestResetEvidence
			guard := &guestResetGuard{runtime: rt, vm: vm, events: events, console: console,
				record: func(evidence *guestResetEvidence) error {
					recorded = append(recorded, evidence)
					_, err := recorder.Record(BrokerEvent{Kind: "base_builder.guest_reset", SlotID: "slot-000",
						Operation: "restart", Error: evidence.summary()})
					return err
				}}
			runs := 0
			err := guard.run(context.Background(), "guest toolchain installation", func() error {
				runs++
				if runs > len(tc.resets) || !tc.resets[runs-1] {
					return nil
				}
				mu.Lock()
				running = tc.incusBoots
				mu.Unlock()
				if tc.recorded {
					if _, err := events.Write([]byte(guestResetRecord)); err != nil {
						t.Fatal(err)
					}
				}
				return &guestToolchainError{cause: &CommandError{Name: "incus", ExitCode: tc.exit, Message: vsockReset.Message}}
			})
			console.end()

			if runs != tc.wantRuns || starts != tc.wantStarts || len(recorded) != tc.wantRecords || (err != nil) != tc.wantErr {
				t.Fatalf("runs=%d starts=%d records=%d err=%v; want runs=%d starts=%d records=%d err=%v",
					runs, starts, len(recorded), err, tc.wantRuns, tc.wantStarts, tc.wantRecords, tc.wantErr)
			}
			if repairs != tc.wantRecords {
				t.Fatalf("package repairs = %d, want %d", repairs, tc.wantRecords)
			}
			// The native evidence is read before any restart.
			if tc.wantStarts > 0 && (len(commands) < 2 || commands[0] != "qmp" || commands[1] != "start") {
				t.Fatalf("restart preceded evidence capture: %q", commands)
			}
			if tc.wantResets == 0 && slices.Contains(commands, "qmp") {
				t.Fatalf("evidence capture without a guest reset: %q", commands)
			}
			if tc.wantErr {
				var native *CommandError
				var install *guestToolchainError
				if !errors.As(err, &native) || native.ExitCode != tc.exit || !errors.As(err, &install) {
					t.Fatalf("failure lost the step's native error: %v", err)
				}
			}
			sections := guestResetSections(err)
			if tc.wantErr && len(sections) == 0 && tc.wantResets > 0 {
				t.Fatalf("failure lost the guest reset evidence: %v", err)
			}
			for reset := 1; reset <= tc.wantResets && tc.wantErr; reset++ {
				prefix := "guest_reset_" + string(rune('0'+reset)) + "_"
				if sections[prefix+"qmp_log"] != guestResetQMPLog || sections[prefix+"console_log"] != "[    1.284808] RETBleed: WARNING\n" ||
					!strings.HasPrefix(sections[prefix+"console_watch"], "[    1.284808] RETBleed: WARNING\nwatched kernel line\n") ||
					!strings.HasPrefix(sections[prefix+"qemu_log"], "unavailable: error_kind=command_error exit_code=1") {
					t.Fatalf("reset %d evidence = %q", reset, sections)
				}
			}
			if tc.wantRecords > 0 {
				evidence := recorded[0].sections
				wantRestart := "Incus left the VM STOPPED; started it again"
				if tc.incusBoots {
					wantRestart = "Incus restarted the VM"
				}
				if evidence["guest_reset_1_restart"] != wantRestart || evidence["guest_reset_1_previous_boot_kernel"] != "kernel: previous boot line\n" ||
					evidence["guest_reset_1_state"] == "" {
					t.Fatalf("recovered reset evidence = %q", evidence)
				}
				batch, exportErr := recorder.Export()
				if exportErr != nil || len(batch.Events) != 1 || !strings.Contains(batch.Events[0].Error, "== guest_reset_1_qmp_log\n"+guestResetQMPLog) {
					t.Fatalf("recovered reset event = %+v %v", batch.Events, exportErr)
				}
				if !strings.Contains(stdout.String(), vm+" was reset by its guest during guest toolchain installation; restarting it") {
					t.Fatalf("restart was not printed: %q", stdout.String())
				}
			}
			if tc.wantErr && tc.wantResets > 0 {
				artifact, saveErr := recorder.SaveIncident(LeaseSlot{SlotID: "slot-000"}, err, nil)
				if saveErr != nil || artifact.Diagnostics["guest_reset_1_qmp_log"] != guestResetQMPLog ||
					!strings.Contains(artifact.FailureReason, "evidence in incident sections guest_reset_") {
					t.Fatalf("incident lost the guest reset evidence: %+v %v", artifact, saveErr)
				}
			}
		})
	}
}

// The event log counts only the VM's guest resets and drops the broker's own console reads.
func TestVMEventLogCountsGuestResets(t *testing.T) {
	log := &vmEventLog{project: eventBuilderProject, vm: eventBuilderVM}
	records := builderLogRecord("11:49:25.00", "Instance operation lock created", `,"action":"console_retrieve","reusable":"false"`) +
		builderLogRecord("11:49:25.01", "Instance operation lock finished", `,"action":"console_retrieve","err":"<nil>"`) +
		builderLogRecord("11:49:25.50", "Instance stopped", `,"reason":"guest-shutdown","target":"stop"`) +
		monitorRecord("logging", "", "11:49:26.00", `{"message":"Instance stopped","level":"debug","context":{"instance":"e2e-vm-1","project":"`+
			eventBuilderProject+`","reason":"guest-reset"}}`) +
		guestResetRecord
	if _, err := log.Write([]byte(records)); err != nil {
		t.Fatal(err)
	}
	want := []string{"11:49:25.500 debug Instance stopped reason=guest-shutdown target=stop",
		"11:49:26.150 debug Instance stopped reason=guest-reset target=reboot"}
	if log.guestResetCount() != 1 || !slices.Equal(log.lines, want) {
		t.Fatalf("guest resets = %d, records %q", log.guestResetCount(), log.lines)
	}
}
