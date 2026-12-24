package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Service changes the power of one yard.
type Service struct {
	Loaded config.Loaded
	Incus  ports.IncusReader
	// Network is the host network policy of the yard; nil without one.
	Network func() *yardnetwork.Service
	// InstalledOwner reads the account the yard runs with.
	InstalledOwner func(context.Context) Owner
	// NativeAdapters: the physical adapters change this host, which may need
	// privileges first. NativePolicy says the same of the network policy.
	NativeAdapters, NativePolicy bool
	AdapterContext               func(domain.Context) map[string]string
	DispatcherPath               string
	// CompleteDiskTmp completes a pending disk-backed /tmp of the started yard
	// once guard admits it. supported is false on a platform without one.
	CompleteDiskTmp func(ctx context.Context, guard func() error) (supported bool, err error)
	Profiles        Profiles
}

// Privileges acquires the host privileges of a change, asking when it must.
type Privileges interface {
	NetworkManagerActive(context.Context) (bool, error)
	// PrepareNetworkManager prepares the check of NetworkManager's settings.
	PrepareNetworkManager(context.Context) error
	PrepareSudo(context.Context) error
	SudoPreauthorized() bool
}

// Reporter shows the progress of a change as it happens.
type Reporter interface {
	// Diagnostics is the adapter's own output.
	Diagnostics(string)
	Started(domain.Context)
	Stopped(domain.Context)
	// StopRecorded: the yard was already stopped; only its desired power changed.
	StopRecorded(domain.Context)
	// PublicationRetryPending: publications wait for addresses and nothing retries them.
	PublicationRetryPending(yard domain.Context, addresses []string, cause error)
	DiskTmpActive(domain.Context)
	DiskTmpPending(yard domain.Context, cause error)
	WaitingForProfiles()
}

// Run is one confirmed operation.
type Run struct {
	Orchestrator *application.Orchestrator
	Plan         domain.OperationPlan
	Privileges   Privileges
	Reporter     Reporter
}

// Startup activates the resource that starts with the yard. The zero value
// belongs to a stop.
type Startup struct {
	// Scope identifies the selected startup resources, and Approved is the
	// scope the plan captured. Scope is nil for a stop.
	Scope    func(context.Context) (string, error)
	Approved string
	// Lock and Refresh, nil without a startup resource, hold the yard's
	// integrations and recheck the captured activation.
	Lock    func(context.Context) (func(), error)
	Refresh func(context.Context) error
	Apply   func(ctx context.Context, operationID string) error
}

// Execute carries out the confirmed change and what follows a start.
func (service Service) Execute(ctx context.Context, execution *Execution, startup Startup, run Run) (domain.AdapterResult, error) {
	if err := service.Observe(ctx, execution); err != nil {
		return domain.AdapterResult{}, err
	}
	if startup.Scope != nil {
		current, err := startup.Scope(ctx)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if current != startup.Approved {
			return domain.AdapterResult{}, fmt.Errorf("%w: startup resource scope changed", domain.ErrPlanStale)
		}
	}
	if startup.Refresh != nil {
		unlock, err := startup.Lock(ctx)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		defer unlock()
		if err := startup.Refresh(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		if service.NativePolicy {
			if err := run.Privileges.PrepareSudo(ctx); err != nil {
				return domain.AdapterResult{}, fmt.Errorf("start needs root to activate its startup resource: %w", err)
			}
		}
	}
	result, err := service.ChangePower(ctx, execution, run)
	if err != nil || result.Status != "ok" {
		return result, err
	}
	if err := service.finishDiskTmp(ctx, execution, run.Reporter); err != nil {
		return result, err
	}
	if startup.Apply != nil {
		if err := startup.Apply(ctx, run.Plan.OperationID); err != nil {
			return result, fmt.Errorf("yard started but resource activation is pending: %w", err)
		}
	}
	if execution.Action == "start" {
		return result, service.Profiles.WaitReady(ctx, service.Loaded, execution.Started, run.Reporter)
	}
	return result, nil
}

// Observe captures the target, or checks that it still is the captured one,
// and assesses the work left.
func (service Service) Observe(
	ctx context.Context,
	execution *Execution,
) error {
	if execution == nil {
		return nil
	}
	yard := service.Loaded.Context
	instance, err := service.Incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return err
	}
	// Init is the repair of a yard that has never finished it; start would only
	// boot a guest whose installed state does not exist yet. Refuse before any
	// power change, at planning and again before execution.
	if execution.Action == "start" && application.InstanceNeverInitialized(instance) {
		name := yard.YardName
		if name == "" {
			name = "default"
		}
		next := "yard init"
		if domain.SafeName(name) {
			next = "yard -Y " + name + " init"
		}
		return fmt.Errorf("yard %s has not completed its first init; run %s", name, next)
	}
	metadata := instance
	metadata.Status = ""
	if execution.Observed != nil {
		approved := *execution.Observed
		approved.Status = ""
		if appoperation.StateDigest(approved) != appoperation.StateDigest(metadata) {
			return fmt.Errorf("%w: lifecycle target metadata changed", domain.ErrPlanStale)
		}
		if execution.Action == "stop" && strings.EqualFold(execution.status, "stopped") && !strings.EqualFold(instance.Status, "stopped") {
			return fmt.Errorf("%w: stopped lifecycle target requires new work", domain.ErrPlanStale)
		}
	} else {
		payload, _ := json.Marshal(instance)
		var copy ports.InstanceInfo
		_ = json.Unmarshal(payload, &copy)
		execution.Observed = &copy
	}
	desired := "stopped"
	if execution.Action == "start" {
		desired = "running"
	}
	execution.Changed = !strings.EqualFold(instance.Status, desired)
	execution.status = instance.Status
	if execution.Action == "start" && !execution.Changed && execution.Observed.Config["user.subyard.vm_cpu_weight"] != "" {
		scheduler, ok := service.Incus.(interface {
			VMCPUConverged(context.Context, string, string, bool) (bool, error)
		})
		if !ok {
			return errors.New("native VM host CPU scheduling is unavailable")
		}
		execution.vmCPUReady, err = scheduler.VMCPUConverged(ctx, yard.IncusProject, yard.YardInstanceName, false)
		if err != nil {
			return err
		}
	}
	steps := execution.Steps(yard)
	if execution.approvedSteps != nil {
		return domain.CheckOperationSteps(execution.approvedSteps, steps)
	}
	execution.approvedSteps = domain.CloneOperationSteps(steps)
	return nil
}

// BindOwner captures the installed account a stop addresses, or checks that it
// still is the captured one.
func (service Service) BindOwner(ctx context.Context, execution *Execution) error {
	if execution.Action != "stop" || !execution.Changed {
		return nil
	}
	owner := service.InstalledOwner(ctx)
	if execution.Owner != nil && *execution.Owner != owner {
		return fmt.Errorf("%w: installed lifecycle owner changed", domain.ErrPlanStale)
	}
	execution.Owner = &owner
	return nil
}

// ChangePower runs the physical change and commits the desired power.
func (service Service) ChangePower(
	ctx context.Context,
	execution *Execution,
	run Run,
) (domain.AdapterResult, error) {
	yard, plan, orchestrator := service.Loaded.Context, run.Plan, run.Orchestrator
	if execution == nil {
		return domain.AdapterResult{}, errors.New("lifecycle execution is required")
	}
	if execution.Observed == nil {
		return domain.AdapterResult{}, errors.New("captured lifecycle target is required")
	}
	if err := service.Observe(ctx, execution); err != nil {
		return domain.AdapterResult{}, err
	}
	if execution.Action == "stop" && !execution.Changed {
		if !execution.recordsStop() {
			return domain.AdapterResult{Schema: 1, OperationID: plan.OperationID, Status: "ok"}, nil
		}
		power, err := PowerService(service.Incus)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		orchestrator.Runner = application.LifecycleRunner{Power: power, Yard: yard, AlreadyStopped: true, StopCommitLock: service.stopCommitLock()}
		result, _, err := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
			Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Adapter: "lifecycle", Action: "stop",
		}, nil)
		if err == nil {
			run.Reporter.StopRecorded(yard)
		}
		return result, err
	}
	if execution.Action == "start" && service.NativeAdapters {
		if err := service.PrepareRoot(ctx, execution, run.Privileges); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := run.Privileges.PrepareNetworkManager(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
	}
	power, err := PowerService(service.Incus)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if err := service.BindOwner(ctx, execution); err != nil {
		return domain.AdapterResult{}, err
	}
	contextValues := service.AdapterContext(yard)
	if execution.Owner != nil {
		execution.Owner.Apply(contextValues)
	}
	contextValues["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
	if weight := execution.Observed.Config["user.subyard.vm_cpu_weight"]; weight != "" {
		contextValues["VM_CPU_WEIGHT"] = weight
		contextValues["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
	}
	arguments := make([]string, 0, 1)
	if execution.Force {
		arguments = append(arguments, "--force")
	}
	if execution.Action == "start" && run.Privileges.SudoPreauthorized() {
		contextValues["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	}
	physical := orchestrator.Runner
	var stopCommitLock func(context.Context) (func(), error)
	if execution.Action == "stop" {
		stopCommitLock = service.stopCommitLock()
	}
	var unscheduled []string // addresses of publications whose retry could not be scheduled
	var retryErr error
	orchestrator.Runner = application.LifecycleRunner{
		Power:    power,
		Physical: physical, Yard: yard, StopCommitLock: stopCommitLock,
		AfterCommit: func(ctx context.Context, yard domain.Context) error {
			instance, err := power.Instances.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
			waiting := ownerpublication.Deferred(instance)
			if err != nil || len(waiting) == 0 {
				return err
			}
			retryResult, diagnostics, err := physical.Run(ctx, domain.AdapterRequest{Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Adapter: "lifecycle", Action: "start", Arguments: []string{"start", "--publication-retry-only"}, Context: contextValues}, nil)
			if err == nil && retryResult.Status != "ok" {
				err = errors.New("publication retry scheduling failed")
			}
			if err != nil && ctx.Err() == nil {
				// The yard is up and its power committed. This start can defer a publication
				// itself, too late to ask for root.
				run.Reporter.Diagnostics(diagnostics)
				unscheduled, retryErr = waiting, err
				return nil
			}
			return err
		},
	}
	request := domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID,
		Adapter: "lifecycle", Action: execution.Action, Arguments: arguments, Context: contextValues,
	}
	var result domain.AdapterResult
	var stderr string
	runAdapter := func() error {
		if execution.Action == "start" {
			execution.Started = time.Now()
		}
		var runErr error
		result, stderr, runErr = orchestrator.RunAdapter(ctx, plan, request, nil)
		return runErr
	}
	if execution.Action == "start" {
		network := service.Network()
		if network == nil {
			return domain.AdapterResult{}, errors.New("Incus network policy adapter is unavailable")
		}
		err = network.WithStart(ctx, yardnetwork.ContextYard(yard), runAdapter)
	} else {
		err = runAdapter()
	}
	run.Reporter.Diagnostics(stderr)
	if err == nil && result.Status == "ok" {
		if execution.Action == "start" {
			run.Reporter.Started(yard)
			if retryErr != nil {
				run.Reporter.PublicationRetryPending(yard, unscheduled, retryErr)
			}
		} else {
			run.Reporter.Stopped(yard)
		}
	}
	return result, err
}

// PrepareRoot asks for root when a start has root steps, before its first change: a refusal
// after that would leave the start half done.
func (service Service) PrepareRoot(ctx context.Context, execution *Execution, privileges Privileges) error {
	steps, err := service.rootSteps(ctx, execution, privileges)
	if err != nil || len(steps) == 0 {
		return err
	}
	if err := privileges.PrepareSudo(ctx); err != nil {
		return fmt.Errorf("start needs root to %s: %w", strings.Join(steps, " and to "), err)
	}
	return nil
}

// rootSteps lists what a start is known to do as root, apart from reading NetworkManager's
// settings and activating a startup resource, which Execute asks for. A new root step of start
// belongs here.
func (service Service) rootSteps(ctx context.Context, execution *Execution, privileges Privileges) ([]string, error) {
	var steps []string
	if execution.Observed.Config["user.subyard.vm_cpu_weight"] != "" {
		ready, err := service.vmCPUConverged(ctx, execution)
		if err != nil {
			return nil, err
		}
		if !ready {
			steps = append(steps, "apply the VM CPU weight")
		}
	}
	if execution.Changed && execution.Observed.Config["user.subyard.disk_tmp"] != "v1" {
		// The completion restarts the yard, and that start reads NetworkManager's settings as root.
		active, err := privileges.NetworkManagerActive(ctx)
		if err != nil {
			return nil, err
		}
		if active {
			steps = append(steps, "complete disk-backed /tmp")
		}
	}
	if waiting := ownerpublication.Deferred(*execution.Observed); len(waiting) != 0 {
		steps = append(steps, "schedule the publication retry for "+strings.Join(waiting, ", "))
	}
	return steps, nil
}

// vmCPUConverged: a running yard already has its host CPU scheduling.
func (service Service) vmCPUConverged(ctx context.Context, execution *Execution) (bool, error) {
	if execution.Changed {
		return false, nil
	}
	scheduler, ok := service.Incus.(interface {
		VMCPUConverged(context.Context, string, string, bool) (bool, error)
	})
	if !ok {
		return false, errors.New("native VM host CPU scheduling is unavailable")
	}
	yard := service.Loaded.Context
	ready, err := scheduler.VMCPUConverged(ctx, yard.IncusProject, yard.YardInstanceName, false)
	if err != nil {
		return false, err
	}
	execution.vmCPUReady = ready
	if execution.approvedSteps != nil {
		if err := domain.CheckOperationSteps(execution.approvedSteps, execution.Steps(yard)); err != nil {
			return false, err
		}
	}
	return ready, nil
}

// PowerService commits the power of instances of incus.
func PowerService(incus ports.IncusReader) (application.PowerService, error) {
	configWriter, ok := incus.(ports.InstanceConfigWriter)
	if !ok {
		return application.PowerService{}, errors.New("Incus instance config writer is required")
	}
	return application.PowerService{Instances: incus, Config: configWriter}, nil
}

// stopCommitLock is the host power lock a stop holds while it commits desired power, or nil
// on a host whose lock was never initialized: no guest-reset watcher starts yards there.
func (service Service) stopCommitLock() func(context.Context) (func(), error) {
	network := service.Network()
	if network == nil || network.Lock == nil {
		return nil
	}
	if ready, ok := network.Lock.(interface{ Ready() error }); ok && ready.Ready() != nil {
		return nil
	}
	return network.Lock.Acquire
}
