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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestFacadeDisposableAdmissionAndLegacyRequestRejection(t *testing.T) {
	store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
	cfg := fixtureConfig(t)
	var output bytes.Buffer
	facade := Facade{
		Store: store, Output: &output,
		EnvironmentSpec: func(name string) (EnvironmentSpec, error) {
			return cfg.environmentSpecForArch(name, "amd64")
		},
	}
	for _, command := range []string{"acquire ignored", "acquire-v2 ignored", "acquire-v3 unknown ignored"} {
		if err := facade.Run(command); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(store.Path); !os.IsNotExist(err) {
			t.Fatalf("unsupported request mutated state: %v", err)
		}
		output.Reset()
	}
	facade.OnAcquire = func(_ context.Context, grant LeaseGrant, _ string) (LeaseGrant, error) {
		if grant.Environment == nil || grant.Environment.Name != EnvironmentAndroid || grant.Environment.Count != 1 {
			t.Fatalf("environment = %#v", grant.Environment)
		}
		if err := store.mutateOwned(grant, func(slot *LeaseSlot, _ time.Time) error { slot.Reserved = true; return nil }); err != nil {
			t.Fatal(err)
		}
		evidence := memoryAdmission(capPhysicalMemory(MemoryCapacity{Available: 32 << 30, VisibleAvailable: 32 << 30}, 10<<30), 4<<30, 0, 0, 17<<29)
		evidence.Environment, evidence.Count = grant.Environment.Name, grant.Environment.Count
		return grant, &CapacityError{Resource: "memory", Reason: "insufficient capacity", Admission: &evidence}
	}
	command := "acquire-v3 android-test client SHA256:key yard Project run tests " + fixturePublicKey(t) + " slot-001"
	if err := facade.Run(command); err != nil {
		t.Fatal(err)
	}
	var response facadeResponse
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Code != "capacity" || response.Reason != "memory" || response.Grant != nil {
		t.Fatalf("capacity result: %s", output.String())
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(output.Bytes(), &envelope); err != nil || len(envelope) != 5 {
		t.Fatalf("changed released capacity envelope: %s (%v)", output.String(), err)
	}
	for _, name := range []string{"schema_version", "status", "code", "reason", "message"} {
		if envelope[name] == nil {
			t.Fatalf("missing retained capacity field %s", name)
		}
	}
	_, snapshot, found := strings.Cut(response.Message, "; admission=")
	var evidence MemoryAdmission
	if !found || len(response.Message) > 1024 || json.Unmarshal([]byte(snapshot), &evidence) != nil || evidence.Required != 17<<29 || evidence.Headroom != 6<<30 || evidence.PhysicalAvailable != 10<<30 {
		t.Fatalf("capacity arithmetic truncated or incorrect: %s", response.Message)
	}
	slot, err := storeSlot(store, "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if slot.State != SlotAvailable || slot.Environment != nil || slot.Reserved {
		t.Fatalf("admission leaked reservation: %#v", slot)
	}
}

func TestDisposableGenerationAndReservationRemainUntilVerifiedDrain(t *testing.T) {
	store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
	cfg := fixtureConfig(t)
	spec, err := cfg.environmentSpecForArch(EnvironmentAndroid, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.mutateOwned(first, func(slot *LeaseSlot, _ time.Time) error {
		slot.Reserved = true
		slot.BaseFingerprint = "base"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginDrain(first); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishDrain(first.SlotID, errors.New("delete failed")); err != nil {
		t.Fatal(err)
	}
	slot, _ := storeSlot(store, first.SlotID)
	if slot.State != SlotQuarantined || !slot.Reserved || slot.BaseFingerprint != "base" || slot.Environment == nil {
		t.Fatalf("failed drain lost reservation/pin: %#v", slot)
	}
	if _, _, err := store.BeginScheduledRecovery(first.SlotID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinishRecovery(first.SlotID, nil, "", ""); err != nil {
		t.Fatal(err)
	}
	second, err := store.AcquireV3Slot(spec, "next", "SHA256:next", "yard", "Project", "next", "tests", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if second.ResourceGeneration <= first.ResourceGeneration || second.LeaseEpoch <= first.LeaseEpoch {
		t.Fatalf("reused allocation identity: first=%#v second=%#v", first, second)
	}
	if err := store.AbortProvisioning(first); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale abort = %v", err)
	}
	slot, _ = storeSlot(store, second.SlotID)
	if slot.State != SlotProvisioning || slot.LeaseID != second.LeaseID {
		t.Fatal("stale abort changed replacement")
	}
}

func TestDisposableDeletionRequiresEveryExactMarkerAndVerifiedStop(t *testing.T) {
	for _, mismatch := range []string{"", "generation", "epoch", "running", "inventory", "foreign", "delete"} {
		t.Run(mismatch, func(t *testing.T) {
			cfg := fixtureConfig(t)
			spec, _ := cfg.environmentSpecForArch(EnvironmentAndroid, "amd64")
			cfg = cfg.withEnvironment(spec)
			deleted := false
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				joined := strings.Join(args, " ")
				switch joined {
				case "project list --format csv -c n":
					return []byte(cfg.Project + "\n"), nil, nil
				case "project get " + cfg.Project + " user.subyard.managed":
					return []byte(managedMarker), nil, nil
				case "operation list --project " + cfg.Project + " --format json":
					return []byte("[]"), nil, nil
				case "list --project " + cfg.Project + " -f csv -c n":
					if mismatch == "inventory" {
						return nil, nil, errors.New("inventory unavailable")
					}
					if mismatch == "foreign" {
						return []byte("foreign\n"), nil, nil
					}
					if deleted {
						return nil, nil, nil
					}
					return []byte(cfg.vm(1) + "\n"), nil, nil
				case "config get " + cfg.vm(1) + " user.subyard.managed --project " + cfg.Project:
					return []byte(managedMarker), nil, nil
				case "config get " + cfg.vm(1) + " user.subyard.generation --project " + cfg.Project:
					if mismatch == "generation" {
						return []byte("8"), nil, nil
					}
					return []byte("9"), nil, nil
				case "config get " + cfg.vm(1) + " user.subyard.lease-epoch --project " + cfg.Project:
					if mismatch == "epoch" {
						return []byte("2"), nil, nil
					}
					return []byte("3"), nil, nil
				case "list " + cfg.vm(1) + " --project " + cfg.Project + " -f csv -c ns":
					if mismatch == "running" {
						return []byte(args[1] + ",RUNNING"), nil, nil
					}
					return []byte(args[1] + ",STOPPED"), nil, nil
				case "delete " + cfg.vm(1) + " --project " + cfg.Project:
					if mismatch == "delete" {
						return nil, nil, errors.New("delete failed")
					}
					deleted = true
					return nil, nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected call %s", joined)
			}}
			runtime := Runtime{Config: cfg, Runner: runner, allocation: &LeaseIdentity{SlotID: "slot-001", ResourceGeneration: 9, LeaseEpoch: 3}}
			err := runtime.deleteAllocation(context.Background())
			if (err == nil) != (mismatch == "") || deleted != (mismatch == "") {
				t.Fatalf("delete mismatch=%q deleted=%v err=%v", mismatch, deleted, err)
			}
		})
	}
}

func TestFutureLeaseSchemaCannotBeOverwrittenByRecovery(t *testing.T) {
	path := filepath.Join(testkit.TempDir(t), "leases.json")
	original := []byte(`{"schema_version":` + strconv.Itoa(LeaseFencedSchemaVersion+1) + `,"resource_type":"agent-e2e","resource_id":"test-vms"}`)
	testkit.WriteFile(t, path, original, 0600)
	store := LeaseStore{Path: path, SlotCount: 1}
	if err := store.BeginRecovery("slot-001"); !errors.Is(err, ErrUnsupportedLeaseState) {
		t.Fatalf("future schema recovery = %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("future schema overwritten")
	}
}

func TestRecoveryPreservesLegacyDataUntilExplicitRetirement(t *testing.T) {
	cfg := fixtureConfig(t)
	runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		return nil, nil, fmt.Errorf("unexpected physical action %s", strings.Join(args, " "))
	}}
	runtime := Runtime{Config: cfg, Runner: runner}
	slot := LeaseSlot{SlotID: "slot-001", ResourceGeneration: 7, State: SlotQuarantined, LegacyRetained: true}
	if err := runtime.rebuildSlotPair(context.Background(), slot); !errors.Is(err, ErrLegacyRetained) {
		t.Fatalf("legacy recovery error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("automatic recovery touched retained data: %#v", runner.calls)
	}
	store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
	testkit.WriteFile(t, store.Path, []byte(`{"schema_version":1,"resource_type":"agent-e2e","resource_id":"test-vms","slots":[{"slot_id":"slot-001","resource_generation":7,"lease_epoch":0,"state":"available"}]}`), 0600)
	stale := LeaseIdentity{SlotID: "slot-001", ResourceGeneration: 6, LeaseEpoch: 0}
	if err := runtime.RetireLegacySlot(context.Background(), store, stale); !errors.Is(err, ErrLeaseTargetStale) {
		t.Fatalf("stale retirement error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatal("stale retirement touched retained data")
	}
}

func TestCancelledAllocationWaitsForNativeCreationAndFencesLateGuest(t *testing.T) {
	for _, initial := range []string{"active", "unknown", "unavailable", "late-operation", "late-completed"} {
		t.Run(initial, func(t *testing.T) {
			cfg := fixtureConfig(t)
			spec, _ := cfg.EnvironmentSpec(EnvironmentPair)
			cfg = cfg.withEnvironment(spec)
			store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
			grant, err := store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.mutateOwned(grant, func(slot *LeaseSlot, _ time.Time) error {
				slot.Reserved = true
				slot.BaseFingerprint = "base"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.BeginDrain(grant); err != nil {
				t.Fatal(err)
			}
			phase := initial
			operationReads := 0
			initContext, cancelInit := context.WithCancel(context.Background())
			defer cancelInit()
			exists, deleted, foreign := false, false, true
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch command {
				case "project list --format csv -c n":
					return []byte(cfg.Project), nil, nil
				case "project get " + cfg.Project + " user.subyard.managed":
					return []byte(managedMarker), nil, nil
				case "operation list --project " + cfg.Project + " --format json":
					operationReads++
					if phase == "late-completed" && operationReads == 2 {
						exists = true // Creation finished between the earlier inventory and terminal proof.
					}
					if phase == "late-operation" && operationReads == 1 {
						return []byte("[]"), nil, nil
					}
					switch phase {
					case "active", "late-operation":
						return []byte(`[
							{"id":"00000000-0000-0000-0000-000000000002","description":"Executing command","status_code":103,"metadata":{"secret":"private-exec-token"}},
							{"id":"00000000-0000-0000-0000-000000000001","description":"Creating instance","status_code":103},
							{"id":"00000000-0000-0000-0000-000000000003","description":"Completed task","status_code":200}
						]`), nil, nil
					case "unknown":
						return []byte(`null`), nil, nil
					case "unavailable":
						return nil, nil, errors.New("native operation inventory unavailable")
					}
					return []byte(`[{"class":"task","description":"Creating instance","status_code":200}]`), nil, nil
				case "list --project " + cfg.Project + " -f csv -c n":
					if exists && !deleted {
						return []byte(cfg.vm(1)), nil, nil
					}
					return nil, nil, nil
				case "config get " + cfg.vm(1) + " user.subyard.managed --project " + cfg.Project:
					return []byte(managedMarker), nil, nil
				case "config get " + cfg.vm(1) + " user.subyard.generation --project " + cfg.Project:
					value := grant.ResourceGeneration
					if foreign {
						value++
					}
					return []byte(strconv.FormatUint(value, 10)), nil, nil
				case "config get " + cfg.vm(1) + " user.subyard.lease-epoch --project " + cfg.Project:
					return []byte(strconv.FormatUint(grant.LeaseEpoch, 10)), nil, nil
				case "list " + cfg.vm(1) + " --project " + cfg.Project + " -f csv -c ns":
					return []byte(args[1] + ",STOPPED"), nil, nil
				case "delete " + cfg.vm(1) + " --project " + cfg.Project:
					deleted = true
					return nil, nil, nil
				}
				if strings.HasPrefix(command, "init ") {
					for _, marker := range []string{"user.subyard.generation=" + strconv.FormatUint(grant.ResourceGeneration, 10), "user.subyard.lease-epoch=" + strconv.FormatUint(grant.LeaseEpoch, 10)} {
						if !strings.Contains(command, marker) {
							t.Fatalf("native init omitted atomic allocation marker %s", marker)
						}
					}
					cancelInit() // The server accepted creation before its native client died.
					return nil, nil, context.Canceled
				}
				return nil, nil, fmt.Errorf("unexpected native call %s", command)
			}}
			runtime := Runtime{Config: cfg, Runner: runner, allocation: &LeaseIdentity{SlotID: grant.SlotID, ResourceGeneration: grant.ResourceGeneration, LeaseEpoch: grant.LeaseEpoch}}
			if err := runtime.initVM(initContext, cfg.vm(1)); !errors.Is(err, context.Canceled) || initContext.Err() == nil {
				t.Fatalf("native init cancellation missing: %v", err)
			}
			cleanupErr := runtime.deleteAllocation(context.Background())
			if cleanupErr == nil {
				t.Fatal("cancelled init was treated as absent while native creation was active or unknown")
			}
			if phase == "active" || phase == "late-operation" {
				const want = `allocation operation still in progress: id="00000000-0000-0000-0000-000000000001" description="Creating instance"; allocation operation still in progress: id="00000000-0000-0000-0000-000000000002" description="Executing command"`
				if cleanupErr.Error() != want {
					t.Fatalf("unexpected operation diagnostics: %v", cleanupErr)
				}
			}
			if err := store.FinishDrain(grant.SlotID, cleanupErr); err != nil {
				t.Fatal(err)
			}
			slot, err := storeSlot(store, grant.SlotID)
			if err != nil || slot.State != SlotQuarantined || !slot.Reserved || slot.BaseFingerprint != "base" || deleted {
				t.Fatalf("uncertain creation released accounting: %#v %v", slot, err)
			}
			if _, err := store.AcquireV3Slot(spec, "next", "SHA256:next", "yard", "Project", "next", "tests", "slot-001"); !errors.Is(err, ErrLeaseBusy) {
				t.Fatalf("uncertain slot was reusable: %v", err)
			}
			// The server finishes after its client died. A late VM must still carry this
			// exact allocation's markers before recovery may delete it and clear budget.
			phase = "terminal"
			exists = true
			if err := runtime.deleteAllocation(context.Background()); err == nil || deleted {
				t.Fatalf("late foreign generation was deleted: %v", err)
			}
			foreign = false
			if _, _, err := store.BeginScheduledRecovery(grant.SlotID, true); err != nil {
				t.Fatal(err)
			}
			if err := runtime.deleteAllocation(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !deleted {
				t.Fatal("late matching guest survived recovery")
			}
			if _, err := store.FinishRecovery(grant.SlotID, nil, "", ""); err != nil {
				t.Fatal(err)
			}
			slot, err = storeSlot(store, grant.SlotID)
			if err != nil || slot.State != SlotAvailable || slot.Reserved || slot.BaseFingerprint != "" {
				t.Fatalf("verified cleanup did not clear budget: %#v %v", slot, err)
			}
		})
	}
}
