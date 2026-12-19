package testvmsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/incusqmp"
	"github.com/Subyard/Subyard/internal/safefs"
)

// Incus serves some guest reboots by stopping the VM and starting it again; some Incus 6.0
// builds fail that start ("Instance is busy running a restart operation") and leave the VM
// STOPPED although its guest asked for a reboot. The reaper starts such a VM of a held lease
// again. It waits guestResetSettle after the stop so it never races Incus's own start, and
// it gives up after guestResetRestartLimit restarts whose guests ran shorter than
// guestResetStableRun, which bounds a guest that resets itself in a loop.
const (
	guestResetSettle       = 30 * time.Second
	guestResetRestartLimit = 3
	guestResetStableRun    = 10 * time.Minute
)

// guestResetRestarts counts the restarts of one lease's VMs; another lease starts afresh.
type guestResetRestarts struct {
	ResourceGeneration uint64                        `json:"resource_generation"`
	LeaseEpoch         uint64                        `json:"lease_epoch"`
	VMs                map[string]guestResetVMRecord `json:"vms"`
}

type guestResetVMRecord struct {
	Restarts int `json:"restarts"`
	// LastStop is the stop of the last restart. A failed start leaves the same log, so only a
	// new stop after a long run resets the count.
	LastStop time.Time `json:"last_stop,omitzero"`
	// RefusedStop is the stop the limit already refused, so the refusal is recorded once.
	RefusedStop time.Time `json:"refused_stop,omitzero"`
}

// restartGuestResetStops starts the VMs of held leases that a guest reset left STOPPED.
// A stop younger than guestResetSettle is checked again within the same tick.
func (runtime *Runtime) restartGuestResetStops(ctx context.Context, store LeaseStore) error {
	pool, err := store.Status()
	if err != nil {
		return err
	}
	var result error
	var pending []string
	var wait time.Duration
	for _, slot := range pool.Slots {
		if slot.State != SlotHeld || slot.Environment == nil {
			continue
		}
		settle, err := runtime.restartSlotGuestResets(ctx, store, slot.SlotID)
		result = errors.Join(result, err)
		if settle > 0 {
			pending, wait = append(pending, slot.SlotID), max(wait, settle)
		}
	}
	if len(pending) == 0 || runtime.Sleep(ctx, wait) != nil {
		return result
	}
	for _, slotID := range pending {
		_, err := runtime.restartSlotGuestResets(ctx, store, slotID)
		result = errors.Join(result, err)
	}
	return result
}

// restartSlotGuestResets acts under the slot's lifecycle lock, so release and recovery never
// see a VM it starts. It returns how long a too recent stop still has to settle.
func (runtime *Runtime) restartSlotGuestResets(
	ctx context.Context, store LeaseStore, slotID string,
) (time.Duration, error) {
	number, err := slotNumber(slotID, runtime.Config.SlotCount)
	if err != nil {
		return 0, err
	}
	var settle time.Duration
	err = withFileLock(runtime.slotLifecycleLock(slotID), func() error {
		slot, err := storeSlot(store, slotID)
		if err != nil || slot.State != SlotHeld || slot.Environment == nil {
			return err
		}
		child := runtime.slotRuntime(number, "")
		child.Config = child.Config.withEnvironment(*slot.Environment)
		if child.Config.systemContainer() {
			return nil
		}
		var result error
		for index := 1; index <= child.Config.guestCount(); index++ {
			wait, err := runtime.restartGuestResetStop(ctx, child, slot, child.Config.vm(index))
			settle, result = max(settle, wait), errors.Join(result, err)
		}
		return result
	})
	return settle, err
}

// restartGuestResetStop starts vm when its QMP log shows Incus quit it at a guest reset.
// A running VM, an unreadable state or log, and any other stop are left alone.
func (runtime *Runtime) restartGuestResetStop(
	ctx context.Context, child *Runtime, slot LeaseSlot, vm string,
) (time.Duration, error) {
	project := child.Config.Project
	state, err := instanceColumn(ctx, child.incus, project, vm, "s")
	if err != nil || strings.TrimSpace(state) != "STOPPED" {
		return 0, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, bootResetQMPRead)
	qmpLog, err := child.incus(readCtx, "query",
		"/1.0/instances/"+url.PathEscape(vm)+"/logs/qemu.qmp.log?project="+url.QueryEscape(project))
	cancel()
	if err != nil {
		return 0, nil
	}
	run, ok := incusqmp.GuestResetStop(qmpLog)
	if !ok {
		return 0, nil
	}
	if age := runtime.Now().Sub(run.StoppedAt); age < guestResetSettle {
		return guestResetSettle - max(age, 0), nil
	}
	path := filepath.Join(runtime.Config.StateDir, "guest-reset", slot.SlotID+".json")
	restarts, err := readGuestResetRestarts(path, slot)
	if err != nil {
		return 0, err
	}
	record := restarts.VMs[vm]
	if !record.LastStop.Equal(run.StoppedAt) && !run.StartedAt.IsZero() &&
		run.StoppedAt.Sub(run.StartedAt) >= guestResetStableRun {
		record.Restarts = 0
	}
	event := BrokerEvent{
		Kind: "guest.reset-restart", SlotID: slot.SlotID,
		ResourceGeneration: slot.ResourceGeneration, LeaseEpoch: slot.LeaseEpoch,
		Context: leaseContextFromSlot(slot), agentClientID: slot.ClientID,
	}
	if record.Restarts >= guestResetRestartLimit {
		if record.RefusedStop.Equal(run.StoppedAt) {
			return 0, nil
		}
		record.RefusedStop = run.StoppedAt
		restarts.VMs[vm] = record
		event.Kind = "guest.reset-restart-refused"
		event.Error = fmt.Sprintf("%s stopped at a guest reset again after %d restarts; left stopped",
			vm, record.Restarts)
		fmt.Fprintf(runtime.Stdout, "  [warn] %s\n", event.Error)
		_, recordErr := runtime.eventRecorder().Record(event)
		return 0, errors.Join(writeGuestResetRestarts(path, restarts), recordErr)
	}
	record.Restarts++
	record.LastStop = run.StoppedAt
	restarts.VMs[vm] = record
	// The count is durable before the start, so an interrupted tick cannot restart without bound.
	if err := writeGuestResetRestarts(path, restarts); err != nil {
		return 0, err
	}
	fmt.Fprintf(runtime.Stdout,
		"  [ .. ] Incus left %s stopped at its guest's reset; starting it again (%d/%d)\n",
		vm, record.Restarts, guestResetRestartLimit)
	// A failed start is the event's finding; the next tick tries again within the limit.
	if _, err := child.incus(ctx, "start", vm, "--project", project); err != nil {
		event.Kind, event.Error = "guest.reset-restart-failed", err.Error()
		fmt.Fprintf(runtime.Stdout, "  [warn] starting %s failed: %v\n", vm, err)
	}
	_, err = runtime.eventRecorder().Record(event)
	return 0, err
}

// readGuestResetRestarts reads slot's counts; a missing, unparsable or other lease's record
// starts afresh.
func readGuestResetRestarts(path string, slot LeaseSlot) (guestResetRestarts, error) {
	fresh := guestResetRestarts{
		ResourceGeneration: slot.ResourceGeneration, LeaseEpoch: slot.LeaseEpoch,
		VMs: map[string]guestResetVMRecord{},
	}
	payload, err := safefs.ReadRegular(path, safefs.ReadOptions{MaxBytes: 64 << 10})
	if errors.Is(err, os.ErrNotExist) {
		return fresh, nil
	}
	if err != nil {
		return fresh, err
	}
	var stored guestResetRestarts
	if json.Unmarshal(payload, &stored) != nil || stored.VMs == nil ||
		stored.ResourceGeneration != slot.ResourceGeneration || stored.LeaseEpoch != slot.LeaseEpoch {
		return fresh, nil
	}
	return stored, nil
}

func writeGuestResetRestarts(path string, restarts guestResetRestarts) error {
	payload, err := json.Marshal(restarts)
	if err != nil {
		return err
	}
	return safefs.WriteFile(path, append(payload, '\n'), safefs.Options{
		Mode: 0o600, ParentMode: 0o700, TempPattern: "." + filepath.Base(path) + ".*",
	})
}
