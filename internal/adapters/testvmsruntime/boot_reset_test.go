package testvmsruntime

import (
	"context"
	"errors"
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
	event := func(name, data string) string {
		return `[2026-12-06T07:00:14Z] Event: {"timestamp": {"seconds": 1, "microseconds": 2}, "event": "` + name + `"` + data + "}\n"
	}
	reset := event("RESET", `, "data": {"guest": false, "reason": "host-qmp-system-reset"}`)
	resume := event("RESUME", "")
	quit := event("SHUTDOWN", `, "data": {"guest": false, "reason": "host-qmp-quit"}`)
	for _, tc := range []struct {
		name, log string
		want      bool
	}{
		{"incus quits at its boot reset", bootResetQMPLog, true},
		{"quit without resume", reset + quit, true},
		{"guest poweroff", reset + resume + event("SHUTDOWN", `, "data": {"guest": true, "reason": "guest-shutdown"}`), false},
		{"guest ran before the quit", reset + resume + event("NIC_RX_FILTER_CHANGED", `, "data": {"path": "/x"}`) + quit, false},
		{"guest reboot", reset + resume + event("RESET", `, "data": {"guest": true, "reason": "guest-reset"}`) + quit, false},
		{"guest panic", reset + resume + event("GUEST_PANICKED", `, "data": {"action": "pause"}`) + quit, false},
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
		stopsAfterStart int
		qmpLog          string
		restartProbe    bool
		wantStarts      int
		wantReady       bool
	}{
		{name: "one race", stopsAfterStart: 0, qmpLog: bootResetQMPLog, restartProbe: true, wantStarts: 1, wantReady: true},
		{name: "repeated race", stopsAfterStart: 1, qmpLog: bootResetQMPLog, restartProbe: true, wantStarts: 2, wantReady: true},
		{name: "restarts are bounded", stopsAfterStart: 99, qmpLog: bootResetQMPLog, restartProbe: true, wantStarts: bootResetRestarts},
		{name: "guest poweroff is not restarted", qmpLog: strings.Replace(bootResetQMPLog,
			`"guest": false, "reason": "host-qmp-quit"`, `"guest": true, "reason": "guest-shutdown"`, 1), restartProbe: true},
		{name: "log collection does not restart", qmpLog: bootResetQMPLog},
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
				case strings.HasPrefix(command, "start "+vm):
					commands = append(commands, command)
					starts++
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
			for range tc.wantStarts {
				want = append(want, "config set "+vm+" volatile.apply_template=create --project "+cfg.Project,
					"start "+vm+" --project "+cfg.Project)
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
