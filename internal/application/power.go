package application

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

var ErrPowerUnmanaged = errors.New("power intent is unmanaged")

type PowerIntent struct {
	Desired  domain.DesiredPower
	Imported bool
}

type PowerService struct {
	Instances ports.Incus
	Config    ports.InstanceConfigWriter
}

func (service PowerService) Converged(
	ctx context.Context,
	yard domain.Context,
) (bool, error) {
	if service.Instances == nil {
		return false, errors.New("Incus instance reader is required")
	}
	instance, err := service.Instances.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return false, err
	}
	return powerMetadataConverged(instance, yard)
}

func (service PowerService) Ensure(
	ctx context.Context,
	yard domain.Context,
) (PowerIntent, error) {
	if service.Instances == nil || service.Config == nil {
		return PowerIntent{}, errors.New("Incus instance reader and config writer are required")
	}
	instance, err := service.Instances.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return PowerIntent{}, err
	}
	values, intent, err := powerMetadataUpdate(instance, yard)
	if err != nil {
		return PowerIntent{}, err
	}
	if err := service.Config.SetInstanceConfig(
		ctx, yard.IncusProject, yard.YardInstanceName, values,
	); err != nil {
		return PowerIntent{}, err
	}
	return intent, nil
}

func (service PowerService) Intent(
	ctx context.Context,
	yard domain.Context,
) (PowerIntent, error) {
	if service.Instances == nil {
		return PowerIntent{}, errors.New("Incus instance reader is required")
	}
	instance, err := service.Instances.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return PowerIntent{}, err
	}
	metadata := parsePowerMetadata(instance)
	converged, err := managedPowerMetadataConverged(metadata, yard)
	if err != nil {
		return PowerIntent{}, err
	}
	if !converged {
		return PowerIntent{}, fmt.Errorf("%w: %s/%s", ErrPowerUnmanaged,
			yard.IncusProject, yard.YardInstanceName)
	}
	return PowerIntent{Desired: metadata.Desired.Value}, nil
}

func InitialPower(yard domain.Context) domain.DesiredPower {
	if yard.YardName == "" || yard.YardName == "default" || yard.NestedE2EVMs {
		return domain.PowerRunning
	}
	return domain.PowerStopped
}

func (service PowerService) Set(
	ctx context.Context,
	yard domain.Context,
	desired domain.DesiredPower,
	initialized bool,
) error {
	return service.set(ctx, yard, desired, initialized, nil)
}

func (service PowerService) set(
	ctx context.Context,
	yard domain.Context,
	desired domain.DesiredPower,
	initialized bool,
	extra map[string]string,
) error {
	if service.Instances == nil || service.Config == nil {
		return errors.New("Incus instance reader and config writer are required")
	}
	if desired != domain.PowerRunning && desired != domain.PowerStopped {
		return fmt.Errorf("invalid desired power %q", desired)
	}
	instance, err := service.Instances.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return err
	}
	if err := domain.NativeTargetOwnership(yard, instance.Config); err != nil {
		return err
	}
	name, bridge := powerIdentity(yard)
	values := map[string]string{
		powerAutostartKey:   "false",
		powerManagedKey:     "true",
		powerYardNameKey:    name,
		powerBridgeKey:      bridge,
		powerDesiredKey:     string(desired),
		powerInitializedKey: fmt.Sprint(initialized),
	}
	// A yard that already finished an init, including one from a release
	// before the completion mark, keeps that fact when a re-init clears
	// initialized, so its failure never makes it look never initialized.
	if !initialized && instance.Config[powerInitializedKey] == "true" {
		values[powerEverInitializedKey] = "true"
	}
	for key, value := range extra {
		values[key] = value
	}
	return service.Config.SetInstanceConfig(ctx, yard.IncusProject, yard.YardInstanceName, values)
}

// Commit records the desired power of a finished init and marks the yard
// initialized, and once and for all as having finished an init.
func (service PowerService) Commit(
	ctx context.Context,
	yard domain.Context,
	desired domain.DesiredPower,
) error {
	return service.set(ctx, yard, desired, true, map[string]string{powerEverInitializedKey: "true"})
}

type LifecycleRunner struct {
	Power       PowerService
	Physical    ports.AdapterRunner
	Yard        domain.Context
	AfterCommit func(context.Context, domain.Context) error
	// AlreadyStopped: the yard to stop is stopped, so the stop only commits desired power.
	AlreadyStopped bool
	// StopCommitLock, when set, is the host power lock held from the check that a stop
	// established stopped through its desired power commit, so the host guest-reset watcher,
	// which starts a yard under the same lock after rechecking its desired power, never
	// restarts a yard whose stop is being committed.
	StopCommitLock func(context.Context) (func(), error)
}

func (runner LifecycleRunner) Run(
	ctx context.Context,
	request domain.AdapterRequest,
	protected io.Reader,
) (domain.AdapterResult, string, error) {
	if request.Adapter != "lifecycle" || (request.Action != "start" && request.Action != "stop") {
		return domain.AdapterResult{}, "", errors.New("invalid lifecycle adapter request")
	}
	if runner.AlreadyStopped && request.Action == "stop" {
		if err := runner.commitStopped(ctx); err != nil {
			return domain.AdapterResult{}, "", err
		}
		return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: request.OperationID, Status: "ok",
			Output: map[string]any{"desiredPower": string(domain.PowerStopped)}}, "", nil
	}
	if runner.Physical == nil {
		return domain.AdapterResult{}, "", errors.New("physical lifecycle adapter is required")
	}
	if _, err := runner.Power.Ensure(ctx, runner.Yard); err != nil {
		return domain.AdapterResult{}, "", fmt.Errorf("prepare power metadata: %w", err)
	}
	physical := request
	physical.Arguments = append([]string{request.Action}, request.Arguments...)
	result, diagnostics, err := runner.Physical.Run(ctx, physical, protected)
	if err != nil || result.Status != "ok" {
		return result, diagnostics, err
	}
	desired := domain.PowerStopped
	if request.Action == "start" {
		desired = domain.PowerRunning
	}
	if err := runner.commit(ctx, desired); err != nil {
		return result, diagnostics, fmt.Errorf("physical %s succeeded but %w", request.Action, err)
	}
	if request.Action == "start" && runner.AfterCommit != nil {
		if err := runner.AfterCommit(ctx, runner.Yard); err != nil {
			return result, diagnostics, fmt.Errorf("desired power committed but publication retry failed: %w", err)
		}
	}
	if result.Output == nil {
		result.Output = make(map[string]any)
	}
	result.Output["desiredPower"] = string(desired)
	return result, diagnostics, nil
}

// commitStopped commits desired power stopped for a managed yard that is already stopped,
// so neither the guest-reset watcher nor the boot reconciler starts it again.
func (runner LifecycleRunner) commitStopped(ctx context.Context) error {
	if _, err := runner.Power.Ensure(ctx, runner.Yard); err != nil {
		return fmt.Errorf("prepare power metadata: %w", err)
	}
	if err := runner.commit(ctx, domain.PowerStopped); err != nil && !errors.Is(err, errStartedBeforeStop) {
		return fmt.Errorf("the yard is stopped but %w", err)
	} else if err != nil {
		return err
	}
	return nil
}

var errStartedBeforeStop = errors.New("the yard was started again before the stop could be committed; rerun yard stop")

// commit verifies that the yard is in the desired power state and commits it; a stop holds
// StopCommitLock from that check through the commit.
func (runner LifecycleRunner) commit(ctx context.Context, desired domain.DesiredPower) error {
	if desired == domain.PowerStopped && runner.StopCommitLock != nil {
		release, err := runner.StopCommitLock(ctx)
		if err != nil {
			return fmt.Errorf("desired power was not committed: %w", err)
		}
		defer release()
	}
	observed, err := runner.Power.Instances.Instance(ctx, runner.Yard.IncusProject, runner.Yard.YardInstanceName)
	if err != nil {
		return fmt.Errorf("desired power was not committed: verify physical power: %w", err)
	}
	if !strings.EqualFold(observed.Status, string(desired)) {
		if desired == domain.PowerStopped {
			return errStartedBeforeStop
		}
		return fmt.Errorf("the instance is not %s at the desired power commit", desired)
	}
	// Only init's finalize stage marks a yard initialized; start and stop keep
	// the mark, so a failed init stays visible until the yard's next init.
	initialized := parsePowerMetadata(observed).Initialized
	if err := runner.Power.Set(ctx, runner.Yard, desired, initialized.State == fieldValid && initialized.Value); err != nil {
		return fmt.Errorf("desired power was not committed: %w", err)
	}
	return nil
}

func powerMetadataConverged(instance ports.InstanceInfo, yard domain.Context) (bool, error) {
	metadata := parsePowerMetadata(instance)
	return managedPowerMetadataConverged(metadata, yard)
}

func managedPowerMetadataConverged(metadata powerMetadata, yard domain.Context) (bool, error) {
	if metadata.Managed.State == fieldAbsent || metadata.Managed.State == fieldEmpty {
		return false, nil
	}
	if metadata.Managed.State != fieldValid || !metadata.Managed.Value {
		return false, fmt.Errorf("%s/%s has invalid managed power metadata %q",
			yard.IncusProject, yard.YardInstanceName, metadata.Managed.Raw)
	}
	if metadata.Desired.State != fieldValid {
		return false, fmt.Errorf("%s/%s has invalid desired power %q",
			yard.IncusProject, yard.YardInstanceName, metadata.Desired.Raw)
	}
	if metadata.Initialized.State != fieldValid {
		return false, fmt.Errorf("%s/%s has invalid initialized power metadata %q",
			yard.IncusProject, yard.YardInstanceName, metadata.Initialized.Raw)
	}
	name, bridge := powerIdentity(yard)
	return metadata.YardName.Raw == name && metadata.Bridge.Raw == bridge &&
		metadata.Autostart.State == fieldValid && !metadata.Autostart.Value, nil
}

func powerMetadataUpdate(
	instance ports.InstanceInfo,
	yard domain.Context,
) (map[string]string, PowerIntent, error) {
	if err := domain.NativeTargetOwnership(yard, instance.Config); err != nil {
		return nil, PowerIntent{}, err
	}
	name, bridge := powerIdentity(yard)
	values := map[string]string{
		powerYardNameKey: name, powerBridgeKey: bridge, powerAutostartKey: "false",
	}
	metadata := parsePowerMetadata(instance)
	if metadata.Managed.State == fieldValid && metadata.Managed.Value {
		if _, err := managedPowerMetadataConverged(metadata, yard); err != nil {
			return nil, PowerIntent{}, err
		}
		return values, PowerIntent{Desired: metadata.Desired.Value}, nil
	}
	if metadata.Managed.State != fieldAbsent && metadata.Managed.State != fieldEmpty {
		return nil, PowerIntent{}, fmt.Errorf("%s/%s has invalid managed power metadata %q",
			yard.IncusProject, yard.YardInstanceName, metadata.Managed.Raw)
	}
	var desired domain.DesiredPower
	switch strings.ToLower(instance.Status) {
	case "running":
		desired = domain.PowerRunning
	case "stopped":
		desired = domain.PowerStopped
	default:
		return nil, PowerIntent{}, fmt.Errorf("cannot import %s/%s power state from %q",
			yard.IncusProject, yard.YardInstanceName, instance.Status)
	}
	values[powerManagedKey] = "true"
	values[powerDesiredKey] = string(desired)
	values[powerInitializedKey] = "true"
	values[powerEverInitializedKey] = "true"
	return values, PowerIntent{Desired: desired, Imported: true}, nil
}

func powerIdentity(yard domain.Context) (string, string) {
	name := yard.YardName
	if name == "" {
		name = "default"
	}
	bridge := yard.IncusBridge
	if bridge == "" {
		bridge = "incusbr0"
	}
	return name, bridge
}
