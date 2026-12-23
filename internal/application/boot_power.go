package application

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type BootNetworkPolicy interface {
	WithStart(context.Context, yardnetwork.Yard, func() error) error
}

type BootPowerResult struct {
	Started            []string
	Stopped            []string
	AlreadyRunning     []string
	Waiting            []BootAddressWait
	PublicationWaiting []BootAddressWait
	PublicationErrors  []error
	// Uninitialized yards never finished init. They are never powered here, in
	// any state, and are reported while the other yards are restored.
	Uninitialized []BootUninitialized
}

// BootUninitialized is a managed yard whose last init did not finish.
type BootUninitialized struct {
	Instance, Yard string
}

type BootAddressWait struct {
	Instance  string
	Addresses []string
}

type BootPowerReconciler struct {
	Inventory     ports.InstanceInventory
	Instances     ports.Incus
	Power         ports.InstancePowerManager
	Network       ports.HostNetworkGuard
	NetworkPolicy BootNetworkPolicy
	// AfterStart runs inside NetworkPolicy.WithStart's host network lock, only
	// after a stopped instance has been started successfully.
	AfterStart       func(context.Context, yardnetwork.Yard) error
	ReconcileRunning func(context.Context, yardnetwork.Yard) error
	// ReconcilePublications changes only optional owned listeners, independently of power.
	ReconcilePublications func(context.Context, yardnetwork.Yard) ([]string, error)
	EnsureNetworkLock     func() error
	// ApplyEgress replaces the host egress rules of yard isolation for the
	// bound bridge before any power change; a failure starts no yard.
	ApplyEgress func(context.Context) error
	// PowerLock is the host network policy lock that NetworkPolicy.WithStart
	// takes and that init holds while it marks a yard uninitialized. A stop
	// holds it without the policy check, so a policy failure never blocks a
	// stop. Without it (fixtures only) stops are not serialized with init.
	PowerLock      yardnetwork.Locker
	Clock          ports.Clock
	IncusWait      time.Duration
	LocalAddresses func() ([]netip.Addr, error)
	// GuestResetStart, when set, makes Run a start-only pass for yards that Incus left
	// stopped at a guest reboot. Run then starts only the stopped yards with desired power
	// running that it admits and stops none: a host network guard failure refuses the start,
	// as yard start does, and running yards keep running. Without an admitted yard it has no
	// effect. It asks of each listed yard with starting
	// false, and again on a fresh read under the power lock with starting true right before
	// the start. Every start also rechecks desired power on that read, so a yard stop or
	// init that commits meanwhile is never undone.
	GuestResetStart func(ctx context.Context, instance ports.InstanceInfo, starting bool) (bool, error)
}

func (reconciler BootPowerReconciler) HasManaged(ctx context.Context) (bool, error) {
	instances, _, err := reconciler.listManaged(ctx, false)
	return len(instances) != 0, err
}

func (reconciler BootPowerReconciler) Run(ctx context.Context) (BootPowerResult, error) {
	result := BootPowerResult{}
	if reconciler.Inventory == nil || reconciler.Instances == nil || reconciler.Power == nil || reconciler.Network == nil ||
		reconciler.NetworkPolicy == nil || reconciler.EnsureNetworkLock == nil || reconciler.ApplyEgress == nil {
		return result, errors.New("instance inventory, reader, power manager, host network guards and egress rules are required")
	}
	if err := reconciler.EnsureNetworkLock(); err != nil {
		return result, fmt.Errorf("initialize host network policy lock: %w", err)
	}
	instances, uninitialized, err := reconciler.waitForManaged(ctx, true)
	if err != nil {
		return result, err
	}
	// A candidate that could not be read is reported after the others are started.
	var candidateErr error
	if reconciler.GuestResetStart != nil {
		uninitialized = nil
		if instances, candidateErr = reconciler.guestResetCandidates(ctx, instances); len(instances) == 0 {
			return result, candidateErr
		}
	}
	// A yard whose init did not finish is left as it is, in any state: a
	// stopped one stays down, and a running or transitional one may be in its
	// init or under the operator's diagnosis. This reconciler also runs on
	// publication retries, so it never stops one either.
	for _, instance := range uninitialized {
		result.uninitialized(instance)
	}
	// Egress rules cover every instance on the isolated bridge, so they are
	// applied even when no managed yard is left to start. A yard on another
	// bridge does not take part: its own start check refuses it.
	// A foreign bridge port withholds starts only: desired stops and the host
	// network guard still run, and running yards keep running.
	var bridgeErr error
	if err := reconciler.ApplyEgress(ctx); errors.Is(err, yardnetwork.ErrForeignBridgePort) {
		bridgeErr = fmt.Errorf("apply host egress rules: %w", err)
	} else if err != nil {
		return result, reconciler.failClosed(ctx, fmt.Errorf("apply host egress rules: %w", err))
	}
	if len(instances)+len(uninitialized) == 0 {
		return result, bridgeErr
	}
	// The network guard powers nothing: it covers the bridges of every
	// managed yard, including those left to their init, and its failure
	// stops every running one, even when only such yards exist.
	bridges := managedBridges(append(slices.Clone(instances), uninitializedBridges(uninitialized)...))
	for _, listed := range instances {
		desired := parsePowerMetadata(listed).Desired.Value
		if desired != domain.PowerStopped {
			continue
		}
		reference := instanceReference(listed)
		// Init marks its yard uninitialized under the power lock; the read
		// under that lock is the power boundary of this stop.
		if err := reconciler.withPowerLock(ctx, func() error {
			instance, err := reconciler.Instances.Instance(ctx, listed.Project, listed.Name)
			if err != nil {
				return fmt.Errorf("re-read %s: %w", reference, err)
			}
			if instanceUninitialized(instance) {
				result.uninitialized(instance)
				return nil
			}
			switch strings.ToLower(instance.Status) {
			case "stopped":
			case "running":
				if err := reconciler.Power.SetInstancePower(ctx, instance.Project, instance.Name, "stop", false); err != nil {
					return fmt.Errorf("stop %s: %w", reference, err)
				}
				result.Stopped = append(result.Stopped, reference)
			default:
				return fmt.Errorf("cannot restore %s from state %q", reference, instance.Status)
			}
			return nil
		}); err != nil {
			return result, err
		}
	}
	if err := reconciler.Network.Check(ctx, bridges); err != nil {
		return result, reconciler.failClosed(ctx, domain.CollectRefusals(bridgeErr, err))
	}
	if len(instances) == 0 || bridgeErr != nil {
		return result, bridgeErr
	}
	for _, observed := range instances {
		instance, err := reconciler.Instances.Instance(ctx, observed.Project, observed.Name)
		if err != nil {
			return result, fmt.Errorf("re-read %s: %w", instanceReference(observed), err)
		}
		if instanceUninitialized(instance) {
			result.uninitialized(instance)
			continue
		}
		if err := validateManagedPower(instance); err != nil {
			return result, err
		}
		desired := parsePowerMetadata(instance).Desired.Value
		if desired != domain.PowerRunning {
			continue
		}
		reference := instanceReference(instance)
		// Init marks its yard uninitialized under the host network policy lock
		// that every WithStart below holds, so this read inside the lock is
		// the power boundary: a yard init has entered is never touched.
		leftToInit := false
		var current ports.InstanceInfo
		enteredInit := func() (bool, error) {
			var err error
			current, err = reconciler.Instances.Instance(ctx, observed.Project, observed.Name)
			if err != nil {
				return false, fmt.Errorf("re-read %s: %w", reference, err)
			}
			if instanceUninitialized(current) {
				result.uninitialized(current)
				leftToInit = true
			}
			return leftToInit, nil
		}
		publicationFailed := false
		if reconciler.ReconcilePublications != nil {
			var publicationErr error
			var waiting []string
			var readErr error
			err := reconciler.NetworkPolicy.WithStart(ctx, bootNetworkYard(instance), func() error {
				if entered, err := enteredInit(); err != nil || entered {
					readErr = err
					return nil
				}
				waiting, publicationErr = reconciler.ReconcilePublications(ctx, bootNetworkYard(instance))
				return nil // Publication failures are isolated; policy failures still stop all yards.
			})
			if err != nil {
				return result, reconciler.failClosed(ctx, err)
			}
			if readErr != nil {
				return result, readErr
			}
			if leftToInit {
				continue
			}
			if publicationErr != nil {
				result.PublicationErrors = append(result.PublicationErrors, fmt.Errorf("reconcile optional publication %s: %w", reference, publicationErr))
				publicationFailed = true
			}
			if !publicationFailed && len(waiting) != 0 {
				result.PublicationWaiting = append(result.PublicationWaiting, BootAddressWait{Instance: reference, Addresses: waiting})
			}
			instance, err = reconciler.Instances.Instance(ctx, observed.Project, observed.Name)
			if err != nil {
				return result, err
			}
			if instanceUninitialized(instance) {
				result.uninitialized(instance)
				continue
			}
		}
		switch strings.ToLower(instance.Status) {
		case "running":
			if reconciler.GuestResetStart != nil {
				continue
			}
			var runtimeErr, readErr error
			if err := reconciler.NetworkPolicy.WithStart(
				ctx, bootNetworkYard(instance), func() error {
					if entered, err := enteredInit(); err != nil || entered {
						readErr = err
						return nil
					}
					if reconciler.ReconcileRunning != nil {
						runtimeErr = reconciler.ReconcileRunning(ctx, bootNetworkYard(instance))
						return runtimeErr
					}
					return nil
				},
			); err != nil {
				if runtimeErr != nil {
					stopContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
					defer cancel()
					stopErr := reconciler.Power.SetInstancePower(stopContext, instance.Project, instance.Name, "stop", true)
					return result, fmt.Errorf("reconcile running %s: %w", reference, errors.Join(runtimeErr, stopErr))
				}
				return result, reconciler.failClosed(
					ctx, fmt.Errorf("validate network policy for %s: %w", reference, err),
				)
			}
			if readErr != nil {
				return result, readErr
			}
			if leftToInit {
				continue
			}
			result.AlreadyRunning = append(result.AlreadyRunning, reference)
		case "stopped":
			if publicationFailed {
				continue // Keep this unsafe publication untouched; independent yards still converge.
			}
			_, addresses, err := StartAddressReadiness(instance, reconciler.LocalAddresses)
			if err != nil {
				return result, fmt.Errorf("prepare start %s: %w", reference, err)
			}
			if len(addresses) != 0 {
				result.Waiting = append(result.Waiting, BootAddressWait{Instance: reference, Addresses: addresses})
				continue
			}
			var startErr error
			yard := bootNetworkYard(instance)
			var readErr error
			declined := false
			if err := reconciler.NetworkPolicy.WithStart(ctx, yard, func() error {
				if entered, err := enteredInit(); err != nil || entered {
					readErr = err
					return nil
				}
				// yard stop commits desired power under this lock too.
				if !InstanceStoppedForRunningIntent(current) {
					declined = true
					return nil
				}
				if reconciler.GuestResetStart != nil {
					admitted, err := reconciler.GuestResetStart(ctx, current, true)
					if err != nil || !admitted {
						readErr, declined = err, true
						return nil
					}
				}
				startErr = reconciler.Power.SetInstancePower(ctx, instance.Project, instance.Name, "start", false)
				if startErr != nil || reconciler.AfterStart == nil {
					return startErr
				}
				return reconciler.AfterStart(ctx, yard)
			}); err != nil {
				if startErr != nil {
					// An address can disappear between observation and Incus binding.
					_, addresses, observationErr := StartAddressReadiness(instance, reconciler.LocalAddresses)
					if observationErr == nil && len(addresses) != 0 {
						result.Waiting = append(result.Waiting, BootAddressWait{Instance: reference, Addresses: addresses})
						continue
					}
					return result, fmt.Errorf("start %s: %w", reference, err)
				}
				return result, reconciler.failClosed(
					ctx, fmt.Errorf("validate network policy for %s: %w", reference, err),
				)
			}
			if readErr != nil {
				return result, readErr
			}
			if leftToInit || declined {
				continue
			}
			result.Started = append(result.Started, reference)
		default:
			return result, fmt.Errorf("cannot restore %s from state %q", reference, instance.Status)
		}
		if err := reconciler.Network.Check(ctx, bridges); err != nil {
			return result, reconciler.failClosed(ctx, err)
		}
	}
	if len(result.Waiting) != 0 || len(result.PublicationWaiting) != 0 {
		return result, errors.Join(append(result.PublicationErrors, candidateErr, ports.ErrHostAddressUnavailable)...)
	}
	return result, errors.Join(append(result.PublicationErrors, candidateErr)...)
}

// guestResetCandidates keeps the stopped yards with desired power running that
// GuestResetStart admits; any other yard is left out of the pass.
func (reconciler BootPowerReconciler) guestResetCandidates(
	ctx context.Context, instances []ports.InstanceInfo,
) ([]ports.InstanceInfo, error) {
	var candidates []ports.InstanceInfo
	var failures []error
	for _, instance := range instances {
		if !InstanceStoppedForRunningIntent(instance) {
			continue
		}
		admitted, err := reconciler.GuestResetStart(ctx, instance, false)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", instanceReference(instance), err))
		} else if admitted {
			candidates = append(candidates, instance)
		}
	}
	return candidates, domain.CollectRefusals(failures...)
}

func (result *BootPowerResult) uninitialized(instance ports.InstanceInfo) {
	reference := instanceReference(instance)
	for _, reported := range result.Uninitialized {
		if reported.Instance == reference {
			return
		}
	}
	yard, _ := instance.EffectiveConfig(powerYardNameKey)
	result.Uninitialized = append(result.Uninitialized, BootUninitialized{Instance: reference, Yard: yard})
}

// instanceUninitialized reports a managed yard whose last init did not finish:
// init's instance stage writes initialized=false and only its finalize stage
// writes true.
func instanceUninitialized(instance ports.InstanceInfo) bool {
	metadata := parsePowerMetadata(instance)
	return metadata.Managed.State == fieldValid && metadata.Managed.Value &&
		metadata.Initialized.State == fieldValid && !metadata.Initialized.Value
}

func bootNetworkYard(instance ports.InstanceInfo) yardnetwork.Yard {
	name, _ := instance.EffectiveConfig(powerYardNameKey)
	network, _ := instance.EffectiveConfig(powerBridgeKey)
	return yardnetwork.Yard{
		Name: name, Project: instance.Project, Instance: instance.Name, Network: network,
	}
}

func (reconciler BootPowerReconciler) listManaged(
	ctx context.Context,
	validate bool,
) ([]ports.InstanceInfo, []ports.InstanceInfo, error) {
	if reconciler.Inventory == nil {
		return nil, nil, errors.New("instance inventory is required")
	}
	instances, err := reconciler.Inventory.ListInstances(ctx)
	if err != nil {
		return nil, nil, err
	}
	return filterManagedInstances(instances, validate)
}

func (reconciler BootPowerReconciler) waitForManaged(
	ctx context.Context,
	validate bool,
) ([]ports.InstanceInfo, []ports.InstanceInfo, error) {
	if reconciler.Inventory == nil {
		return nil, nil, errors.New("instance inventory is required")
	}
	clock := reconciler.Clock
	if clock == nil {
		clock = bootWallClock{}
	}
	timeout := reconciler.IncusWait
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	readinessContext, cancelReadiness := context.WithTimeout(ctx, timeout)
	defer cancelReadiness()
	deadline := clock.Now().Add(timeout)
	var lastErr error
	for {
		instances, err := reconciler.Inventory.ListInstances(readinessContext)
		if err == nil {
			return filterManagedInstances(instances, validate)
		}
		lastErr = err
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		remaining := deadline.Sub(clock.Now())
		if remaining <= 0 || errors.Is(readinessContext.Err(), context.DeadlineExceeded) {
			return nil, nil, incusReadinessTimeout(timeout, lastErr)
		}
		delay := time.Second
		if remaining < delay {
			delay = remaining
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-readinessContext.Done():
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			return nil, nil, incusReadinessTimeout(timeout, lastErr)
		case <-clock.After(delay):
		}
	}
}

func incusReadinessTimeout(timeout time.Duration, lastErr error) error {
	return fmt.Errorf(
		"Incus did not become ready within %s: %w: %v",
		timeout,
		ports.ErrIncusUnavailable,
		lastErr,
	)
}

type bootWallClock struct{}

func (bootWallClock) Now() time.Time                             { return time.Now() }
func (bootWallClock) After(delay time.Duration) <-chan time.Time { return time.After(delay) }

// filterManagedInstances returns the managed instances and, when validating,
// separately those whose init did not finish.
func filterManagedInstances(instances []ports.InstanceInfo, validate bool) ([]ports.InstanceInfo, []ports.InstanceInfo, error) {
	managed := make([]ports.InstanceInfo, 0, len(instances))
	var uninitialized []ports.InstanceInfo
	for _, instance := range instances {
		metadata := parsePowerMetadata(instance)
		if metadata.Managed.State == fieldAbsent || metadata.Managed.State == fieldEmpty ||
			metadata.Managed.State == fieldValid && !metadata.Managed.Value {
			continue
		}
		if metadata.Managed.State != fieldValid {
			return nil, nil, fmt.Errorf("%s has invalid managed power metadata", instanceReference(instance))
		}
		if validate {
			if instanceUninitialized(instance) {
				uninitialized = append(uninitialized, instance)
				continue
			}
			if err := validateManagedPower(instance); err != nil {
				return nil, nil, err
			}
		}
		managed = append(managed, instance)
	}
	for _, list := range [][]ports.InstanceInfo{managed, uninitialized} {
		sort.Slice(list, func(left, right int) bool {
			return instanceReference(list[left]) < instanceReference(list[right])
		})
	}
	return managed, uninitialized, nil
}

// failClosed handles a host network guard failure: at boot it stops every running yard; a
// guest-reset pass refuses its start and stops nothing.
func (reconciler BootPowerReconciler) failClosed(ctx context.Context, cause error) error {
	if reconciler.GuestResetStart != nil {
		return cause
	}
	return reconciler.stopRunningFailClosed(ctx, cause)
}

func (reconciler BootPowerReconciler) stopRunningFailClosed(ctx context.Context, reason error) error {
	instances, _, err := reconciler.listManaged(ctx, false)
	if err != nil {
		return errors.Join(reason, fmt.Errorf("list yards for fail-closed stop: %w", err))
	}
	var failures []error
	for _, observed := range instances {
		instance, readErr := reconciler.Instances.Instance(ctx, observed.Project, observed.Name)
		if readErr != nil {
			failures = append(failures, readErr)
			continue
		}
		if !strings.EqualFold(instance.Status, "running") {
			continue
		}
		if stopErr := reconciler.Power.SetInstancePower(
			ctx, instance.Project, instance.Name, "stop", true,
		); stopErr != nil {
			failures = append(failures, fmt.Errorf("stop %s: %w", instanceReference(instance), stopErr))
		}
	}
	if len(failures) != 0 {
		return errors.Join(append([]error{reason, errors.New("failed to stop unsafe yards")}, failures...)...)
	}
	return fmt.Errorf("%w; running yards stopped fail-closed", reason)
}

func validateManagedPower(instance ports.InstanceInfo) error {
	reference := instanceReference(instance)
	if instance.Project == "" || instance.Name == "" {
		return errors.New("managed instance has incomplete identity")
	}
	metadata := parsePowerMetadata(instance)
	if metadata.Initialized.State != fieldValid || !metadata.Initialized.Value {
		return fmt.Errorf("%s is not fully initialized", reference)
	}
	if metadata.Autostart.State != fieldValid || metadata.Autostart.Value {
		return fmt.Errorf("%s must set boot.autostart=false", reference)
	}
	if metadata.Desired.State != fieldValid {
		return fmt.Errorf("%s has invalid desired power %q", reference, metadata.Desired.Raw)
	}
	if metadata.Bridge.State != fieldValid {
		return fmt.Errorf("%s has no managed bridge", reference)
	}
	return nil
}

// uninitializedBridges keeps the yards left to their init whose bridge is
// valid, as validateManagedPower requires of the others; a malformed bridge of
// such a yard never fails the guard of every running yard.
func uninitializedBridges(instances []ports.InstanceInfo) []ports.InstanceInfo {
	return slices.DeleteFunc(slices.Clone(instances), func(instance ports.InstanceInfo) bool {
		return parsePowerMetadata(instance).Bridge.State != fieldValid
	})
}

func (reconciler BootPowerReconciler) withPowerLock(ctx context.Context, effect func() error) error {
	if reconciler.PowerLock == nil {
		return effect()
	}
	release, err := reconciler.PowerLock.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire host network policy lock: %w", err)
	}
	defer release()
	return effect()
}

func managedBridges(instances []ports.InstanceInfo) []string {
	seen := make(map[string]struct{}, len(instances))
	for _, instance := range instances {
		bridge, _ := instance.EffectiveConfig(powerBridgeKey)
		seen[bridge] = struct{}{}
	}
	bridges := make([]string, 0, len(seen))
	for bridge := range seen {
		bridges = append(bridges, bridge)
	}
	sort.Strings(bridges)
	return bridges
}

func instanceReference(instance ports.InstanceInfo) string {
	return instance.Project + "/" + instance.Name
}
