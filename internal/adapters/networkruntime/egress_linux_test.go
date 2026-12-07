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
	directory := testkit.TempDir(t)
	owner := uint32(os.Geteuid())
	var scripts []string
	failure := errors.New("nft refused")
	var runErr error
	firewall := EgressFirewall{Directory: directory, OwnerUID: &owner, Run: func(_ context.Context, script string) error {
		scripts = append(scripts, script)
		return runErr
	}}
	record, err := firewall.ReadEgress()
	if err != nil || record != nil {
		t.Fatalf("absent record = %#v, %v", record, err)
	}
	want := yardnetwork.EgressRecord{Digest: "abc", Bridges: []string{"incusbr0"}}
	runErr = failure
	if err := firewall.ApplyEgress(context.Background(), "table", want); !errors.Is(err, failure) {
		t.Fatalf("failed nft apply = %v", err)
	}
	if record, err := firewall.ReadEgress(); err != nil || record != nil {
		t.Fatalf("failed apply was recorded: %#v, %v", record, err)
	}
	runErr = nil
	if err := firewall.ApplyEgress(context.Background(), "table", want); err != nil {
		t.Fatal(err)
	}
	record, err = firewall.ReadEgress()
	if err != nil || record == nil || !reflect.DeepEqual(*record, want) || len(scripts) != 2 {
		t.Fatalf("record = %#v, %v; scripts=%d", record, err, len(scripts))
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
