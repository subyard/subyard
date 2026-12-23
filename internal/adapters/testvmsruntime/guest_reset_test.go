package testvmsruntime

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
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

// timedLogRead says the section times a QMP and QEMU log read with the VM STOPPED.
func timedLogRead(section string) bool {
	return strings.HasPrefix(section, "QMP and QEMU logs read ") &&
		strings.HasSuffix(section, " with the VM STOPPED; Incus starts new logs when it starts the VM again")
}

// A builder step cut off by a guest reset runs once more on the restarted VM. The evidence is
// read before the restart. The toolchain can also rerun once after a proven same-boot reconnect.
func TestGuestResetGuardRerunsStepOnce(t *testing.T) {
	const firstBoot = "6d1075af-ec8b-451e-a3bb-c6f24fe577b3"
	const secondBoot = "61c4d2ec-abe3-485e-b69c-f0709e9a1fdf"
	vsockReset := &CommandError{Name: "incus", ExitCode: 255,
		Message: "Error: read vsock vm(4294967295):2391422879->vm(1447790895):8443: connection reset by peer"}
	for _, tc := range []struct {
		name string
		// resets lists, per step run, whether the run ends with a guest reset.
		resets []bool
		// exit is the failed run's native exit status; recorded says Incus logged the reset.
		exit          int
		recorded      bool
		incusBoots    bool // Incus completes its own restart, so the VM comes back by itself.
		noStream      bool
		initialBoot   string
		afterBoot     string
		wantRuns      int
		wantStarts    int
		wantRecords   int
		wantReconnect bool
		wantErr       bool
		wantResets    int
	}{
		{name: "Incus leaves the VM stopped", resets: []bool{true, false}, exit: 255, recorded: true,
			wantRuns: 2, wantStarts: 1, wantRecords: 1, wantResets: 1},
		{name: "Incus restarts the VM", resets: []bool{true, false}, exit: 255, recorded: true, incusBoots: true,
			wantRuns: 2, wantRecords: 1, wantResets: 1},
		{name: "second reset fails with evidence", resets: []bool{true, true}, exit: 255, recorded: true,
			wantRuns: 2, wantStarts: 1, wantRecords: 1, wantErr: true, wantResets: 2},
		{name: "exit 255 without a guest reset", resets: []bool{true}, exit: 255,
			initialBoot: firstBoot, wantRuns: 1, wantErr: true},
		{name: "agent reconnects on the same boot", resets: []bool{true, false}, exit: 255, incusBoots: true,
			initialBoot: firstBoot, afterBoot: firstBoot, wantRuns: 2, wantReconnect: true},
		{name: "boot ID changes without a reset event", resets: []bool{true, false}, exit: 255, incusBoots: true,
			initialBoot: firstBoot, afterBoot: secondBoot, wantRuns: 2, wantRecords: 1, wantResets: 1},
		{name: "persistent exec failure", resets: []bool{true, true}, exit: 255, incusBoots: true,
			initialBoot: firstBoot, afterBoot: firstBoot, wantRuns: 2, wantReconnect: true, wantErr: true},
		{name: "apt exits with its own failure", resets: []bool{true}, exit: 100, incusBoots: true,
			initialBoot: firstBoot, afterBoot: firstBoot, wantRuns: 1, wantErr: true},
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
			bootID := tc.initialBoot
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
					case strings.HasSuffix(command, "cat /proc/sys/kernel/random/boot_id"):
						return []byte(bootID + "\n"), nil, nil
					case strings.Contains(command, "cloud-init status"):
						return []byte(`{"status":"done"}`), nil, nil
					case strings.Contains(command, "journalctl -k -b -1"):
						return []byte("kernel: previous boot line\n"), nil, nil
					case strings.Contains(command, "dpkg --force-confdef --force-confold --configure -a"):
						testkit.CheckGuestProgramSize(t, "guest package repair", args[len(args)-1])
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
			var reconnects []error
			guard := &guestResetGuard{runtime: rt, vm: vm, events: events, console: console,
				record: func(evidence *guestResetEvidence) error {
					recorded = append(recorded, evidence)
					_, err := recorder.Record(BrokerEvent{Kind: "base_builder.guest_reset", SlotID: "slot-000",
						Operation: "restart", Error: evidence.summary()})
					return err
				},
				recordReconnect: func(evidence error) error {
					reconnects = append(reconnects, evidence)
					_, err := recorder.Record(BrokerEvent{Kind: "base_builder.agent_reconnect", SlotID: "slot-000",
						Error: evidence.Error()})
					return err
				}}
			runs := 0
			err := guard.run(context.Background(), "guest toolchain installation", tc.initialBoot != "", func() error {
				runs++
				if runs > len(tc.resets) || !tc.resets[runs-1] {
					return nil
				}
				mu.Lock()
				running = tc.incusBoots
				bootID = tc.afterBoot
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
			if tc.wantReconnect {
				if len(reconnects) != 1 || !strings.Contains(reconnects[0].Error(), "same boot ("+firstBoot+")") ||
					!strings.Contains(reconnects[0].Error(), "exit_code=255") {
					t.Fatalf("same-boot reconnect evidence = %v", reconnects)
				}
				if tc.wantErr && !errors.Is(err, reconnects[0]) {
					t.Fatalf("persistent failure lost its reconnect evidence: %v", err)
				}
				batch, exportErr := recorder.Export()
				if exportErr != nil || len(batch.Events) != 1 || batch.Events[0].Error != reconnects[0].Error() {
					t.Fatalf("reconnect event = %+v %v", batch.Events, exportErr)
				}
			} else if len(reconnects) != 0 {
				t.Fatalf("unexpected reconnect evidence: %v", reconnects)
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
				if sections[prefix+"qmp_log"] != guestResetQMPLog || !timedLogRead(sections[prefix+"log_read"]) ||
					sections[prefix+"console_log"] != "[    1.284808] RETBleed: WARNING\n" ||
					!strings.HasPrefix(sections[prefix+"console_watch"], "[    1.284808] RETBleed: WARNING\nwatched kernel line\n") ||
					!strings.HasPrefix(sections[prefix+"qemu_log"], "unavailable: error_kind=command_error exit_code=1") {
					t.Fatalf("reset %d evidence = %q", reset, sections)
				}
			}
			if tc.wantRecords > 0 {
				evidence := recorded[0].sections
				if tc.afterBoot == secondBoot && evidence["guest_reset_1_boot_id"] != firstBoot+" -> "+secondBoot {
					t.Fatalf("reset lost the changed boot IDs: %q", evidence)
				}
				wantRestart := "Incus left the VM STOPPED; started it again"
				if tc.incusBoots {
					wantRestart = "Incus restarted the VM"
				}
				if evidence["guest_reset_1_restart"] != wantRestart || evidence["guest_reset_1_previous_boot_kernel"] != "kernel: previous boot line\n" ||
					evidence["guest_reset_1_state"] == "" {
					t.Fatalf("recovered reset evidence = %q", evidence)
				}
				batch, exportErr := recorder.Export()
				if exportErr != nil || len(batch.Events) != 1 || !strings.Contains(batch.Events[0].Error, "== guest_reset_1_log_read\nQMP and QEMU logs read ") ||
					!strings.Contains(batch.Events[0].Error, guestResetQMPLog) {
					t.Fatalf("recovered reset event = %+v %v", batch.Events, exportErr)
				}
				if !strings.Contains(stdout.String(), vm+" was reset by its guest during guest toolchain installation; restarting it") {
					t.Fatalf("restart was not printed: %q", stdout.String())
				}
			}
			if tc.wantErr && tc.wantResets > 0 {
				artifact, saveErr := recorder.SaveIncident(LeaseSlot{SlotID: "slot-000"}, err, nil)
				if saveErr != nil || artifact.Diagnostics["guest_reset_1_qmp_log"] != guestResetQMPLog || !timedLogRead(artifact.Diagnostics["guest_reset_1_log_read"]) ||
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

// Only an uncut read that does not continue the previous one starts a new console log. A tail
// cut inside a multi-byte character is a few bytes shorter, not a new log.
func TestConsoleLogRotated(t *testing.T) {
	long := strings.Repeat("é", 40<<10)
	cut := redactBrokerLogTail(long + "boot line\n")
	cutShorter := redactBrokerLogTail("x" + long + "boot\n")
	if len(cutShorter) >= len(cut) {
		t.Fatalf("fixture: later tail is not shorter (%d >= %d)", len(cutShorter), len(cut))
	}
	for _, tc := range []struct {
		name, previous, value string
		want                  bool
	}{
		{"first read", "", "boot\n", false},
		{"log grows", "boot\n", "boot\nkernel line\n", false},
		{"same read", "boot\n", "boot\n", false},
		{"Incus starts a new log", "boot\nkernel line\n", "new boot\n", true},
		{"new log after a long one", cut, "new boot\n", true},
		{"cut tail moves", cut, cutShorter, false},
		{"log reaches the cut", "boot\n", cut, false},
	} {
		if got := consoleLogRotated(tc.previous, tc.value); got != tc.want {
			t.Errorf("%s: consoleLogRotated = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A builder incident, the only one a manual refresh writes, keeps each guest reset's evidence.
func TestBuilderIncidentKeepsGuestResetEvidence(t *testing.T) {
	cfg := fixtureConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	project := cfg.Project + "-builder"
	owner, key := strings.Repeat("a", 32), strings.Repeat("b", 64)
	registry := ImageRegistry{SchemaVersion: 1, Owner: owner, Build: &BaseBuild{Key: key, Environment: EnvironmentPair, Project: project,
		IncidentSlot: LeaseSlot{SlotID: "slot-000"},
		Failure: &readinessFailure{Project: project, VM: "e2e-base-1", Phase: "guest-toolchain", Budget: time.Second,
			StartedAt: time.Now(), ObservedAt: time.Now(), LastProbe: "error_kind=command_error exit_code=255"}}}
	runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		command := strings.Join(args, " ")
		switch command {
		case "project list --format csv -c n":
			return []byte(project), nil, nil
		case "project get " + project + " user.subyard.managed":
			return []byte(managedMarker), nil, nil
		case "project get " + project + " user.subyard.base_owner":
			return []byte(owner), nil, nil
		case "list --project " + project + " -f csv -c n":
			return []byte("e2e-base-1"), nil, nil
		case "config get e2e-base-1 user.subyard.managed --project " + project:
			return []byte(managedMarker), nil, nil
		case "config get e2e-base-1 user.subyard.base_owner --project " + project:
			return []byte(owner), nil, nil
		case "config get e2e-base-1 user.subyard.base_key --project " + project:
			return []byte(key), nil, nil
		}
		if strings.HasPrefix(command, "exec e2e-base-1 --project "+project+" -- sh -c ") {
			return []byte(builderGuestLogFixture), nil, nil
		}
		return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "not in fixture"}
	}}
	recorder := EventRecorder{StateDir: cfg.StateDir, Source: "yard-source"}
	rt := Runtime{Config: cfg, Runner: runner, Events: &recorder}
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		t.Fatal(err)
	}
	resets := []error{
		&guestResetEvidence{vm: "e2e-base-1", step: "base recipe", reset: 1, sections: map[string]string{
			"guest_reset_1_qmp_log": guestResetQMPLog, "guest_reset_1_console_watch": strings.Repeat("c", 3*guestResetSection)}},
		&guestResetEvidence{vm: "e2e-base-1", step: "base recipe", reset: 2, sections: map[string]string{
			"guest_reset_2_state": "STOPPED"}},
	}
	buildErr := errors.Join(&guestToolchainError{cause: &CommandError{Name: "incus", ExitCode: 255}},
		errors.Join(resets[0], errors.New("recovery")), resets[1])
	if err := rt.captureBuilderFailure(context.Background(), &registry, buildErr); err != nil {
		t.Fatal(err)
	}
	batch, err := recorder.Export()
	if err != nil || len(batch.Incidents) != 1 {
		t.Fatalf("builder incident = %+v %v", batch.Incidents, err)
	}
	diagnostics := batch.Incidents[0].Diagnostics
	watch := diagnostics["guest_reset_1_console_watch"]
	if diagnostics["guest_reset_1_qmp_log"] != guestResetQMPLog || diagnostics["guest_reset_2_state"] != "STOPPED" ||
		len(watch) > guestResetSection+len(consoleTailOmitted) || !strings.HasPrefix(watch, consoleTailOmitted) {
		t.Fatalf("builder incident lost or did not bound the guest reset evidence: %d bytes of watch, sections %v",
			len(watch), slices.Sorted(maps.Keys(diagnostics)))
	}
}

// A paused watch makes no console reads, so Incus's start and stop never meet its operation lock.
func TestConsoleWatchPauseWaitsForReadInFlight(t *testing.T) {
	cfg := fixtureConfig(t)
	var mu sync.Mutex
	paused, reads := false, 0
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		mu.Lock()
		reads++
		if paused {
			t.Error("console read while paused")
		}
		mu.Unlock()
		select {
		case entered <- struct{}{}:
			<-release
		default:
		}
		return []byte("boot\n"), nil, nil
	}}
	rt := &Runtime{Config: cfg, Runner: runner}
	watch := rt.watchConsole(context.Background(), "e2e-vm-1", time.Millisecond)
	defer watch.end()
	<-entered
	done := make(chan struct{})
	go func() {
		watch.pause()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("pause returned before the read in flight ended")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-done
	mu.Lock()
	paused, before := true, reads
	mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	paused, after := false, reads
	mu.Unlock()
	if watch.resume(); after != before {
		t.Fatalf("reads while paused: %d -> %d", before, after)
	}
	for watch.peek() == "" {
		time.Sleep(time.Millisecond)
	}
}

// A QMP log longer than the section and event budgets keeps its newest part, and the read time
// and VM state survive both cuts.
func TestGuestResetLogReadSurvivesTailCuts(t *testing.T) {
	cfg := fixtureConfig(t)
	vm := cfg.vm(1)
	long := strings.Repeat("[2026-12-06T11:49:20Z] Event: {\"event\": \"RTC_CHANGE\"}\n", 2*guestResetSection/48) + guestResetQMPLog
	runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		command := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(command, "list "+vm):
			return []byte(vm + ",STOPPED\n"), nil, nil
		case strings.Contains(command, "/logs/qemu.qmp.log?project="):
			return []byte(long), nil, nil
		}
		return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "not in fixture"}
	}}
	rt := &Runtime{Config: cfg, Runner: runner, Now: func() time.Time { return time.Unix(1_796_557_766, 0) }}
	guard := &guestResetGuard{runtime: rt, vm: vm, resets: 1}
	evidence := guard.capture(context.Background(), "base recipe")
	sections := guestResetSections(evidence)
	summary := evidence.summary()
	want := "QMP and QEMU logs read 2026-12-06T11:49:26Z with the VM STOPPED; Incus starts new logs when it starts the VM again"
	qmp := sections["guest_reset_1_qmp_log"]
	if len(long) <= guestResetSection || sections["guest_reset_1_log_read"] != want ||
		!strings.HasPrefix(qmp, consoleTailOmitted) || !strings.HasSuffix(qmp, guestResetQMPLog) ||
		!strings.Contains(summary, "== guest_reset_1_log_read\n"+want+"\n") ||
		!strings.Contains(summary, "== guest_reset_1_qmp_log\n"+consoleTailOmitted) {
		t.Fatalf("log read time lost or QMP log not tailed: sections %q\nsummary %q", sections["guest_reset_1_log_read"], summary)
	}
}
