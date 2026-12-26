package testvmsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/config"
)

// CapacityError is safe to retry only when no working allocation was created.
// It deliberately contains no host paths or ambient configuration.
type CapacityError struct {
	Resource, Reason string
	// Cause replaces the message where the resource itself is not short. The
	// resource stays, because released clients know no other.
	Cause     string
	Admission *MemoryAdmission
}

var errIncusSilent = errors.New("incus does not answer")

// diskTelemetryError is a refusal for storage that cannot be measured.
func diskTelemetryError(reason string, err error) *CapacityError {
	refusal := &CapacityError{Resource: "disk", Reason: reason}
	if errors.Is(err, errIncusSilent) {
		refusal.Cause = "Incus in the test yard does not answer"
	}
	return refusal
}

func (err *CapacityError) Error() string {
	if err.Cause != "" {
		return err.Cause
	}
	message := "test environment capacity: " + err.Resource + ": " + err.Reason
	if err.Admission != nil {
		body, _ := json.Marshal(err.Admission)
		message += "; admission=" + string(body)
	}
	return message
}

type MemoryCapacity struct {
	Available              uint64 `json:"available_bytes"`
	VisibleAvailable       uint64 `json:"visible_available_bytes"`
	LimitingSource         string `json:"limiting_source"`
	CgroupHeadroom         uint64 `json:"cgroup_headroom_bytes"`
	PhysicalAvailable      uint64 `json:"physical_available_bytes"`
	PhysicalAvailableKnown bool   `json:"physical_available_known"`
	Current                uint64 `json:"cgroup_current_bytes"`
	Limit                  uint64 `json:"cgroup_limit_bytes"`
	Peak                   uint64 `json:"cgroup_peak_bytes,omitempty"`
	OOM                    uint64 `json:"cgroup_oom_events"`
	OOMKills               uint64 `json:"cgroup_oom_kills"`
	PeakAvailable          bool   `json:"peak_available"`
	EventsAvailable        bool   `json:"events_available"`
	LimitAvailable         bool   `json:"limit_available"`
	OuterHostEvidence      string `json:"outer_host_evidence"`
	// scope identifies the limiting cgroup and must match across admission samples.
	scope string
}

// The visible cgroup root bounds the broker and all its descendants. We also
// cap against visible MemAvailable, which may be virtualized by LXCFS. Broker
// admission adds a verified physical-owner bound in readMemoryCapacity.
func memoryCapacity(procRoot, cgroupRoot string) (MemoryCapacity, error) {
	return memoryCapacityForProcess(procRoot, cgroupRoot, "self")
}

func memoryCapacityForProcess(procRoot, cgroupRoot, process string) (MemoryCapacity, error) {
	var result MemoryCapacity
	result.OuterHostEvidence = "unavailable: allocation boundary"
	data, err := os.ReadFile(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return result, err
	}
	result.Available, err = parseMemAvailable(data)
	if err != nil {
		return result, err
	}
	result.VisibleAvailable = result.Available
	result.LimitingSource = "visible_meminfo"
	// Inspect all visible ancestors. A namespaced root may hide outer limits;
	// report that boundary explicitly instead of claiming physical-host evidence.
	membership, err := os.ReadFile(filepath.Join(procRoot, process, "cgroup"))
	if err != nil {
		return result, errors.New("cgroup membership unavailable")
	}
	membershipPath, err := brokerCgroupPath(string(membership))
	if err != nil {
		return result, errors.New("invalid unified cgroup membership")
	}
	path := strings.TrimPrefix(membershipPath, "/")
	root := filepath.Clean(cgroupRoot)
	current := filepath.Join(root, path)
	// The broker's own budget does not contain daemon-created guests/builders.
	// Exclude only our exact, verified top-level slice; retain its allocation parent.
	if path == brokerMemorySlice || strings.HasPrefix(path, brokerMemorySlice+"/") {
		if _, err := brokerMemoryCapacity(root); err != nil {
			return result, err
		}
		current = root
	}
	tightest := ^uint64(0)
	result.scope = root
	rootMissingLimit := false
	for {
		read := func(name string) (uint64, error) {
			body, err := os.ReadFile(filepath.Join(current, name))
			if err != nil {
				return 0, err
			}
			return strconv.ParseUint(strings.TrimSpace(string(body)), 10, 64)
		}
		limit, limitErr := os.ReadFile(filepath.Join(current, "memory.max"))
		if limitErr != nil {
			// The real host root has no memory.max interface. A missing
			// non-root controller is never silently interpreted as unlimited.
			controllers, controllerErr := os.ReadFile(filepath.Join(current, "cgroup.controllers"))
			if current != root || !os.IsNotExist(limitErr) || controllerErr != nil || !strings.Contains(" "+strings.TrimSpace(string(controllers))+" ", " memory ") {
				return result, errors.New("cgroup v2 memory limit unavailable")
			}
			rootMissingLimit = true
		} else {
			used, err := read("memory.current")
			if err != nil {
				return result, err
			}
			if current == root && !result.LimitAvailable {
				result.Current = used
			}
			if strings.TrimSpace(string(limit)) != "max" {
				maximum, err := strconv.ParseUint(strings.TrimSpace(string(limit)), 10, 64)
				if err != nil {
					return result, err
				}
				free := uint64(0)
				if used < maximum {
					free = maximum - used
				}
				if !result.LimitAvailable || free < tightest {
					tightest = free
					result.Limit, result.Current = maximum, used
					result.scope = current
				}
				result.LimitAvailable = true
				result.CgroupHeadroom = tightest
				if free <= result.Available {
					result.LimitingSource = "visible_cgroup"
				}
				result.Available = min(result.Available, free)
			}
		}
		if current == root {
			break
		}
		current = filepath.Dir(current)
	}
	// Peak and OOM counters must describe the selected limiting cgroup, not an
	// unrelated ancestor with larger historical numbers.
	if body, err := os.ReadFile(filepath.Join(result.scope, "memory.peak")); err == nil && !(rootMissingLimit && result.scope == root) {
		if result.Peak, err = strconv.ParseUint(strings.TrimSpace(string(body)), 10, 64); err != nil {
			return result, err
		}
		result.PeakAvailable = true
	}
	if body, err := os.ReadFile(filepath.Join(result.scope, "memory.events")); err == nil {
		result.EventsAvailable = true
		for _, line := range strings.Split(string(body), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			n, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return result, err
			}
			switch fields[0] {
			case "oom":
				result.OOM = n
			case "oom_kill":
				result.OOMKills = n
			}
		}
	}

	return result, nil
}

// MemoryAdmission uses saturating subtraction, so exhausted bounds never wrap.
// Required describes only this request; pending excludes that request.
type MemoryAdmission struct {
	Available         uint64    `json:"effective_available_bytes"`
	Reserve           uint64    `json:"reserve_bytes"`
	PendingVM         uint64    `json:"pending_vm_bytes"`
	PendingBuilder    uint64    `json:"pending_builder_bytes"`
	Headroom          uint64    `json:"headroom_bytes"`
	Required          uint64    `json:"required_bytes,omitempty"`
	Environment       string    `json:"type,omitempty"`
	Count             int       `json:"vm_count,omitempty"`
	SlotState         SlotState `json:"slot_state,omitempty"`
	LimitingSource    string    `json:"limiting_source"`
	VisibleAvailable  uint64    `json:"visible_available_bytes"`
	PhysicalAvailable uint64    `json:"physical_available_bytes"`
	PhysicalKnown     bool      `json:"physical_available_known"`
	CgroupHeadroom    uint64    `json:"cgroup_headroom_bytes"`
	CgroupKnown       bool      `json:"cgroup_limit_available"`
}

func memoryAdmission(memory MemoryCapacity, reserve, pendingVM, pendingBuilder, required uint64) MemoryAdmission {
	headroom := memory.Available
	for _, amount := range []uint64{reserve, pendingVM, pendingBuilder} {
		headroom -= min(headroom, amount)
	}
	return MemoryAdmission{Available: memory.Available, Reserve: reserve, PendingVM: pendingVM,
		PendingBuilder: pendingBuilder, Required: required, Headroom: headroom,
		LimitingSource: memory.LimitingSource, VisibleAvailable: memory.VisibleAvailable,
		PhysicalAvailable: memory.PhysicalAvailable, PhysicalKnown: memory.PhysicalAvailableKnown,
		CgroupHeadroom: memory.CgroupHeadroom, CgroupKnown: memory.LimitAvailable}
}

func budgetBytes(value, fallback string) uint64 {
	if value == "" {
		value = fallback
	}
	if value == "0GiB" { // An optional disk quota; physical reserves still apply.
		return 0
	}
	n, _ := sizeMiB(value)
	return uint64(n) * 1024 * 1024
}

type StorageCapacity struct {
	Total      uint64 `json:"total_bytes"`
	Used       uint64 `json:"used_bytes"`
	BudgetUsed uint64 `json:"budget_used_bytes"`
}

func (runtime *Runtime) storageCapacity(ctx context.Context) (StorageCapacity, error) {
	body, err := runtime.incus(ctx, "query", "/1.0/storage-pools/default/resources")
	if err != nil {
		return StorageCapacity{}, fmt.Errorf("%w: %w", errIncusSilent, err)
	}
	var response struct {
		Space struct {
			Total uint64 `json:"total"`
			Used  uint64 `json:"used"`
		} `json:"space"`
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		return StorageCapacity{}, err
	}
	if response.Space.Total == 0 || response.Space.Used > response.Space.Total {
		return StorageCapacity{}, errors.New("invalid pool capacity")
	}
	charged, err := runtime.diskBudgetUsage(ctx, response.Space.Used)
	if err != nil {
		return StorageCapacity{}, err
	}
	return StorageCapacity{Total: response.Space.Total, Used: response.Space.Used, BudgetUsed: charged}, nil
}

func environmentCommitment(spec EnvironmentSpec, overhead uint64) (memory, disk uint64) {
	if spec.Name == EnvironmentContainer {
		// No virtual disk or VM RAM promise. Admission still checks measured
		// physical usage, cache budget and the configured host reserves.
		return 0, 0
	}
	return uint64(spec.Count) * (budgetBytes(spec.Memory, "4GiB") + overhead),
		uint64(spec.Count) * budgetBytes(spec.Disk, "20GiB")
}

func pendingMemory(slot LeaseSlot, memory uint64) uint64 {
	// Cancellation can change provisioning to draining while a start is still
	// in flight. Keep its admitted promise until readiness or confirmed cleanup.
	if slot.State == SlotProvisioning || (slot.Reserved && slot.ReadyAt.IsZero() && slot.State != SlotHeld) {
		return memory
	}
	return 0
}

func (runtime *Runtime) outstandingCommitment(ctx context.Context, slot LeaseSlot, overhead uint64) (uint64, uint64, error) {
	spec := slot.Environment
	if spec == nil {
		legacy, err := runtime.Config.EnvironmentSpec(EnvironmentPair)
		if err != nil {
			return 0, 0, err
		}
		spec = &legacy
	}
	memory, disk := environmentCommitment(*spec, overhead)
	// Occupied guest RAM is already accounted for by host MemAvailable.
	memory = pendingMemory(slot, memory)
	used := runtime.allocationUsage(ctx, slot)
	return memory, disk - min(disk, used.disk), nil
}

// Admission covers pending RAM promises and bounded disk growth. Shared CoW
// blocks are counted only by Incus at the pool level.
func checkCapacity(memory MemoryCapacity, storage StorageCapacity, ram, disk, ramReserve, diskReserve, diskBudget uint64) error {
	if ram > memory.Available || ramReserve > memory.Available-ram {
		return &CapacityError{Resource: "memory", Reason: "insufficient confirmed memory reserve"}
	}
	if storage.Used > storage.Total {
		return &CapacityError{Resource: "disk", Reason: "invalid storage telemetry"}
	}
	free := storage.Total - storage.Used
	if disk > free || diskReserve > free-disk {
		return &CapacityError{Resource: "disk", Reason: "insufficient storage headroom"}
	}
	if diskBudget != 0 && (storage.BudgetUsed > diskBudget || disk > diskBudget-storage.BudgetUsed) {
		return &CapacityError{Resource: "disk", Reason: "broker disk budget exceeded"}
	}
	return nil
}

func (runtime *Runtime) reserveEnvironment(ctx context.Context, store LeaseStore, grant LeaseGrant, build *BaseBuild) error {
	return store.withLock(true, func(pool *LeasePool) error {
		slot, err := findSlot(pool, grant.SlotID)
		if err != nil {
			return err
		}
		if slot.State != SlotProvisioning || slot.LeaseID != grant.LeaseID ||
			slot.LeaseEpoch != grant.LeaseEpoch || slot.CapabilityHash != capabilityDigest(grant.Capability) {
			return ErrLeaseLost
		}
		if slot.Environment == nil {
			return errors.New("environment missing from reservation")
		}
		memory, err := runtime.readMemoryCapacity()
		if err != nil {
			return &CapacityError{Resource: "memory", Reason: "memory telemetry unavailable"}
		}
		memoryScope := memory.scope
		storageBefore, err := runtime.storageCapacity(ctx)
		if err != nil {
			return diskTelemetryError("storage telemetry unavailable", err)
		}
		memoryBefore := memory
		overhead := budgetBytes(runtime.Config.VMOverhead, config.DefaultTestVMOverhead)
		var ram, disk uint64
		for _, current := range pool.Slots {
			if current.SlotID != grant.SlotID && !current.Reserved && current.Environment != nil {
				continue
			}
			if current.State == SlotAvailable || current.State == SlotUnavailable {
				continue
			}
			m, d, err := runtime.outstandingCommitment(ctx, current, overhead)
			if err != nil {
				return err
			}
			ram += m
			disk += d
		}
		// Bound free space on both sides of disk sampling. Host RAM can change
		// concurrently; the later disk sample alone can double-count released
		// blocks that received allocation credit.
		memory, err = runtime.readMemoryCapacity()
		if err != nil || memory.scope != memoryScope {
			return &CapacityError{Resource: "memory", Reason: "memory telemetry unavailable"}
		}
		storage, err := runtime.storageCapacity(ctx)
		if err != nil {
			return diskTelemetryError("storage telemetry unavailable", err)
		}
		if memoryBefore.Available < memory.Available {
			memory = memoryBefore
		}
		storage.Total = min(storageBefore.Total, storage.Total)
		storage.Used = max(storageBefore.Used, storage.Used)
		storage.BudgetUsed = max(storageBefore.BudgetUsed, storage.BudgetUsed)
		var builderRAM, builderDisk uint64
		if build != nil {
			builderRAM, builderDisk = build.Memory, build.Disk
		}
		if err := checkCapacity(memory, storage, ram+builderRAM, disk+builderDisk,
			budgetBytes(runtime.Config.MemoryReserve, config.DefaultTestVMMemoryReserve), budgetBytes(runtime.Config.DiskReserve, config.DefaultTestVMDiskReserve),
			budgetBytes(runtime.Config.DiskBudget, config.DefaultTestVMDiskBudget)); err != nil {
			var capacity *CapacityError
			if errors.As(err, &capacity) && capacity.Resource == "memory" {
				required, _ := environmentCommitment(*slot.Environment, overhead)
				evidence := memoryAdmission(memory, budgetBytes(runtime.Config.MemoryReserve, config.DefaultTestVMMemoryReserve), ram-min(ram, required), builderRAM, required)
				evidence.Environment, evidence.Count = slot.Environment.Name, slot.Environment.Count
				evidence.SlotState = slot.State
				capacity.Admission = &evidence
			}
			return err
		}
		slot.Reserved = true
		return nil
	})
}

func (runtime *Runtime) capacityEvidence(ctx context.Context) string {
	value, err := runtime.readMemoryCapacityContext(ctx)
	if err != nil {
		return "memory telemetry unavailable"
	}
	body, err := json.Marshal(value)
	if err != nil {
		return "memory telemetry unavailable"
	}
	return fmt.Sprintf("memory capacity %s", body)
}

func (runtime *Runtime) readMemoryCapacity() (MemoryCapacity, error) {
	return runtime.readMemoryCapacityContext(context.Background())
}

func (runtime *Runtime) readMemoryCapacityContext(ctx context.Context) (MemoryCapacity, error) {
	if runtime.memoryProbe != nil {
		return runtime.memoryProbe()
	}
	if !runtime.Config.Enabled {
		return memoryCapacity("/proc", "/sys/fs/cgroup")
	}
	// Incus launches QEMU/builders from its daemon, independently of the
	// broker worker. Preserve the daemon's applicable source ancestors, including
	// an operator's finite system.slice/incus.service ceiling, before physical RAM.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	runner := runtime.Runner
	if runner == nil {
		runner = ProcessRunner{}
	}
	body, _, err := runner.Run(ctx, "systemctl", []string{"show", "incus.service", "--property=MainPID", "--value"}, nil, nil)
	pid, parseErr := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 32)
	if err != nil || parseErr != nil || pid <= 1 {
		return MemoryCapacity{}, errors.New("guest launch memory scope unavailable")
	}
	visible, err := memoryCapacityForProcess("/proc", "/sys/fs/cgroup", strconv.FormatUint(pid, 10))
	if err != nil {
		return visible, err
	}
	physical, err := readHostMemoryAvailable(hostMemoryPath)
	if err != nil {
		return visible, err
	}
	return capPhysicalMemory(visible, physical), nil
}
