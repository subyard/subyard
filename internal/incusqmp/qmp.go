// Package incusqmp reads the QMP log Incus keeps for the current QEMU run of a VM
// (logs/qemu.qmp.log); Incus starts the log afresh with every start.
package incusqmp

import (
	"encoding/json"
	"strings"
	"time"
)

// Event is one QMP event of the log. Valid is false for an event line that does not parse.
type Event struct {
	At     time.Time
	Name   string
	Guest  bool
	Reason string
	Valid  bool
}

// Events returns the log's events in order.
func Events(log string) []Event {
	var events []Event
	for line := range strings.SplitSeq(log, "\n") {
		_, payload, found := strings.Cut(line, "] Event: ")
		if !found {
			continue
		}
		var event struct {
			Timestamp struct{ Seconds, Microseconds int64 }
			Event     string
			Data      struct {
				Guest  bool
				Reason string
			}
		}
		if json.Unmarshal([]byte(payload), &event) != nil {
			events = append(events, Event{})
			continue
		}
		events = append(events, Event{
			At:   time.Unix(event.Timestamp.Seconds, event.Timestamp.Microseconds*int64(time.Microsecond)),
			Name: event.Event, Guest: event.Data.Guest, Reason: event.Data.Reason, Valid: true,
		})
	}
	return events
}

// guestResetQuitWindow bounds the quit after the guest reset: Incus quits QEMU from its reset
// handler within milliseconds, while a host stop that meets a reboot comes later.
const guestResetQuitWindow = time.Second

// Run is one QEMU run: its first event and its stop.
type Run struct{ StartedAt, StoppedAt time.Time }

// GuestResetStop says the log ends in Incus quitting QEMU at a guest reset: a guest reset,
// then the host quit within guestResetQuitWindow. Incus serves such a reset by stopping the VM
// and starting it again; when that start fails, the VM stays STOPPED with this log. A guest
// poweroff, a host stop or an unparsable ending is no such stop.
func GuestResetStop(log string) (Run, bool) {
	events := Events(log)
	if len(events) < 2 {
		return Run{}, false
	}
	reset, quit := events[len(events)-2], events[len(events)-1]
	if !reset.Valid || !quit.Valid ||
		reset.Name != "RESET" || !reset.Guest || reset.Reason != "guest-reset" ||
		quit.Name != "SHUTDOWN" || quit.Guest || quit.Reason != "host-qmp-quit" ||
		quit.At.Before(reset.At) || quit.At.Sub(reset.At) > guestResetQuitWindow {
		return Run{}, false
	}
	run := Run{StoppedAt: quit.At}
	if events[0].Valid {
		run.StartedAt = events[0].At
	}
	return run, true
}
