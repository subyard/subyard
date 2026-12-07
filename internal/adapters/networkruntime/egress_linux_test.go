package networkruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestEgressFirewallRecordsOnlyAppliedRules(t *testing.T) {
	ctx := context.Background()
	directory := testkit.TempDir(t)
	owner := uint32(os.Geteuid())
	var calls []string
	failure := errors.New("nft refused")
	var applyErr error
	tablePresent := true
	firewall := EgressFirewall{Directory: directory, OwnerUID: &owner,
		NFT: func(_ context.Context, script string, arguments ...string) error {
			calls = append(calls, strings.Join(arguments, " "))
			if arguments[0] == "list" && !tablePresent {
				return errors.New("no such table")
			}
			if arguments[0] == "-f" {
				return applyErr
			}
			return nil
		}}
	record, err := firewall.ReadEgress(ctx)
	if err != nil || record != nil {
		t.Fatalf("absent record = %#v, %v", record, err)
	}
	want := yardnetwork.EgressRecord{Digest: "abc", Bridge: "incusbr0"}
	applyErr = failure
	if err := firewall.ApplyEgress(ctx, "table", want); !errors.Is(err, failure) {
		t.Fatalf("failed nft apply = %v", err)
	}
	if record, err := firewall.ReadEgress(ctx); err != nil || record != nil {
		t.Fatalf("failed apply was recorded: %#v, %v", record, err)
	}
	applyErr = nil
	if err := firewall.ApplyEgress(ctx, "table", want); err != nil {
		t.Fatal(err)
	}
	record, err = firewall.ReadEgress(ctx)
	if err != nil || record == nil || !reflect.DeepEqual(*record, want) {
		t.Fatalf("record = %#v, %v", record, err)
	}
	if calls[len(calls)-1] != "list table inet subyard_egress" {
		t.Fatalf("the record owner did not verify the kernel table: %q", calls)
	}
	// A flushed kernel ruleset leaves a stale record: that is not applied.
	tablePresent = false
	if record, err := firewall.ReadEgress(ctx); err != nil || record != nil {
		t.Fatalf("record without its kernel table = %#v, %v", record, err)
	}
	tablePresent = true
	path := filepath.Join(directory, egressRecordName)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("record mode = %v, %v", info, err)
	}
	// Operators may read the record; only its owner may change it.
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, err := firewall.ReadEgress(ctx); err == nil {
		t.Fatal("accepted a group-writable egress record")
	}
	other := owner + 1
	firewall.OwnerUID = &other
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := firewall.ReadEgress(ctx); err == nil {
		t.Fatal("accepted an egress record of another owner")
	}
}
