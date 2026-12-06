package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

const bootResetQMPLog = `[2026-12-06T07:00:13Z] QUERY: {"execute":"system_reset","id":20}
[2026-12-06T07:00:13Z] Event: {"timestamp": {"seconds": 1796540413, "microseconds": 856008}, "event": "RESET", "data": {"guest": false, "reason": "host-qmp-system-reset"}}
[2026-12-06T07:00:13Z] REPLY: {"return": {}, "id": 20}

[2026-12-06T07:00:13Z] QUERY: {"execute":"cont","id":23}
[2026-12-06T07:00:13Z] Event: {"timestamp": {"seconds": 1796540413, "microseconds": 856859}, "event": "RESUME"}
[2026-12-06T07:00:13Z] REPLY: {"return": {}, "id": 23}

[2026-12-06T07:00:13Z] QUERY: {"execute":"quit","id":25}
[2026-12-06T07:00:13Z] Event: {"timestamp": {"seconds": 1796540413, "microseconds": 876230}, "event": "SHUTDOWN", "data": {"guest": false, "reason": "host-qmp-quit"}}
[2026-12-06T07:00:13Z] REPLY: {"return": {}, "id": 25}
`

func TestIncusBootResetStop(t *testing.T) {
	// event stamps a QMP event the given milliseconds after the reset.
	event := func(milliseconds int64, name, data string) string {
		return fmt.Sprintf(`[2026-12-06T07:00:14Z] Event: {"timestamp": {"seconds": %d, "microseconds": %d}, "event": "%s"%s}`+"\n",
			1_796_540_413+milliseconds/1000, milliseconds%1000*1000, name, data)
	}
	reset := event(0, "RESET", `, "data": {"guest": false, "reason": "host-qmp-system-reset"}`)
	resume := event(1, "RESUME", "")
	quitAt := func(milliseconds int64) string {
		return event(milliseconds, "SHUTDOWN", `, "data": {"guest": false, "reason": "host-qmp-quit"}`)
	}
	quit := quitAt(20)
	for _, tc := range []struct {
		name, log string
		want      bool
	}{
		{"incus quits at its boot reset", bootResetQMPLog, true},
		{"quit at the window edge", reset + resume + quitAt(1000), true},
		{"slow quit is an early forced stop", reset + resume + quitAt(1500), false},
		{"quit without resume", reset + quit, false},
		{"quit before the reset", reset + resume + quitAt(-5), false},
		{"guest poweroff", reset + resume + event(10, "SHUTDOWN", `, "data": {"guest": true, "reason": "guest-shutdown"}`), false},
		{"guest ran before the quit", reset + resume + event(10, "NIC_RX_FILTER_CHANGED", `, "data": {"path": "/x"}`) + quit, false},
		{"guest reboot", reset + resume + event(10, "RESET", `, "data": {"guest": true, "reason": "guest-reset"}`) + quit, false},
		{"guest panic", reset + resume + event(10, "GUEST_PANICKED", `, "data": {"action": "pause"}`) + quit, false},
		{"quit without a boot reset", resume + quit, false},
		{"still running", reset + resume, false},
		{"unparsable event", reset + resume + "[x] Event: {\n" + quit, false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := incusBootResetStop(tc.log); got != tc.want {
				t.Fatalf("incusBootResetStop = %v, want %v", got, tc.want)
			}
		})
	}
}

// Incus 6.0 can stop a new VM at its own boot reset. The agent wait starts it again with its
// create templates restored, a bounded number of times; any other stop keeps the stop verdict.
func TestWaitAgentRestartsVMStoppedAtIncusBootReset(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stopsAfterStart counts the restarts Incus also stops at the boot reset.
		stopsAfterStart    int
		qmpLog             string
		restartProbe       bool
		failSet, failStart bool
		wantSets           int
		wantStarts         int
		wantReady          bool
	}{
		{name: "one race", stopsAfterStart: 0, qmpLog: bootResetQMPLog, restartProbe: true, wantStarts: 1, wantReady: true},
		{name: "repeated race", stopsAfterStart: 1, qmpLog: bootResetQMPLog, restartProbe: true, wantStarts: 2, wantReady: true},
		{name: "restarts are bounded", stopsAfterStart: 99, qmpLog: bootResetQMPLog, restartProbe: true, wantStarts: bootResetRestarts},
		{name: "guest poweroff is not restarted", qmpLog: strings.Replace(bootResetQMPLog,
			`"guest": false, "reason": "host-qmp-quit"`, `"guest": true, "reason": "guest-shutdown"`, 1), restartProbe: true},
		{name: "log collection does not restart", qmpLog: bootResetQMPLog},
		{name: "failed template restore counts", qmpLog: bootResetQMPLog, restartProbe: true, failSet: true, wantSets: bootResetRestarts},
		{name: "failed start counts", qmpLog: bootResetQMPLog, restartProbe: true, failStart: true, wantStarts: bootResetRestarts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.BootTimeout = 5 * time.Minute
			vm := cfg.vm(1)
			now := time.Unix(1_700_000_000, 0)
			running, starts := false, 0
			var commands []string
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch {
				case strings.HasPrefix(command, "exec "+vm):
					if running {
						return nil, nil, nil
					}
					return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "agent unavailable"}
				case strings.HasPrefix(command, "list "+vm):
					state := "STOPPED"
					if running {
						state = "RUNNING"
					}
					return []byte(vm + "," + state + "\n"), nil, nil
				case strings.Contains(command, "/logs/qemu.qmp.log?project="):
					return []byte(tc.qmpLog), nil, nil
				case strings.HasPrefix(command, "query /1.0/instances/"+vm+"?"):
					return []byte(`{"type":"virtual-machine","config":{"user.subyard.managed":"` + managedMarker +
						`"},"devices":{"` + cloudInitDevice + `":{"type":"disk","source":"cloud-init:config"}},` +
						`"expanded_devices":{"` + cloudInitDevice + `":{"type":"disk","source":"cloud-init:config"}}}`), nil, nil
				case strings.HasPrefix(command, "config set "+vm+" volatile.apply_template="):
					commands = append(commands, command)
					if tc.failSet {
						return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "config refused"}
					}
				case strings.HasPrefix(command, "start "+vm):
					commands = append(commands, command)
					starts++
					if tc.failStart {
						return nil, nil, &CommandError{Name: "incus", ExitCode: 1, Message: "start failed"}
					}
					running = starts > tc.stopsAfterStart
				}
				return nil, nil, nil
			}}
			rt := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard,
				Now: func() time.Time { return now },
				Sleep: func(_ context.Context, duration time.Duration) error {
					now = now.Add(duration)
					return nil
				}}
			err := rt.waitAgentReachable(context.Background(), vm, "waiting for "+vm+" Incus agent", nil, tc.restartProbe)
			if starts != tc.wantStarts {
				t.Fatalf("starts = %d, want %d; commands %q", starts, tc.wantStarts, commands)
			}
			var want []string
			for range max(tc.wantStarts, tc.wantSets) {
				want = append(want, "config set "+vm+" volatile.apply_template=create --project "+cfg.Project)
				if !tc.failSet {
					want = append(want, "start "+vm+" --project "+cfg.Project)
				}
			}
			if !slices.Equal(commands, want) {
				t.Fatalf("restart commands = %q, want %q", commands, want)
			}
			if tc.wantReady {
				if err != nil {
					t.Fatalf("restarted VM did not become ready: %v", err)
				}
				return
			}
			var failure *readinessFailure
			if !errors.As(err, &failure) || !failure.stoppedDuringBoot() {
				t.Fatalf("wait error = %v, want the stopped-during-boot verdict", err)
			}
		})
	}
}
