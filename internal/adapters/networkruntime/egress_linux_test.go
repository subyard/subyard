package networkruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestEgressFirewallRecordsOnlyAppliedRules(t *testing.T) {
	ctx := context.Background()
	directory := testkit.TempDir(t)
	owner := uint32(os.Geteuid())
	var scripts []string
	failure := errors.New("nft refused")
	var applyErr error
	firewall := EgressFirewall{Directory: directory, OwnerUID: &owner,
		NFT: func(_ context.Context, script string) error {
			scripts = append(scripts, script)
			return applyErr
		}}
	record, err := firewall.ReadEgress()
	if err != nil || record != nil {
		t.Fatalf("absent record = %#v, %v", record, err)
	}
	want := yardnetwork.EgressRecord{Digest: "abc", Bridge: "incusbr0"}
	applyErr = failure
	if err := firewall.ApplyEgress(ctx, "table", want); !errors.Is(err, failure) {
		t.Fatalf("failed nft apply = %v", err)
	}
	if record, err := firewall.ReadEgress(); err != nil || record != nil {
		t.Fatalf("failed apply was recorded: %#v, %v", record, err)
	}
	applyErr = nil
	if err := firewall.ApplyEgress(ctx, "table", want); err != nil {
		t.Fatal(err)
	}
	record, err = firewall.ReadEgress()
	if err != nil || record == nil || !reflect.DeepEqual(*record, want) {
		t.Fatalf("record = %#v, %v", record, err)
	}
	// Reads never touch the kernel: removal decisions follow the record.
	if len(scripts) != 2 || scripts[1] != "table" {
		t.Fatalf("nft scripts = %q", scripts)
	}
	path := filepath.Join(directory, egressRecordName)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("record mode = %v, %v", info, err)
	}
	// Operators may read the record; only its owner may change it.
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, err := firewall.ReadEgress(); err == nil {
		t.Fatal("accepted a group-writable egress record")
	}
	other := owner + 1
	firewall.OwnerUID = &other
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := firewall.ReadEgress(); err == nil {
		t.Fatal("accepted an egress record of another owner")
	}
}
