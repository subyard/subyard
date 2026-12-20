package incusqmp

import (
	"strings"
	"testing"
	"time"
)

// Recorded from Incus 6.0.7 (Zabbly 202612191735): a guest `systemctl reboot` during the first
// boot of a VM created from an image; incusd then logged "Instance is busy running a restart
// operation" and the VM stayed STOPPED.
const lostRebootLog = `[2026-12-19T22:41:44Z] QUERY: {"execute":"cont","id":11}
[2026-12-19T22:41:44Z] Event: {"timestamp": {"seconds": 1797720104, "microseconds": 958708}, "event": "RESET", "data": {"guest": false, "reason": "host-qmp-system-reset"}}
[2026-12-19T22:41:44Z] Event: {"timestamp": {"seconds": 1797720104, "microseconds": 960483}, "event": "RESUME"}
[2026-12-19T22:41:51Z] Event: {"timestamp": {"seconds": 1797720111, "microseconds": 31671}, "event": "RTC_CHANGE", "data": {"offset": -1, "qom-path": "/machine/unattached/device[3]/rtc"}}
[2026-12-19T22:42:39Z] Event: {"timestamp": {"seconds": 1797720159, "microseconds": 155404}, "event": "NIC_RX_FILTER_CHANGED", "data": {"name": "dev-incus_eth0", "path": "/machine/peripheral/dev-incus_eth0/virtio-backend"}}
[2026-12-19T22:42:46Z] QUERY: {"execute":"query-status","id":121}
[2026-12-19T22:42:46Z] REPLY: {"return": {"status": "running", "running": true}, "id": 121}

[2026-12-19T22:42:47Z] Event: {"timestamp": {"seconds": 1797720167, "microseconds": 451391}, "event": "RESET", "data": {"guest": true, "reason": "guest-reset"}}
[2026-12-19T22:42:47Z] QUERY: {"execute":"quit","id":124}
[2026-12-19T22:42:47Z] Event: {"timestamp": {"seconds": 1797720167, "microseconds": 455813}, "event": "SHUTDOWN", "data": {"guest": false, "reason": "host-qmp-quit"}}
[2026-12-19T22:42:47Z] REPLY: {"return": {}, "id": 124}
`

func TestGuestResetStop(t *testing.T) {
	head, _, _ := strings.Cut(lostRebootLog, `[2026-12-19T22:42:47Z] Event`)
	// Recorded endings of the same build: a guest poweroff and a forced host stop.
	poweroff := `[2026-12-19T22:49:22Z] Event: {"timestamp": {"seconds": 1797720562, "microseconds": 397728}, "event": "SHUTDOWN", "data": {"guest": true, "reason": "guest-shutdown"}}` + "\n"
	hostStop := `[2026-12-19T22:49:20Z] Event: {"timestamp": {"seconds": 1797720560, "microseconds": 798568}, "event": "SHUTDOWN", "data": {"guest": false, "reason": "host-qmp-quit"}}` + "\n"
	guestReset := `[2026-12-19T22:42:47Z] Event: {"timestamp": {"seconds": 1797720167, "microseconds": 451391}, "event": "RESET", "data": {"guest": true, "reason": "guest-reset"}}` + "\n"
	lateQuit := `[2026-12-19T22:42:49Z] Event: {"timestamp": {"seconds": 1797720169, "microseconds": 451391}, "event": "SHUTDOWN", "data": {"guest": false, "reason": "host-qmp-quit"}}` + "\n"
	for _, tc := range []struct {
		name, log string
		want      bool
	}{
		{"reboot lost by Incus", lostRebootLog, true},
		{"reboot served in place", head + guestReset, false},
		{"guest poweroff", head + poweroff, false},
		{"host stop", head + hostStop, false},
		{"host stop after a reboot", head + guestReset + lateQuit, false},
		{"unparsable ending", lostRebootLog + "[x] Event: {\n", false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, ok := GuestResetStop(tc.log)
			if ok != tc.want {
				t.Fatalf("GuestResetStop = %v, want %v", ok, tc.want)
			}
			if ok && (!run.StartedAt.Equal(time.Unix(1797720104, 958708000)) || !run.StoppedAt.Equal(time.Unix(1797720167, 455813000))) {
				t.Errorf("run = %+v", run)
			}
		})
	}
}
