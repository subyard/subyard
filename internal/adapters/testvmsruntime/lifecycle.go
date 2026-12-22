package testvmsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/Subyard/Subyard/internal/domain"
)

const (
	// VM disks are thin-provisioned; preserve real host headroom instead of summing virtual maxima.
	HostReserveBytes = uint64(5 * 1024 * 1024 * 1024)

	// Keep best-effort trim below the facade request lifetime so verified stop retains its budget.
	retainedGuestTrimTimeout      = 15 * time.Second
	retainedGuestTrimTotalTimeout = 30 * time.Second
	// Guest-agent cleanup must not prevent native stop when the agent is unresponsive.
	guestLeaseCleanupTimeout = 5 * time.Second
)

func (runtime *Runtime) AcquireSlot(
	ctx context.Context, store LeaseStore, grant LeaseGrant, publicKey string,
) (LeaseGrant, error) {
	runtime.prepareDefaults()
	slot, err := slotNumber(grant.SlotID, runtime.Config.SlotCount)
	if err != nil {
		return grant, err
	}
	acquired := grant
	err = withFileLock(runtime.slotLifecycleLock(grant.SlotID), func() error {
		var acquireErr error
		acquired, acquireErr = runtime.acquireSlotLocked(ctx, store, grant, publicKey, slot)
		return acquireErr
	})
	return acquired, err
}

func (runtime *Runtime) acquireSlotLocked(
	ctx context.Context,
	store LeaseStore,
	grant LeaseGrant,
	publicKey string,
	slot int,
) (LeaseGrant, error) {
	child := runtime.slotRuntime(slot, publicKey)
	if grant.Environment == nil {
		return grant, errors.New("explicit disposable environment is required")
	}
	child.Config = child.Config.withEnvironment(*grant.Environment)
	child.allocation = &LeaseIdentity{SlotID: grant.SlotID, ResourceGeneration: grant.ResourceGeneration, LeaseEpoch: grant.LeaseEpoch}
	stored, err := storeSlot(store, grant.SlotID)
	if err != nil {
		return grant, err
	}
	if agentLogClientID.MatchString(stored.ClientID) {
		child.agentLogOwner, child.agentLogClient = capabilityDigest(stored.ClientID), stored.ClientID
	}
	if stored.LegacyRetained {
		exists, err := child.projectPresence(ctx)
		if err != nil {
			return grant, err
		}
		if exists {
			if err := child.requireProjectMarker(ctx); err != nil {
				return grant, err
			}
			names, err := child.projectInstances(ctx)
			if err != nil {
				return grant, err
			}
			if len(names) != 0 {
				return grant, ErrLegacyRetained
			}
		}
		if err := store.mutateOwned(grant, func(slot *LeaseSlot, _ time.Time) error { slot.LegacyRetained = false; return nil }); err != nil {
			return grant, err
		}
	}
	grant, err = runtime.prepareEnvironment(ctx, store, grant, child)
	if err != nil {
		return grant, err
	}
	if err := child.ensureSlotNetwork(ctx); err != nil {
		return grant, err
	}
	if err := child.provisionPair(ctx); err != nil {
		return grant, err
	}
	// Optimized drivers may materialize their native image cache during init.
	// This check occurs before opening forwarding or returning a held grant.
	if err := runtime.checkCacheBudget(ctx); err != nil {
		return grant, errors.New("working image cache exceeds budget or cannot be measured")
	}
	for selector := 1; selector <= child.Config.guestCount(); selector++ {
		if err := child.installLeaseContext(ctx, child.Config.vm(selector), grant); err != nil {
			return grant, err
		}
	}
	grant.DataUser = child.Config.AgentUser
	for selector := 1; selector <= child.Config.guestCount(); selector++ {
		vm := child.Config.vm(selector)
		address, err := child.vmIP(ctx, vm)
		if err != nil {
			return grant, err
		}
		key, err := child.guestHostKey(ctx, vm)
		if err != nil {
			return grant, err
		}
		keyType, keyBlob, ok := strings.Cut(key, " ")
		if !ok {
			return grant, errors.New("invalid guest host key")
		}
		grant.Targets = append(grant.Targets, LeaseTarget{
			Selector: selector, Name: vm, Address: address,
			HostKeyType: keyType, HostKeyBlob: keyBlob,
		})
	}
	if err := child.enableAgentAccess(ctx); err != nil {
		return grant, err
	}
	expires, err := store.MarkHeld(grant)
	if err != nil {
		_ = child.stopRetained(ctx)
		return grant, err
	}
	grant.ExpiresAt = expires
	if slot, err := storeSlot(store, grant.SlotID); err == nil {
		runtime.recordObservation(ctx, slot, "baseline")
	}
	return grant, nil
}

func (runtime *Runtime) ensureSlotNetwork(ctx context.Context) error {
	cfg := runtime.Config
	if _, err := runtime.incus(ctx, "network", "show", cfg.Network, "--project", "default"); err != nil {
		// Incus' own bridge filter rules include a UDP checksum rewrite, which
		// kernels refuse from a non-initial user namespace: in an unprivileged
		// yard the whole bridge setup fails with EPERM. The broker firewall
		// isolates slot networks; the provisioner repairs older networks.
		if _, createErr := runtime.incus(ctx, "network", "create", cfg.Network,
			"ipv4.address=auto", "ipv6.address=none", "ipv4.firewall=false",
			"user.subyard.managed="+managedMarker, "--project", "default"); createErr != nil {
			return createErr
		}
	}
	marker, err := runtime.incus(ctx, "network", "get", cfg.Network,
		"user.subyard.managed", "--project", "default")
	if err != nil {
		return err
	}
	if strings.TrimSpace(marker) != managedMarker {
		return fmt.Errorf("network %q exists without the Subyard marker", cfg.Network)
	}
	return nil
}

func (runtime *Runtime) ReleaseSlot(
	ctx context.Context,
	store LeaseStore,
	grant LeaseGrant,
) error {
	runtime.prepareDefaults()
	if _, err := slotNumber(grant.SlotID, runtime.Config.SlotCount); err != nil {
		return err
	}
	// Publish cancellation before waiting for provisioning's physical lifecycle lock.
	if err := store.BeginDrain(grant); err != nil {
		return err
	}
	return withFileLock(
		runtime.slotLifecycleLock(grant.SlotID),
		func() error {
			slot, err := storeSlot(store, grant.SlotID)
			if err != nil {
				return err
			}
			if slot.LeaseEpoch != grant.LeaseEpoch {
				return ErrLeaseLost
			}
			if slot.State == SlotAvailable {
				return nil
			}
			if slot.LeaseID != grant.LeaseID || slot.CapabilityHash != capabilityDigest(grant.Capability) || slot.State != SlotDraining {
				return ErrLeaseLost
			}
			_, _ = runtime.eventRecorder().Record(BrokerEvent{
				Kind:               "lease.release",
				SlotID:             slot.SlotID,
				ResourceGeneration: slot.ResourceGeneration,
				LeaseEpoch:         slot.LeaseEpoch,
				FromState:          SlotHeld,
				ToState:            SlotDraining,
				Context:            leaseContextFromSlot(slot),
				Allocation:         publicResourceAllocation(slot),
				agentClientID:      slot.ClientID,
			})
			return runtime.completeDrain(ctx, store, slot)
		},
	)
}

func (runtime *Runtime) ReapExpired(ctx context.Context, store LeaseStore) error {
	runtime.prepareDefaults()
	pool, err := store.Status()
	if err != nil {
		return err
	}
	var result error
	for _, slot := range pool.Slots {
		if slot.State != SlotDraining {
			continue
		}
		if drainErr := runtime.drainSlot(ctx, store, slot.SlotID); drainErr != nil {
			result = errors.Join(result, drainErr)
		}
	}
	pool, err = store.Status()
	if err != nil {
		return errors.Join(result, err)
	}
	now := runtime.Now().UTC()
	for _, slot := range pool.Slots {
		if !dueForRecovery(slot, now) {
			continue
		}
		if recoveryErr := runtime.RecoverScheduled(
			ctx,
			store,
			slot.SlotID,
			false,
		); recoveryErr != nil {
			result = errors.Join(result, recoveryErr)
		}
	}
	return errors.Join(result, runtime.restartGuestResetStops(ctx, store))
}

func (runtime *Runtime) drainSlot(
	ctx context.Context,
	store LeaseStore,
	slotID string,
) error {
	runtime.prepareDefaults()
	if _, err := slotNumber(slotID, runtime.Config.SlotCount); err != nil {
		return err
	}
	return withFileLock(
		runtime.slotLifecycleLock(slotID),
		func() error {
			slot, err := storeSlot(store, slotID)
			if err != nil {
				return err
			}
			if slot.State != SlotDraining {
				return nil
			}
			return runtime.completeDrain(ctx, store, slot)
		},
	)
}

func (runtime *Runtime) completeDrain(
	ctx context.Context,
	store LeaseStore,
	slot LeaseSlot,
) error {
	if runtime.finishDrain != nil {
		return runtime.finishDrain(ctx, store, slot)
	}
	return runtime.finishDrainingSlot(ctx, store, slot)
}

func (runtime *Runtime) finishDrainingSlot(
	ctx context.Context,
	store LeaseStore,
	slot LeaseSlot,
) error {
	kind := "lease.fence"
	fromState := SlotHeld
	if slot.ReadyAt.IsZero() {
		fromState = SlotProvisioning
	}
	if slot.FailureReason == heartbeatExpiredReason ||
		slot.FailureReason == provisioningExpiredReason {
		kind = "lease.expired"
	}
	_, _ = runtime.eventRecorder().Record(BrokerEvent{
		Kind:               kind,
		SlotID:             slot.SlotID,
		ResourceGeneration: slot.ResourceGeneration,
		LeaseEpoch:         slot.LeaseEpoch,
		FromState:          fromState,
		ToState:            SlotDraining,
		Context:            leaseContextFromSlot(slot),
		Allocation:         publicResourceAllocation(slot),
		agentClientID:      slot.ClientID,
	})
	number, err := slotNumber(slot.SlotID, runtime.Config.SlotCount)
	if err != nil {
		return err
	}
	child := runtime.slotRuntime(number, "")
	child.useLeaseSlot(slot)
	runtime.recordObservation(ctx, slot, "pre_stop")
	started := runtime.Now()
	var evidence stopEvidence
	var stopErr error
	if child.Config.systemContainer() {
		if fenceErr := child.restrictAgentAccess("released"); fenceErr != nil {
			stopErr = &drainStepError{step: "fence-and-stop", err: fenceErr}
		} else if deleteErr := child.deleteAllocation(ctx); deleteErr != nil {
			stopErr = &drainStepError{step: "delete-allocation", err: deleteErr}
		}
	} else {
		evidence, stopErr = child.stopRetainedWithEvidence(ctx)
		if stopErr != nil {
			stopErr = &drainStepError{step: "fence-and-stop", err: stopErr}
		} else if slot.Environment != nil {
			if deleteErr := child.deleteAllocation(ctx); deleteErr != nil {
				stopErr = &drainStepError{step: "delete-allocation", err: deleteErr}
			}
		}
	}
	if evidence.duration = runtime.Now().Sub(started); evidence.duration < 0 {
		evidence.duration = 0
	}
	runtime.recordStopOutcome(slot, evidence, stopErr)
	finishErr := store.FinishDrain(slot.SlotID, stopErr)
	if stopErr == nil {
		if finishErr != nil {
			return finishErr
		}
		_, _ = runtime.eventRecorder().Record(BrokerEvent{
			Kind:               "lease.available",
			SlotID:             slot.SlotID,
			ResourceGeneration: slot.ResourceGeneration,
			LeaseEpoch:         slot.LeaseEpoch,
			FromState:          SlotDraining,
			ToState:            SlotAvailable,
			Context:            leaseContextFromSlot(slot),
			Allocation:         publicResourceAllocation(slot),
			agentClientID:      slot.ClientID,
		})
		return nil
	}
	_, _ = runtime.eventRecorder().Record(BrokerEvent{
		Kind:               "lease.stop_failed",
		SlotID:             slot.SlotID,
		ResourceGeneration: slot.ResourceGeneration,
		LeaseEpoch:         slot.LeaseEpoch,
		FromState:          SlotDraining,
		ToState:            slot.failedDrainState(),
		DurationMS:         evidence.duration.Milliseconds(),
		Error:              stopErr.Error(),
		Step:               failureStep(stopErr),
		Outcome:            failureOutcome(stopErr),
		Context:            leaseContextFromSlot(slot),
		Allocation:         publicResourceAllocation(slot),
		agentClientID:      slot.ClientID,
	})
	if slot.failedDrainState() == SlotDraining {
		return errors.Join(finishErr, stopErr)
	}
	incidentErr := runtime.handleQuarantineLocked(ctx, store, slot.SlotID, stopErr)
	return errors.Join(finishErr, incidentErr, stopErr)
}

func (runtime *Runtime) DrainAll(ctx context.Context, store LeaseStore, reason string) error {
	if err := store.BeginDrainAll(reason); err != nil {
		return err
	}
	return runtime.ReapExpired(ctx, store)
}

func (runtime *Runtime) RevokeExpectedSlot(
	ctx context.Context,
	store LeaseStore,
	expected LeaseIdentity,
) error {
	runtime.prepareDefaults()
	if err := expected.validate(); err != nil {
		return err
	}
	if _, err := slotNumber(expected.SlotID, runtime.Config.SlotCount); err != nil {
		return err
	}
	shouldDrain, err := store.BeginExpectedDrain(expected, "operator revoke")
	if err != nil || !shouldDrain {
		return err
	}
	return withFileLock(
		runtime.slotLifecycleLock(expected.SlotID),
		func() error {
			slot, err := storeSlot(store, expected.SlotID)
			if err != nil {
				return err
			}
			if slotMatchesLeaseIdentity(slot, expected) && slot.State == SlotAvailable {
				return nil
			}
			if !slotMatchesLeaseIdentity(slot, expected) || slot.State != SlotDraining {
				return fmt.Errorf("%w: slot %s identity changed", ErrLeaseTargetStale, expected.SlotID)
			}
			return runtime.completeDrain(ctx, store, slot)
		},
	)
}

func (runtime *Runtime) slotLifecycleLock(slotID string) string {
	return filepath.Join(runtime.Config.StateDir, "lifecycle", slotID+".lock")
}

func (runtime *Runtime) RecoverSlot(ctx context.Context, store LeaseStore, slotID string) error {
	if _, err := storeSlot(store, slotID); errors.Is(err, ErrCorruptLeaseState) {
		if rebuildErr := store.rebuildCorruptPoolForRecovery(slotID); rebuildErr != nil {
			return rebuildErr
		}
	}
	return runtime.RecoverScheduled(ctx, store, slotID, true)
}

func (runtime *Runtime) ReconcilePool(ctx context.Context, store LeaseStore) error {
	runtime.prepareDefaults()
	current, plannedRetiring, err := store.ResizePlan()
	if err != nil {
		return err
	}
	path := runtime.capacityPath()
	available := runtime.AvailableBytes
	if available == nil {
		available = filesystemAvailableBytes
	}
	free, capacityErr := available(path)
	if capacityErr != nil {
		return fmt.Errorf("inspect test-vms pool capacity: %w", capacityErr)
	}
	fmt.Fprintf(runtime.Stdout,
		"Reconcile test-vms pool: slots %d -> %d, maximum VMs %d, per-VM cpu=%d memory=%s disk=%s, available=%d MiB, host reserve=%d MiB.\n",
		current, runtime.Config.SlotCount, runtime.Config.SlotCount*2,
		runtime.Config.CPU, runtime.Config.Memory, runtime.Config.Disk,
		free/(1024*1024), HostReserveBytes/(1024*1024))
	for _, slot := range plannedRetiring {
		fmt.Fprintf(runtime.Stdout, "  retire %s: delete only its marker-owned stopped pair, project, network, data account and state\n",
			slot.SlotID)
	}
	retiring, err := store.PrepareResize()
	if err != nil {
		return err
	}
	for _, slot := range retiring {
		number, err := slotNumberUnbounded(slot.SlotID)
		if err != nil {
			return err
		}
		if err := runtime.cleanupRetiringSlot(ctx, number); err != nil {
			return fmt.Errorf("cleanup retiring %s: %w", slot.SlotID, err)
		}
	}
	return store.CommitResize()
}

func (runtime *Runtime) cleanupRetiringSlot(ctx context.Context, slot int) error {
	child := runtime.slotRuntime(slot, "")
	child.prepareDefaults()
	exists, err := child.projectPresence(ctx)
	if err != nil {
		return err
	}
	if exists {
		names, err := child.projectInstances(ctx)
		if err != nil {
			return err
		}
		if len(names) != 0 {
			return errors.New("idle slot contains untracked instances; explicit recovery is required before pool shrink")
		}
	}
	if err := child.cleanupManaged(ctx, true); err != nil {
		return err
	}
	if _, err := child.incus(ctx, "network", "show", child.Config.Network,
		"--project", "default"); err == nil {
		marker, err := child.incus(ctx, "network", "get", child.Config.Network,
			"user.subyard.managed", "--project", "default")
		if err != nil {
			return err
		}
		if strings.TrimSpace(marker) != managedMarker {
			return fmt.Errorf("network %q is not Subyard-managed", child.Config.Network)
		}
		if _, err := child.incus(ctx, "network", "delete", child.Config.Network,
			"--project", "default"); err != nil {
			return err
		}
	}
	if _, err := os.Stat(child.Config.StateDir); err == nil {
		marker, err := os.ReadFile(child.Config.stateMarker())
		if err != nil || strings.TrimSpace(string(marker)) != managedMarker {
			return fmt.Errorf("slot state %q is not exactly Subyard-managed",
				child.Config.StateDir)
		}
		if err := os.RemoveAll(child.Config.StateDir); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := os.Stat(child.Config.AgentHome); err == nil {
		marker, markerErr := os.ReadFile(filepath.Join(child.Config.AgentHome,
			".subyard-managed"))
		if markerErr != nil || strings.TrimSpace(string(marker)) != managedMarker {
			return fmt.Errorf("slot account home %q is not exactly Subyard-managed",
				child.Config.AgentHome)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if account, err := child.findUser(child.Config.AgentUser); err == nil {
		if account.HomeDir != child.Config.AgentHome {
			return fmt.Errorf("slot account %q has unexpected home %q",
				child.Config.AgentUser, account.HomeDir)
		}
		child.killAgentSessions(ctx)
		if _, _, err := child.Runner.Run(ctx, "userdel",
			[]string{child.Config.AgentUser}, nil, nil); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(child.Config.AgentHome); err != nil {
		return err
	}
	return nil
}

func (runtime *Runtime) prepareDefaults() {
	if runtime.Runner == nil {
		runtime.Runner = ProcessRunner{}
	}
	if runtime.Stdout == nil {
		runtime.Stdout = io.Discard
	}
	if runtime.Stderr == nil {
		runtime.Stderr = io.Discard
	}
	if runtime.Now == nil {
		runtime.Now = time.Now
	}
	if runtime.Sleep == nil {
		runtime.Sleep = sleepContext
	}
	if runtime.Events == nil {
		recorder := EventRecorder{
			StateDir: runtime.Config.StateDir,
			Source:   runtime.Config.BrokerSource,
			Now:      runtime.Now,
		}
		runtime.Events = &recorder
	}
}

func (runtime *Runtime) slotRuntime(slot int, publicKey string) *Runtime {
	cfg := runtime.Config
	suffix := strconv.Itoa(slot)
	cfg.Project = cfg.Project + "-slot-" + suffix
	cfg.Network = cfg.Prefix + "-net-" + suffix
	cfg.StateDir = filepath.Join(cfg.StateDir, "slots", suffix)
	cfg.AgentUser = "subyard-e2e-slot-" + suffix
	root := runtime.slotAccountRoot
	if root == "" {
		root = "/var/lib/subyard/e2e-slots"
	}
	cfg.AgentHome = filepath.Join(root, suffix)
	cfg.AgentAuthorizedKeys = filepath.Join(cfg.AgentHome, ".ssh", "authorized_keys")
	cfg.AgentPublicKey = publicKey
	return &Runtime{
		Config: cfg, ConfigPath: runtime.ConfigPath, Runner: runtime.Runner,
		Stdout: runtime.Stdout, Stderr: runtime.Stderr, Now: runtime.Now, Sleep: runtime.Sleep,
		AvailableBytes: runtime.AvailableBytes, ExecutablePath: runtime.ExecutablePath,
		Events: runtime.Events, slotAccountRoot: root, lookupUser: runtime.lookupUser,
	}
}

func (runtime *Runtime) capacityPath() string {
	path := runtime.Config.StateDir
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		parent := filepath.Dir(path)
		if parent == path {
			path = "/"
			break
		}
		path = parent
	}
	return path
}

func filesystemAvailableBytes(path string) (uint64, error) {
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return 0, err
	}
	return stats.Bavail * uint64(stats.Bsize), nil
}

func slotNumber(slotID string, maximum int) (int, error) {
	value, err := slotNumberUnbounded(slotID)
	if err != nil || value > maximum {
		return 0, fmt.Errorf("invalid slot id %q", slotID)
	}
	return value, nil
}

func slotNumberUnbounded(slotID string) (int, error) {
	const prefix = "slot-"
	if !strings.HasPrefix(slotID, prefix) {
		return 0, fmt.Errorf("invalid slot id %q", slotID)
	}
	value, err := strconv.Atoi(strings.TrimPrefix(slotID, prefix))
	if err != nil || value < 1 {
		return 0, fmt.Errorf("invalid slot id %q", slotID)
	}
	return value, nil
}

func (runtime *Runtime) stopRetained(ctx context.Context) error {
	_, err := runtime.stopRetainedWithEvidence(ctx)
	return err
}

type stopEvidence struct {
	guestKeyCleanupAttempts int
	guestKeyCleanupDeferred int
	duration                time.Duration // whole release cleanup, set by the drain
}

func (runtime *Runtime) stopRetainedWithEvidence(ctx context.Context) (stopEvidence, error) {
	var evidence stopEvidence
	if err := runtime.restrictAgentAccess("released"); err != nil {
		return evidence, err
	}
	exists, err := runtime.projectPresence(ctx)
	if err != nil {
		return evidence, fmt.Errorf("inventory retained slot project: %w", err)
	}
	if !exists {
		return evidence, nil
	}
	if err := runtime.requireProjectMarker(ctx); err != nil {
		return evidence, err
	}
	var names []string
	if runtime.allocation != nil {
		names, err = runtime.projectInstances(ctx)
		if err != nil {
			return evidence, err
		}
		if err := runtime.Config.validateManagedNames(names); err != nil {
			return evidence, err
		}
		for _, name := range names {
			if err := runtime.requireAllocationMarker(ctx, name); err != nil {
				return evidence, err
			}
		}
	} else {
		// Preserve retained lease stop semantics during the explicit migration window.
		for selector := 1; selector <= runtime.Config.guestCount(); selector++ {
			vm := runtime.Config.vm(selector)
			if runtime.vmExists(ctx, vm) {
				names = append(names, vm)
			}
		}
	}
	trimCtx, cancelTrim := context.WithTimeout(ctx, retainedGuestTrimTotalTimeout)
	defer cancelTrim()
	for _, vm := range names {
		state, err := instanceColumn(ctx, runtime.incus, runtime.Config.Project, vm, "s")
		if err != nil {
			return evidence, err
		}
		if strings.TrimSpace(state) == "RUNNING" {
			evidence.guestKeyCleanupAttempts++
			cleanupCtx, cancelCleanup := context.WithTimeout(ctx, guestLeaseCleanupTimeout)
			keyCleanupErr := errors.Join(
				runtime.installManagedGuestKeys(cleanupCtx, vm),
				runtime.removeLeaseContext(cleanupCtx, vm),
			)
			cancelCleanup()
			if runtime.allocation == nil {
				runtime.trimRetainedGuest(trimCtx, vm)
			}
			var stopErr error
			switch {
			case runtime.recoverySlot != nil:
				stopCtx, cancelStop := context.WithTimeout(ctx, 65*time.Second)
				stopErr = runtime.stopRunningVM(stopCtx, vm)
				cancelStop()
				if stopErr != nil {
					stopErr = runtime.forceStopRecoveryVM(ctx, vm, stopErr)
				}
			case runtime.allocation != nil:
				// Forwarding is fenced and the disposable disk will be deleted.
				_, _, stopErr = runtime.forceStopDisposableVM(ctx, vm)
			default:
				stopErr = runtime.stopRunningVM(ctx, vm)
			}
			if stopErr != nil {
				return evidence, errors.Join(keyCleanupErr, stopErr)
			}
			if keyCleanupErr != nil {
				evidence.guestKeyCleanupDeferred++
				// A rebooting guest can temporarily lose its Incus agent. The data-account
				// forwarding key was already fenced above, so a verified stop closes access.
				// The next acquire replaces guest lease keys before publishing forwarding.
				fmt.Fprintf(runtime.Stderr,
					"test-vms: %s guest lease cleanup deferred until the next acquire; VM stopped\n",
					vm)
			}
		} else if strings.TrimSpace(state) != "STOPPED" {
			return evidence, fmt.Errorf(
				"%s cannot be fenced from state %q",
				vm,
				strings.TrimSpace(state),
			)
		}
	}
	return evidence, nil
}

func (runtime *Runtime) trimRetainedGuest(ctx context.Context, vm string) {
	_, err := runtime.guest(ctx, vm, nil,
		"timeout", "--signal=TERM", "--kill-after=10",
		fmt.Sprintf("%.0f", retainedGuestTrimTimeout.Seconds()),
		"sh", "-eu", "-c", "sync\nfstrim -av")
	if err != nil {
		fmt.Fprintln(runtime.Stderr, "test-vms: retained guest disk trim failed; continuing to stop")
	}
}

func (runtime *Runtime) recordStopOutcome(
	slot LeaseSlot,
	evidence stopEvidence,
	stopErr error,
) {
	if slot.SlotID == "" {
		return
	}
	if evidence.guestKeyCleanupAttempts != 0 {
		cause := error(nil)
		if evidence.guestKeyCleanupDeferred != 0 {
			cause = fmt.Errorf(
				"guest lease cleanup deferred for %d of %d running VMs after verified stop",
				evidence.guestKeyCleanupDeferred,
				evidence.guestKeyCleanupAttempts,
			)
		}
		_, _ = runtime.eventRecorder().Record(BrokerEvent{
			Kind:               "guest_key.cleanup",
			SlotID:             slot.SlotID,
			ResourceGeneration: slot.ResourceGeneration,
			LeaseEpoch:         slot.LeaseEpoch,
			Error:              errorStringOrEmpty(cause),
			Context:            leaseContextFromSlot(slot),
			Allocation:         publicResourceAllocation(slot),
			agentClientID:      slot.ClientID,
		})
	}
	if stopErr == nil {
		_, _ = runtime.eventRecorder().Record(BrokerEvent{
			Kind:               "lease.stop_succeeded",
			SlotID:             slot.SlotID,
			ResourceGeneration: slot.ResourceGeneration,
			LeaseEpoch:         slot.LeaseEpoch,
			DurationMS:         evidence.duration.Milliseconds(),
			Context:            leaseContextFromSlot(slot),
			Allocation:         publicResourceAllocation(slot),
			agentClientID:      slot.ClientID,
		})
	}
}

func (runtime *Runtime) stopRunningVM(ctx context.Context, vm string) error {
	now := runtime.Now
	if now == nil {
		now = time.Now
	}
	started := now()
	// Incus does not apply its timeout to the power-off request itself, so a QEMU that no
	// longer answers would hold the client. The margin lets Incus report its own timeout.
	stopCtx, cancelStop := context.WithTimeout(ctx, gracefulStopTimeout+15*time.Second)
	_, stopErr := runtime.incus(stopCtx, "stop", vm, "--project", runtime.Config.Project,
		"--timeout", "60")
	cancelStop()
	elapsed := now().Sub(started).Round(time.Second)
	// Incus reads a VM's state from QEMU without a timeout too, unless its stop has begun.
	stateCtx, cancelState := context.WithTimeout(ctx, 5*time.Second)
	state, stateErr := instanceColumn(stateCtx, runtime.incus, runtime.Config.Project, vm, "s")
	cancelState()
	if stateErr == nil && strings.TrimSpace(state) == "STOPPED" {
		return nil
	}
	timedOut := elapsed >= gracefulStopTimeout
	if stateErr != nil {
		stopErr = errors.Join(stopErr, stateErr)
	} else {
		stopErr = errors.Join(stopErr,
			fmt.Errorf("%s remained in state %q after stop", vm, strings.TrimSpace(state)))
	}
	// The elapsed time separates an expired 60-second graceful shutdown from a fast refusal.
	stopErr = errors.Join(stopErr, fmt.Errorf("%s graceful stop (timeout 60s) returned after %s", vm, elapsed))
	// Native logs remain available when the guest agent is already shutting down.
	// Keep both tails small enough for the existing 8 KiB broker event error.
	for _, args := range [][]string{
		{"console", vm, "--project", runtime.Config.Project, "--show-log"},
		{"info", "--show-log", vm, "--project", runtime.Config.Project},
	} {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		value, err := runtime.incus(probeCtx, args...)
		cancel()
		if err != nil {
			value += "\nunavailable: " + err.Error()
		}
		value = strings.Map(func(character rune) rune {
			if character == '\n' || character == '\t' || unicode.IsPrint(character) {
				return character
			}
			return -1
		}, value)
		// Redact before taking a tail: secrets may cross the truncation boundary.
		lines := strings.Split(strings.TrimSpace(sanitizeBrokerText(value)), "\n")
		if len(lines) > 60 {
			lines = lines[len(lines)-60:]
		}
		value = strings.Join(lines, "\n")
		if len(value) > 3<<10 {
			value = strings.ToValidUTF8(value[len(value)-(3<<10):], "")
		}
		stopErr = errors.Join(stopErr, fmt.Errorf("%s log tail for %s:\n%s", args[0], vm, value))
	}
	if timedOut {
		return &stopTimeoutError{err: stopErr, unanswered: stateErr != nil}
	}
	return stopErr
}

// forceStopDisposableVM refreshes ownership and state after guest cleanup or
// recovery diagnostics. Verification determines success even if Incus returns
// an error from the stop command.
func (runtime *Runtime) forceStopDisposableVM(ctx context.Context, vm string) (attempted bool, duration time.Duration, err error) {
	if runtime.allocation == nil {
		return false, 0, errors.New("force stop requires disposable allocation identity")
	}
	guardCtx, cancelGuard := context.WithTimeout(ctx, 10*time.Second)
	defer cancelGuard()
	if err := runtime.requireProjectMarker(guardCtx); err != nil {
		return false, 0, err
	}
	if err := runtime.Config.validateManagedNames([]string{vm}); err != nil {
		return false, 0, err
	}
	if err := runtime.requireAllocationMarker(guardCtx, vm); err != nil {
		return false, 0, err
	}
	state, err := instanceColumn(guardCtx, runtime.incus, runtime.Config.Project, vm, "s")
	if err != nil {
		return false, 0, err
	}
	state = strings.TrimSpace(state)
	if state == "STOPPED" {
		return false, 0, nil
	}
	if state != "RUNNING" {
		return false, 0, fmt.Errorf("%s changed state before force stop: %q", vm, state)
	}
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	started := time.Now()
	deadline := runtime.clock()().Add(forceStopBudget)
	forceCtx, cancelForce := context.WithTimeout(ctx, 30*time.Second)
	_, forceErr := runtime.incus(forceCtx, "stop", vm, "--project", runtime.Config.Project, "--force")
	cancelForce()
	if waitErr := runtime.awaitForcedStop(ctx, vm, deadline); waitErr != nil {
		err = errors.Join(forceErr, waitErr)
	}
	return true, time.Since(started), err
}

// forceStopBudget bounds a force stop that Incus is still performing. Incus waits
// up to 30 seconds for QEMU to exit before it kills it, so its stop operation
// normally ends soon after the client bound; two guests still fit the client's
// 180-second release budget. The wait ends as soon as the instance stops or no
// Incus operation acts on it.
const forceStopBudget = 60 * time.Second

// awaitForcedStop verifies a force stop. Killing the Incus client does not cancel
// its server-side stop, and QEMU can take longer than the client bound to exit
// under host I/O pressure, so the instance's in-progress operations are awaited.
func (runtime *Runtime) awaitForcedStop(ctx context.Context, vm string, deadline time.Time) error {
	now, sleep := runtime.clock(), runtime.Sleep
	if sleep == nil {
		sleep = sleepContext
	}
	for {
		// Operations first: one absent before the state read cannot stop the instance after it.
		operationsCtx, cancelOperations := context.WithTimeout(ctx, 5*time.Second)
		pending, operationsErr := runtime.instanceOperations(operationsCtx, vm)
		cancelOperations()
		stateCtx, cancelState := context.WithTimeout(ctx, 5*time.Second)
		state, stateErr := instanceColumn(stateCtx, runtime.incus, runtime.Config.Project, vm, "s")
		cancelState()
		state = strings.TrimSpace(state)
		readErr := errors.Join(stateErr, operationsErr)
		// The next drain step refuses while any operation is in progress, so the stop must have ended too.
		if readErr == nil && state == "STOPPED" && len(pending) == 0 {
			return nil
		}
		unverified := fmt.Errorf("%s stop could not be verified after force; state=%q", vm, state)
		if readErr == nil && len(pending) == 0 {
			return errors.Join(unverified, errors.New("no Incus operation is in progress for it"))
		}
		if !now().Before(deadline) {
			// A read failing under the same host pressure is retried until the bound.
			refusals := []error{readErr, unverified}
			for _, operation := range pending {
				refusals = append(refusals, fmt.Errorf("operation still in progress after %s: id=%q description=%q",
					forceStopBudget, redactBrokerText(operation.ID, 64), redactBrokerText(operation.Description, 128)))
			}
			return &stopTimeoutError{err: errors.Join(refusals...)}
		}
		if err := sleep(ctx, time.Second); err != nil {
			return errors.Join(err, readErr, unverified)
		}
	}
}

func (runtime *Runtime) clock() func() time.Time {
	if runtime.Now == nil {
		return time.Now
	}
	return runtime.Now
}

// instanceOperations lists the project's in-progress Incus operations that act on vm.
func (runtime *Runtime) instanceOperations(ctx context.Context, vm string) ([]incusOperation, error) {
	body, err := runtime.incus(ctx, "operation", "list", "--project", runtime.Config.Project, "--format", "json")
	if err != nil {
		return nil, err
	}
	var operations []incusOperation
	if err := json.Unmarshal([]byte(body), &operations); err != nil || operations == nil {
		return nil, errors.New("instance operation inventory unavailable")
	}
	var pending []incusOperation
	for _, operation := range operations {
		if operation.StatusCode >= 200 {
			continue
		}
		for _, resource := range operation.Resources["instances"] {
			if path, _, _ := strings.Cut(resource, "?"); path == "/1.0/instances/"+vm {
				pending = append(pending, operation)
				break
			}
		}
	}
	return pending, nil
}

// The graceful stop budget passed to Incus.
const gracefulStopTimeout = 60 * time.Second

// stopTimeoutError marks a graceful stop or a force-stop wait that used its whole budget;
// the text is unchanged.
type stopTimeoutError struct {
	err error
	// unanswered: Incus could not read the VM's state afterwards.
	unanswered bool
}

func (err *stopTimeoutError) Error() string { return err.err.Error() }
func (err *stopTimeoutError) Unwrap() error { return err.err }

// drainStepError names the drain step that failed.
type drainStepError struct {
	step string
	err  error
}

func (err *drainStepError) Error() string { return "drain step " + err.step + ": " + err.err.Error() }
func (err *drainStepError) Unwrap() error { return err.err }

// failureStep and failureOutcome classify a failure for the pool error journal
// from its typed causes, never from its text.
func failureStep(err error) string {
	var step *drainStepError
	var readiness *readinessFailure
	switch {
	case errors.As(err, &step):
		return step.step
	case errors.As(err, &readiness):
		return "readiness"
	}
	return ""
}

func failureOutcome(err error) string {
	var timeout *stopTimeoutError
	var readiness *readinessFailure
	if errors.As(err, &timeout) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &readiness) && readiness.Expired) {
		return "timeout"
	}
	return "error"
}

func (runtime *Runtime) useLeaseSlot(slot LeaseSlot) {
	runtime.agentLogOwner, runtime.agentLogClient = "", ""
	if agentLogClientID.MatchString(slot.ClientID) {
		runtime.agentLogOwner, runtime.agentLogClient = capabilityDigest(slot.ClientID), slot.ClientID
	}
	if slot.Environment == nil {
		return
	}
	runtime.Config = runtime.Config.withEnvironment(*slot.Environment)
	runtime.allocation = &LeaseIdentity{SlotID: slot.SlotID, ResourceGeneration: slot.ResourceGeneration, LeaseEpoch: slot.LeaseEpoch}
}

func (runtime *Runtime) requireAllocationMarker(ctx context.Context, vm string) error {
	if err := runtime.requireVMMarker(ctx, vm); err != nil {
		return err
	}
	if runtime.allocation == nil {
		return nil
	}
	for _, marker := range []struct {
		key   string
		value uint64
	}{
		{"user.subyard.generation", runtime.allocation.ResourceGeneration},
		{"user.subyard.lease-epoch", runtime.allocation.LeaseEpoch},
	} {
		value, err := runtime.incus(ctx, "config", "get", vm, marker.key, "--project", runtime.Config.Project)
		if err != nil {
			return err
		}
		if strings.TrimSpace(value) != strconv.FormatUint(marker.value, 10) {
			return fmt.Errorf("VM %q allocation marker mismatch", vm)
		}
	}
	return nil
}

// Incus instance deletion removes its root volume and snapshots. Every existing
// instance must match this exact allocation, and every stop is verified first.
func (runtime *Runtime) deleteAllocation(ctx context.Context) error {
	if runtime.allocation == nil {
		return errors.New("disposable cleanup requires allocation identity")
	}
	exists, err := runtime.projectPresence(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := runtime.requireProjectMarker(ctx); err != nil {
		return err
	}
	if err := runtime.requireAllocationIdle(ctx); err != nil {
		return err
	}
	names, err := runtime.projectInstances(ctx)
	if err != nil {
		return err
	}
	if err := runtime.Config.validateManagedNames(names); err != nil {
		return err
	}
	for _, vm := range names {
		if err := runtime.requireAllocationMarker(ctx, vm); err != nil {
			return err
		}
		if runtime.Config.systemContainer() {
			kind, err := instanceColumn(ctx, runtime.incus, runtime.Config.Project, vm, "t")
			if err != nil {
				return err
			}
			if strings.TrimSpace(kind) != "CONTAINER" {
				return fmt.Errorf("%s is not a container in this allocation", vm)
			}
		} else {
			state, err := instanceColumn(ctx, runtime.incus, runtime.Config.Project, vm, "s")
			if err != nil {
				return err
			}
			if strings.TrimSpace(state) != "STOPPED" {
				return fmt.Errorf("VM %q is not stopped before deletion", vm)
			}
		}
	}
	for _, vm := range names {
		args := []string{"delete", vm, "--project", runtime.Config.Project}
		if runtime.Config.systemContainer() {
			args = append(args, "--force")
		}
		if _, err := runtime.incus(ctx, args...); err != nil {
			return err
		}
	}
	// A late creation can finish during cleanup. Prove native tasks terminal
	// before taking the final instance inventory, so its VM cannot be missed.
	if err := runtime.requireAllocationIdle(ctx); err != nil {
		return err
	}
	remaining, err := runtime.projectInstances(ctx)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return errors.New("allocation instances remain after deletion")
	}
	if runtime.Config.systemContainer() {
		// Retire nested permissions before the same project may receive a VM.
		for _, key := range []string{"restricted.containers.lowlevel", "restricted.containers.nesting", "restricted.containers.privilege"} {
			if _, err := runtime.incus(ctx, "project", "set", runtime.Config.Project, key, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// Killing the Incus client does not cancel its server-side creation task. Empty
// instance inventory proves cleanup only once this allocation project is idle.
func (runtime *Runtime) requireAllocationIdle(ctx context.Context) error {
	body, err := runtime.incus(ctx, "operation", "list", "--project", runtime.Config.Project, "--format", "json")
	if err != nil {
		return err
	}
	var operations []incusOperation
	if err := json.Unmarshal([]byte(body), &operations); err != nil || operations == nil {
		return errors.New("allocation operation inventory unavailable")
	}
	var refusals []error
	for _, operation := range operations {
		if operation.StatusCode < 200 {
			refusals = append(refusals, fmt.Errorf("allocation operation still in progress: id=%q description=%q",
				redactBrokerText(operation.ID, 64), redactBrokerText(operation.Description, 128)))
		}
	}
	return domain.CollectRefusals(refusals...)
}

// RetireLegacySlot is the explicit destructive migration from retained guest
// data. The operator's observed counters fence the whole operation, including
// never-leased slots whose epoch is zero.
func (runtime *Runtime) RetireLegacySlot(ctx context.Context, store LeaseStore, expected LeaseIdentity) error {
	runtime.prepareDefaults()
	number, err := slotNumber(expected.SlotID, runtime.Config.SlotCount)
	if err != nil || expected.ResourceGeneration == 0 {
		return errors.New("complete legacy retirement identity is required")
	}
	return withFileLock(runtime.slotLifecycleLock(expected.SlotID), func() error {
		if err := store.withLock(true, func(pool *LeasePool) error {
			slot, err := findSlot(pool, expected.SlotID)
			if err != nil {
				return err
			}
			if !slotMatchesLeaseIdentity(*slot, expected) {
				return ErrLeaseTargetStale
			}
			if !slot.LegacyRetained {
				return errors.New("slot has no legacy retained data")
			}
			if slot.State != SlotAvailable && slot.State != SlotQuarantined {
				return fmt.Errorf("cannot retire legacy slot while %s", slot.State)
			}
			slot.State = SlotDraining
			slot.FailureReason = "explicit legacy retirement"
			return nil
		}); err != nil {
			return err
		}
		child := runtime.slotRuntime(number, "")
		// Legacy instances do not have allocation counters. Verify every managed
		// name and marker before stopping anything under the operator's fence.
		cleanupErr := child.verifyLegacyRetirementOwnership(ctx)
		if cleanupErr == nil {
			cleanupErr = child.stopRetained(ctx)
		}
		if cleanupErr == nil {
			cleanupErr = child.deleteStoppedLegacyPair(ctx)
		}
		if cleanupErr != nil {
			return errors.Join(cleanupErr, store.FinishDrain(expected.SlotID, cleanupErr))
		}
		return store.withLock(true, func(pool *LeasePool) error {
			slot, err := findSlot(pool, expected.SlotID)
			if err != nil {
				return err
			}
			if !slotMatchesLeaseIdentity(*slot, expected) || slot.State != SlotDraining {
				return ErrLeaseTargetStale
			}
			clearLease(slot)
			slot.LegacyRetained = false
			slot.State = SlotAvailable
			return nil
		})
	})
}

func (runtime *Runtime) deleteStoppedLegacyPair(ctx context.Context) error {
	exists, err := runtime.projectPresence(ctx)
	if err != nil || !exists {
		return err
	}
	if err := runtime.requireProjectMarker(ctx); err != nil {
		return err
	}
	names, err := runtime.projectInstances(ctx)
	if err != nil {
		return err
	}
	if err := runtime.Config.validateManagedNames(names); err != nil {
		return err
	}
	for _, vm := range names {
		if err := runtime.requireVMMarker(ctx, vm); err != nil {
			return err
		}
		state, err := instanceColumn(ctx, runtime.incus, runtime.Config.Project, vm, "s")
		if err != nil {
			return err
		}
		if strings.TrimSpace(state) != "STOPPED" {
			return fmt.Errorf("legacy VM %q is not stopped", vm)
		}
	}
	for _, vm := range names {
		if _, err := runtime.incus(ctx, "delete", vm, "--project", runtime.Config.Project); err != nil {
			return err
		}
	}
	names, err = runtime.projectInstances(ctx)
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return errors.New("legacy instances remain after retirement")
	}
	return nil
}

func (runtime *Runtime) verifyLegacyRetirementOwnership(ctx context.Context) error {
	exists, err := runtime.projectPresence(ctx)
	if err != nil || !exists {
		return err
	}
	if err := runtime.requireProjectMarker(ctx); err != nil {
		return err
	}
	names, err := runtime.projectInstances(ctx)
	if err != nil {
		return err
	}
	if err := runtime.Config.validateManagedNames(names); err != nil {
		return err
	}
	for _, vm := range names {
		if err := runtime.requireVMMarker(ctx, vm); err != nil {
			return err
		}
	}
	return nil
}
