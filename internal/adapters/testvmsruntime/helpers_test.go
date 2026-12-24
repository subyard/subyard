package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
)

// Fixture entry points over the state transitions the broker uses.

func (rt *Runtime) measureDiskBudgetUsage(ctx context.Context, poolUsed uint64, incusRoot string) (uint64, error) {
	cache, err := rt.measureCache(ctx, incusRoot)
	if err != nil {
		return 0, err
	}
	return rt.combineDiskBudgetUsage(ctx, poolUsed, incusRoot, cache)
}

func readHostBrokerEvents(path string, lines int, slotID string) ([]BrokerEvent, error) {
	reader := HostBrokerEventReader{Path: path, SlotID: slotID}
	return reader.Read(lines)
}

func (store LeaseStore) AcquireV2Slot(
	clientID, fingerprint, yard, project, run, purpose, slotID string,
) (LeaseGrant, error) {
	number, err := slotNumber(slotID, store.SlotCount)
	if err != nil || slotID != fmt.Sprintf("slot-%03d", number) {
		return LeaseGrant{}, fmt.Errorf("%w: %q", ErrInvalidSlot, slotID)
	}
	context := LeaseContext{
		SchemaVersion: LeaseAttributionSchemaVersion,
		Yard:          yard, Project: project, Run: run, Purpose: purpose,
	}
	if err := validateLeaseContext(context); err != nil {
		return LeaseGrant{}, err
	}
	return store.acquireSlot(
		clientID, fingerprint, contextDisplayLabel(context), purpose, &context, slotID, nil,
	)
}

func (store LeaseStore) BeginDrainSlot(slotID, reason string) error {
	return store.withLock(true, func(pool *LeasePool) error {
		slot, err := findSlot(pool, slotID)
		if err != nil {
			return err
		}
		switch slot.State {
		case SlotAvailable:
			return nil
		case SlotHeld, SlotProvisioning:
			slot.State = SlotDraining
			slot.FailureReason = boundedReason(reason)
			return nil
		case SlotDraining:
			return nil
		default:
			return fmt.Errorf("slot %s is %s", slotID, slot.State)
		}
	})
}

func (store LeaseStore) BeginRecovery(slotID string) error {
	_, _, err := store.BeginScheduledRecovery(slotID, true)
	if !errors.Is(err, ErrCorruptLeaseState) {
		return err
	}
	return store.rebuildCorruptPoolForRecovery(slotID)
}

func (runtime *Runtime) HandleQuarantine(
	ctx context.Context,
	store LeaseStore,
	slotID string,
	cause error,
) error {
	runtime.prepareDefaults()
	if _, err := slotNumber(slotID, runtime.Config.SlotCount); err != nil {
		return err
	}
	return withFileLock(runtime.slotLifecycleLock(slotID), func() error {
		return runtime.handleQuarantineLocked(ctx, store, slotID, cause)
	})
}
