package testvmsruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func syntheticBrokerMemory() (BrokerMemoryCapacity, error) {
	return BrokerMemoryCapacity{RAMLimit: brokerRAMBytes, SwapLimit: brokerSwapBytes,
		EffectiveRAMLimit: brokerRAMBytes, AllocationScopeVerified: true}, nil
}

func TestResourceStatusReportsLaterBuildOrCleanupRetry(t *testing.T) {
	f := newBaseRotationFixture(t)
	brokerMust(t, os.MkdirAll(f.rt.Config.StateDir, 0700))
	global := f.now.Add(2 * time.Minute)
	for _, delay := range []time.Duration{time.Minute, 5 * time.Minute} {
		build := f.now.Add(delay)
		registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("a", 32), RetryAfter: global, BuildRetries: map[string]imageRetry{
			f.recipe(EnvironmentContainer, ""): {After: build, Attempt: 1},
		}}
		brokerMust(t, writeJSONAtomic(f.rt.imageRegistryPath(), registry))
		want := global
		if build.After(want) {
			want = build
		}
		if got := f.rt.ResourceStatus(f.ctx, LeasePool{}).RetryAfter; !got.Equal(want) {
			t.Fatalf("reported retry deadline %s, want %s", got, want)
		}
	}
}

func TestResourceStatusIsReadOnlyAndSeparatesPhysicalUsage(t *testing.T) {
	cfg := fixtureConfig(t)
	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch strings.Join(args, " ") {
		case "query /1.0/storage-pools/default/resources":
			return []byte(`{"space":{"total":107374182400,"used":1073741824}}`), nil, nil
		case "query /1.0/storage-pools/default":
			return []byte(`{"driver":"zfs"}`), nil, nil
		default:
			return nil, nil, fmt.Errorf("status attempted unexpected operation: %v", args)
		}
	}}
	rt := Runtime{Config: cfg, Runner: runner, brokerMemoryProbe: syntheticBrokerMemory, Now: func() time.Time { return now }, cacheProbe: func(context.Context) (CacheUsage, error) {
		return CacheUsage{Driver: "zfs", ChargedBytes: 1234, Accounting: "conservative-shared-inclusive"}, nil
	}, memoryProbe: func() (MemoryCapacity, error) {
		return capPhysicalMemory(MemoryCapacity{Available: 32 << 30, VisibleAvailable: 32 << 30, scope: "synthetic-boundary",
			OuterHostEvidence: "unavailable: allocation boundary"}, 16<<30), nil
	}, usageProbe: func(_ context.Context, _ LeaseSlot) allocationUsage {
		return allocationUsage{disk: 5 << 30, diskKnown: true}
	}}
	empty := rt.ResourceStatus(context.Background(), LeasePool{})
	if empty.Budgets["memory_reserve_bytes"] != 4<<30 {
		t.Fatalf("incorrect default memory reserve: %+v", empty.Budgets)
	}
	if empty.MemoryAdmission == nil || empty.MemoryAdmission.Headroom != 12<<30 || empty.BrokerMemory == nil {
		t.Fatalf("memory arithmetic or own budget omitted: %+v", empty)
	}
	if len(empty.Bases) != 0 {
		t.Fatal("missing registry invented bases")
	}
	if _, err := os.Stat(rt.imageRegistryPath()); !os.IsNotExist(err) {
		t.Fatalf("status created registry: %v", err)
	}
	spec, _ := cfg.EnvironmentSpec(EnvironmentPair)
	registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("a", 32), LastError: "private/path and secret detail",
		Bases: []BaseImage{
			{Key: strings.Repeat("b", 64), Fingerprint: strings.Repeat("c", 64), Environment: EnvironmentPair, CreatedAt: now.Add(-time.Hour), Size: 42},
			{Key: strings.Repeat("f", 64), Fingerprint: strings.Repeat("0", 64), Environment: EnvironmentPair, Image: "ubuntu-24.04", CreatedAt: now, Size: 43},
			{Key: strings.Repeat("d", 64), Fingerprint: strings.Repeat("e", 64), Environment: EnvironmentPair, CreatedAt: now, Unusable: true},
		},
		Build: &BaseBuild{Environment: EnvironmentAndroid, Project: "private-builder-path", Memory: 8 << 30, Disk: 120 << 30},
	}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(rt.imageRegistryPath())
	value := rt.ResourceStatus(context.Background(), LeasePool{Slots: []LeaseSlot{{SlotID: "slot-001", State: SlotHeld, Environment: &spec, Reserved: true, LeaseID: "secret-lease"}}})
	if value.Storage == nil || value.Storage.Used != 1<<30 || value.Storage.BudgetUsed != 1<<30 || value.Storage.Free != 99<<30 || value.Storage.Driver != "zfs" {
		t.Fatalf("incorrect physical pool telemetry: %+v", value.Storage)
	}
	if value.Cache == nil || value.Cache.ChargedBytes != 1234 || value.Cache.PhysicalBytes != nil {
		t.Fatal("cache charge omitted or mislabeled physical")
	}
	if value.VirtualDiskCapacity != 2*budgetBytes(spec.Disk, "20GiB") || value.ReservedMemory != 0 || value.Builder.DiskPeak != 120<<30 {
		t.Fatal("reservations omitted or mixed with physical usage")
	}
	if value.MemoryAdmission.Headroom != 4<<30 || value.MemoryAdmission.PendingBuilder != 8<<30 || value.MemoryAdmission.PendingVM != 0 {
		t.Fatalf("builder promise hidden or held RAM counted twice: %+v", value.MemoryAdmission)
	}
	if len(value.Slots) != 1 || value.ConfirmedWorkingDisk != 5<<30 || value.WorkingDiskEvidence != "complete" ||
		value.Slots[0].RemainingDisk != value.VirtualDiskCapacity-5<<30 ||
		value.Slots[0].MemoryCommitment != 0 || value.Slots[0].RemainingMemory != 0 {
		t.Fatalf("measured working usage not separated from commitments: %+v", value)
	}
	rt.usageProbe = func(_ context.Context, _ LeaseSlot) allocationUsage {
		return allocationUsage{}
	}
	unknown := rt.ResourceStatus(context.Background(), LeasePool{Slots: []LeaseSlot{{SlotID: "slot-001", State: SlotHeld, Environment: &spec, Reserved: true}}})
	if unknown.WorkingDiskEvidence != "unknown" || len(unknown.Slots) != 1 || unknown.Slots[0].RemainingDisk != unknown.VirtualDiskCapacity || unknown.Slots[0].DiskEvidence != "unknown" ||
		unknown.Slots[0].MemoryCommitment != 0 || unknown.Slots[0].RemainingMemory != 0 {
		t.Fatalf("unknown usage received unsafe credit: %+v", unknown)
	}
	if value.OuterHostEvidence != "unavailable: allocation boundary" || !value.Bases[0].Current || value.Bases[0].AgeSeconds != 3600 {
		t.Fatal("missing scope/base age evidence")
	}
	if value.Memory == nil || value.Memory.Available != 16<<30 || !value.Memory.PhysicalAvailableKnown ||
		value.Memory.PhysicalAvailable != 16<<30 || value.Memory.OuterHostEvidence != value.OuterHostEvidence ||
		value.Memory.PeakAvailable || value.Memory.EventsAvailable {
		t.Fatal("physical MemAvailable was omitted or presented as full outer-host telemetry")
	}
	if value.Bases[0].Unusable || !value.Bases[2].Unusable || value.Bases[2].Current {
		t.Fatal("unusable image concealed or selected as current")
	}
	if value.Bases[0].Image != DefaultImage || value.Bases[1].Image != "ubuntu-24.04" || !value.Bases[1].Current || value.Builder.Image != DefaultImage {
		t.Fatal("status did not distinguish OS base identities")
	}
	body, _ := json.Marshal(value)
	for _, secret := range []string{"secret-lease", "private-builder-path", "private/path", registry.Owner} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("status leaked %s", secret)
		}
	}
	after, _ := os.ReadFile(rt.imageRegistryPath())
	if !bytes.Equal(before, after) {
		t.Fatal("status rewrote registry")
	}
}

func TestResourceStatusScalesRequestedVMCount(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.Memory, cfg.Disk = "4GiB", "20GiB"
			spec, err := cfg.EnvironmentSpec(EnvironmentPair)
			if err != nil {
				t.Fatal(err)
			}
			spec.Count = count
			rt := Runtime{
				Config:            cfg,
				brokerMemoryProbe: syntheticBrokerMemory,
				memoryProbe: func() (MemoryCapacity, error) {
					return MemoryCapacity{Available: 16 << 30}, nil
				},
				diskUsageProbe: func(context.Context) (uint64, error) { return 1 << 30, nil },
				cacheProbe:     func(context.Context) (CacheUsage, error) { return CacheUsage{}, nil },
				usageProbe: func(context.Context, LeaseSlot) allocationUsage {
					return allocationUsage{diskKnown: true}
				},
				Runner: &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
					switch strings.Join(args, " ") {
					case "query /1.0/storage-pools/default/resources":
						return []byte(`{"space":{"total":107374182400,"used":1073741824}}`), nil, nil
					case "query /1.0/storage-pools/default":
						return []byte(`{"driver":"zfs"}`), nil, nil
					default:
						return nil, nil, fmt.Errorf("unexpected status operation: %v", args)
					}
				}},
			}
			status := rt.ResourceStatus(context.Background(), LeasePool{Slots: []LeaseSlot{
				{SlotID: "slot-001", State: SlotProvisioning, Environment: &spec, Reserved: true},
			}})
			wantMemory, wantDisk := uint64(count)*(9<<29), uint64(count)*(20<<30)
			if len(status.Errors) != 0 || status.ReservedMemory != wantMemory || status.VirtualDiskCapacity != wantDisk || len(status.Slots) != 1 {
				t.Fatalf("wrong aggregate commitments: %+v", status)
			}
			if status.MemoryAdmission.Headroom != (12<<30)-wantMemory || status.MemoryAdmission.PendingVM != wantMemory {
				t.Fatalf("status arithmetic differs from admission: %+v", status.MemoryAdmission)
			}
			slot := status.Slots[0]
			if slot.MemoryCommitment != wantMemory || slot.RemainingMemory != wantMemory || slot.VirtualDiskCapacity != wantDisk || slot.RemainingDisk != wantDisk {
				t.Fatalf("wrong slot commitments: %+v", slot)
			}
			for _, state := range []SlotState{SlotHeld, SlotDraining, SlotQuarantined, SlotRecovering} {
				status := rt.ResourceStatus(context.Background(), LeasePool{Slots: []LeaseSlot{
					{SlotID: "slot-001", State: state, Environment: &spec, Reserved: true, ReadyAt: time.Now()},
				}})
				if len(status.Errors) != 0 || len(status.Slots) != 1 || status.ReservedMemory != 0 ||
					status.Slots[0].MemoryCommitment != 0 || status.Slots[0].RemainingMemory != 0 ||
					status.VirtualDiskCapacity != wantDisk || status.Slots[0].RemainingDisk != wantDisk {
					t.Fatalf("%s retained RAM or lost its disk promise: %+v", state, status)
				}
			}
		})
	}
}

func TestRefreshFailurePreservesPreviousBaseAndLeasePool(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.RecipeRoot = testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(cfg.RecipeRoot, "manifest.sha256"), []byte("fixture recipe"), 0600)
	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	rt := Runtime{Config: cfg, Now: func() time.Time { return now }, Runner: &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		if len(args) > 1 && args[0] == "image" && args[1] == "list" {
			return nil, nil, errors.New("upstream unavailable")
		}
		return nil, nil, fmt.Errorf("unexpected refresh mutation: %v", args)
	}}}
	registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("a", 32), Bases: []BaseImage{{Key: strings.Repeat("b", 64), Fingerprint: strings.Repeat("c", 64), Environment: EnvironmentPair, CreatedAt: now.Add(-time.Hour)}}}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		t.Fatal(err)
	}
	store := LeaseStore{Path: filepath.Join(cfg.StateDir, "leases.json"), SlotCount: 2}
	if err := rt.RefreshBase(context.Background(), store, EnvironmentPair); err == nil {
		t.Fatal("failed refresh reported success")
	}
	actual, err := rt.imageRegistry()
	if err != nil || len(actual.Bases) != 1 || actual.Bases[0].Fingerprint != registry.Bases[0].Fingerprint || actual.LastError != "base_build_failed" || !actual.latestRetryAfter().After(now) {
		t.Fatalf("failed refresh discarded current base or diagnostics: %+v %v", actual, err)
	}
	if _, err := os.Stat(store.Path); !os.IsNotExist(err) {
		t.Fatalf("refresh changed lease pool: %v", err)
	}
}
