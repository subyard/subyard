package testvms_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/testvmsruntime"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestServicePoolFenceIsAtomicWithAdmissionAndDoesNotRevokeBeforeStop(t *testing.T) {
	store := testvmsruntime.LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 2}
	original, err := store.AcquireSlot("original", "SHA256:key", "", "service-fence", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkHeld(original); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	approved := testvmsruntime.PoolOperationBinding(pool)
	// A grant after the outer observation but before the native fence invalidates it.
	replacement, err := store.AcquireSlot("replacement", "SHA256:key", "", "service-fence", "slot-002")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FenceExpectedPool(approved); !errors.Is(err, testvmsruntime.ErrLeaseTargetStale) {
		t.Fatalf("late grant admitted to old drain: %v", err)
	}
	pool, err = store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if pool.AdmissionClosed || pool.Slots[0].State != testvmsruntime.SlotHeld || pool.Slots[1].LeaseEpoch != replacement.LeaseEpoch {
		t.Fatal("stale fence changed allocations")
	}
	if err := store.FenceExpectedPool(testvmsruntime.PoolOperationBinding(pool)); err != nil {
		t.Fatal(err)
	}
	fenced, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if fenced.SchemaVersion != testvmsruntime.LeaseFencedSchemaVersion || !fenced.AdmissionClosed {
		t.Fatal("fence was not published through the incompatible-reader boundary")
	}
	if _, err := store.Renew(original); err != nil {
		t.Fatalf("fence revoked existing holder before native stop: %v", err)
	}
	if err := store.BeginDrain(replacement); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishDrain(replacement.SlotID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcquireSlot("new", "SHA256:key", "", "service-fence", "slot-002"); !errors.Is(err, testvmsruntime.ErrLeaseBusy) {
		t.Fatalf("slot reused after native fence: %v", err)
	}
	if err := store.BeginDrainAll("native service stop"); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishDrain(original.SlotID, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.OpenAdmission(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcquireSlot("restarted", "SHA256:key", "", "service-fence", "slot-002"); err != nil {
		t.Fatalf("explicit restart did not reopen admission: %v", err)
	}
}

func TestServiceProfileAndNativePoolBindingAgree(t *testing.T) {
	store := testvmsruntime.LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 2}
	if _, err := store.AcquireSlot("fixture", "SHA256:key", "", "service-binding", "slot-001"); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"status": "ok", "pool": pool})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("python3", "-B", "-c", `import json,runpy,sys; module=runpy.run_path('service-binding.py');print(module['project_pool'](json.load(sys.stdin))['binding'])`)
	command.Stdin = bytes.NewReader(payload)
	actual, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(actual)) != testvmsruntime.PoolOperationBinding(pool) {
		t.Fatal("profile/native binding encoding differs")
	}
}

// The live work handler lists provisioning, held and draining leases with
// their yard and counts established SSH connections; any failure is reported
// by its exit status, which core treats as live work.
func TestServiceLiveWorkHandlerListsLeasesAndSSHConnections(t *testing.T) {
	store := testvmsruntime.LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 4}
	held, err := store.AcquireSlot("held", "SHA256:key", "", "live-work", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkHeld(held); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcquireSlot("provisioning", "SHA256:key", "", "live-work", "slot-002"); err != nil {
		t.Fatal(err)
	}
	draining, err := store.AcquireSlot("draining", "SHA256:key", "", "live-work", "slot-003")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BeginDrain(draining); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	pool.Slots[0].Yard = "client-a"
	status, err := json.Marshal(map[string]any{"status": "ok", "pool": pool})
	if err != nil {
		t.Fatal(err)
	}
	tables := "  sl  local_address rem_address   st tx_queue rx_queue\n" +
		"   0: 00000000:0016 00000000:0000 0A 00000000:00000000\n" +
		"   1: 0A00000A:0016 0A000001:C350 01 00000000:00000000\n" +
		"   2: 0A00000A:9C40 0A000001:0016 01 00000000:00000000\n" +
		"   0: 00000000000000000000000000000000:0016 00000000000000000000000001000000:D431 01 00000000:00000000\n"
	bin := testkit.TempDir(t)
	data := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(data, "status.json"), status, 0o644)
	testkit.WriteFile(t, filepath.Join(data, "tcp"), []byte(tables), 0o644)
	fake := "#!/bin/sh\n[ \"$1 $2 $3 $4 $5\" = 'exec yard-test --project subyard-test --' ] || exit 9\nshift 5\n" +
		"case \"$1\" in /usr/local/libexec/subyard/test-vms-inner) cat '" + filepath.Join(data, "status.json") + "' ;; sh) cat '" + filepath.Join(data, "tcp") + "' ;; *) exit 8 ;; esac\n"
	testkit.WriteFile(t, filepath.Join(bin, "incus"), []byte(fake), 0o755)
	run := func() ([]byte, error) {
		command := exec.Command("python3", "-B", "service-live-work.py", "--project", "subyard-test", "--instance", "yard-test")
		command.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		return command.Output()
	}
	output, err := run()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version": 1, "items": [{"kind": "lease", "id": "slot-001", "state": "held", "yard": "client-a"}, {"kind": "lease", "id": "slot-002", "state": "provisioning"}, {"kind": "lease", "id": "slot-003", "state": "draining"}, {"kind": "ssh-connections", "id": "2", "state": "established"}]}`
	if strings.TrimSpace(string(output)) != want {
		t.Fatalf("live work: %s", output)
	}
	testkit.WriteFile(t, filepath.Join(data, "status.json"), []byte(`{"status":"error"}`), 0o644)
	if output, err := run(); err == nil || len(output) != 0 {
		t.Fatalf("unreadable broker status reported idle: %s %v", output, err)
	}
}
