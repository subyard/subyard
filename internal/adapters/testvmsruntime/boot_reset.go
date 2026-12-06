package testvmsruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Incus resets a new VM before its first `cont` so the firmware sees the hot-plugged boot
// devices. The first boot of an instance created from an image renders its create templates
// and so needs a full restart on reset. Incus 6.0 handles its own reset event asynchronously:
// when the handler runs after start has marked the QMP monitor initialized, it treats the reset
// as a host stop and quits QEMU before the guest runs (lxc/incus#3166, fixed in Incus 7 only).
// The VM then stays STOPPED with an empty console. Nothing in the guest ran, so starting it
// again with its create templates restored repeats the same first boot.
const (
	bootResetRestarts = 2
	bootResetTemplate = "create"
	bootResetQMPRead  = 5 * time.Second
	// The observed race quits QEMU about 20 ms after the reset; a forced stop during
	// firmware or early kernel comes later and leaves the same events.
	bootResetQuitWindow = time.Second
)

// incusBootResetStop says the QMP log ends in a stop of Incus's own boot reset: the host
// reset, then only RESUME, then the host quit within bootResetQuitWindow of the reset.
// Any other event means the guest ran; a later quit is an ordinary early stop.
func incusBootResetStop(qmpLog string) bool {
	var resetAt time.Time
	resumed := false
	for line := range strings.SplitSeq(qmpLog, "\n") {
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
			resetAt = time.Time{}
			continue
		}
		at := time.Unix(event.Timestamp.Seconds, event.Timestamp.Microseconds*int64(time.Microsecond))
		switch {
		case event.Event == "RESET" && !event.Data.Guest && event.Data.Reason == "host-qmp-system-reset":
			resetAt, resumed = at, false
		case !resetAt.IsZero() && event.Event == "RESUME":
			resumed = true
		case !resetAt.IsZero() && event.Event == "SHUTDOWN":
			return resumed && !event.Data.Guest && event.Data.Reason == "host-qmp-quit" &&
				!at.Before(resetAt) && at.Sub(resetAt) <= bootResetQuitWindow
		default:
			resetAt = time.Time{}
		}
	}
	return false
}

// restartAfterBootReset starts vm again when Incus stopped it at its own boot reset.
// It reports whether it attempted a restart.
func (runtime *Runtime) restartAfterBootReset(ctx context.Context, vm string, attempt int) (bool, error) {
	cfg := runtime.Config
	readCtx, cancel := context.WithTimeout(ctx, bootResetQMPRead)
	qmpLog, err := runtime.incus(readCtx, "query",
		"/1.0/instances/"+url.PathEscape(vm)+"/logs/qemu.qmp.log?project="+url.QueryEscape(cfg.Project))
	cancel()
	if err != nil || !incusBootResetStop(qmpLog) {
		return false, nil
	}
	fmt.Fprintf(runtime.Stdout,
		"  [ .. ] Incus stopped %s at its own boot reset before the guest ran; starting it again (%d/%d)\n",
		vm, attempt, bootResetRestarts)
	if _, err := runtime.incus(ctx, "config", "set", vm, "volatile.apply_template="+bootResetTemplate,
		"--project", cfg.Project); err != nil {
		return true, err
	}
	return true, runtime.startVM(ctx, vm)
}
