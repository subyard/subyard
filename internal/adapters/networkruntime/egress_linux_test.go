package networkruntime

import (
	"context"
	"errors"
	"net"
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
	var scripts []string
	failure := errors.New("nft refused")
	var applyErr error
	firewall := EgressFirewall{Directory: directory, OwnerUID: &owner,
		NFT: func(_ context.Context, script string) error {
			scripts = append(scripts, script)
			return applyErr
		},
		Epoch: func() (string, error) { return "", nil }}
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

func TestEgressFirewallReadsConnectedPrefixes(t *testing.T) {
	cidr := func(text string) net.Addr {
		ip, network, err := net.ParseCIDR(text)
		if err != nil {
			t.Fatal(err)
		}
		network.IP = ip
		return network
	}
	up := net.FlagUp
	for _, test := range []struct {
		name       string
		interfaces []HostInterface
		want       []string
	}{
		{"IPv4 only host", []HostInterface{
			{Name: "lo", Flags: up | net.FlagLoopback, Addresses: []net.Addr{cidr("127.0.0.1/8")}},
			{Name: "eth0", Flags: up, Addresses: []net.Addr{cidr("192.168.1.20/24")}},
		}, []string{"192.168.1.0/24"}},
		{"LAN, public LAN and global IPv6", []HostInterface{
			{Name: "eth0", Flags: up, Addresses: []net.Addr{cidr("81.2.3.4/24"), cidr("2a02:1234:5678:1::5/64"),
				cidr("fe80::1/64"), cidr("fd00::5/64")}},
			{Name: "incusbr0", Flags: up, Addresses: []net.Addr{cidr("10.134.18.1/24")}},
			{Name: "eth1", Addresses: []net.Addr{cidr("10.20.0.1/16")}}, // down
		}, []string{"81.2.3.0/24", "2a02:1234:5678:1::/64", "fd00::/64"}},
		{"tunnel addresses", []HostInterface{
			{Name: "wg0", Flags: up, Addresses: []net.Addr{cidr("10.8.0.2/32"), cidr("100.101.1.2/32"), cidr("fd7a:115c:a1e0::5/128")}},
		}, []string{"10.8.0.2/32", "100.101.1.2/32", "fd7a:115c:a1e0::5/128"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			firewall := EgressFirewall{Interfaces: func() []HostInterface { return test.interfaces }}
			prefixes, err := firewall.ConnectedPrefixes("incusbr0")
			var got []string
			for _, prefix := range prefixes {
				got = append(got, prefix.String())
			}
			if err != nil || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("connected prefixes = %v, %v; want %v", got, err, test.want)
			}
		})
	}
	if _, err := (EgressFirewall{}).ConnectedPrefixes("incusbr0"); err != nil {
		t.Fatalf("host interfaces: %v", err)
	}
}

func TestEgressFirewallRecordsTheFirewallEpochBesideTheRecord(t *testing.T) {
	ctx := context.Background()
	directory := testkit.TempDir(t)
	owner := uint32(os.Geteuid())
	epoch := "100"
	var order []string
	firewall := EgressFirewall{Directory: directory, OwnerUID: &owner,
		NFT:   func(context.Context, string) error { order = append(order, "nft"); epoch = "after"; return nil },
		Epoch: func() (string, error) { order = append(order, "epoch"); return epoch, nil }}
	if err := firewall.ApplyEgress(ctx, "table", yardnetwork.EgressRecord{Digest: "abc", Bridge: "incusbr0"}); err != nil {
		t.Fatal(err)
	}
	// The epoch is read before the transaction, so a flush during it shows.
	if !reflect.DeepEqual(order, []string{"epoch", "nft"}) {
		t.Fatalf("order = %q", order)
	}
	record, err := firewall.ReadEgress()
	if err != nil || record == nil || record.Epoch != "100" {
		t.Fatalf("record = %#v, %v", record, err)
	}
	// Earlier releases decode the record strictly: the epoch is not in it.
	content, err := os.ReadFile(filepath.Join(directory, egressRecordName))
	if err != nil || strings.Contains(string(content), "100") {
		t.Fatalf("record content = %s, %v", content, err)
	}
	// A record an earlier release rewrote keeps no stale epoch.
	if err := os.WriteFile(filepath.Join(directory, egressRecordName), []byte(`{"digest":"def","baseDigest":"","bridge":"incusbr0"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if record, err = firewall.ReadEgress(); err != nil || record == nil || record.Epoch != "" {
		t.Fatalf("legacy record = %#v, %v", record, err)
	}
}

// Without nft no table can exist unless a record names a bridge.
func TestEgressFirewallRemovesWithoutNFTOnlyWhenNothingWasApplied(t *testing.T) {
	ctx := context.Background()
	directory := testkit.TempDir(t)
	owner := uint32(os.Geteuid())
	nftErr := error(nil)
	firewall := EgressFirewall{Directory: directory, OwnerUID: &owner,
		NFT:   func(context.Context, string) error { return nftErr },
		Epoch: func() (string, error) { return "", nil }}
	removal := yardnetwork.EgressRecord{Digest: "removal"}
	nftErr = errNFTMissing
	if err := firewall.ApplyEgress(ctx, "removal", removal); err != nil {
		t.Fatalf("removal without nft and without rules = %v", err)
	}
	nftErr = nil
	if err := firewall.ApplyEgress(ctx, "table", yardnetwork.EgressRecord{Digest: "abc", Bridge: "incusbr0"}); err != nil {
		t.Fatal(err)
	}
	nftErr = errNFTMissing
	if err := firewall.ApplyEgress(ctx, "removal", removal); !errors.Is(err, errNFTMissing) {
		t.Fatalf("removal without nft after rules were applied = %v", err)
	}
	if record, err := firewall.ReadEgress(); err != nil || record == nil || record.Bridge != "incusbr0" {
		t.Fatalf("a failed removal changed the record: %#v, %v", record, err)
	}
}

// On a systemd host an unreadable epoch fails the apply instead of
// recording rules whose flush would go unnoticed.
func TestEgressFirewallRefusesToRecordWithoutAnEpoch(t *testing.T) {
	ctx := context.Background()
	directory := testkit.TempDir(t)
	owner := uint32(os.Geteuid())
	failure := errors.New("system bus unavailable")
	applied := false
	firewall := EgressFirewall{Directory: directory, OwnerUID: &owner,
		NFT:   func(context.Context, string) error { applied = true; return nil },
		Epoch: func() (string, error) { return "", failure }}
	if err := firewall.ApplyEgress(ctx, "table", yardnetwork.EgressRecord{Digest: "abc", Bridge: "incusbr0"}); !errors.Is(err, failure) || applied {
		t.Fatalf("apply without epoch = %v, applied=%t", err, applied)
	}
	if record, err := firewall.ReadEgress(); err != nil || record != nil {
		t.Fatalf("apply without epoch was recorded: %#v, %v", record, err)
	}
}
