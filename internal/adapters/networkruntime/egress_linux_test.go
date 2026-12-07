package networkruntime

import (
	"context"
	"errors"
	"net/netip"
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

func TestEgressFirewallReadsConnectedPrefixes(t *testing.T) {
	directory := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(directory, "route"), []byte(strings.Join([]string{
		"Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT",
		"eth0\t00000000\t0102A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0", // default via 192.168.2.1
		"eth0\t00030251\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0", // 81.2.3.0/24, a public LAN
		"eth0\t0102A8C0\t00000000\t0005\t0\t0\t100\tFFFFFFFF\t0\t0\t0", // on-link host route to the gateway
		"eth0\t00320A0A\t0102A8C0\t0003\t0\t0\t100\t00FFFFFF\t0\t0\t0", // 10.10.50.0/24 via a gateway
		"incusbr0\t0012860A\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0",
		"wg0\t0000080A\t00000000\t0000\t0\t0\t0\t0000FFFF\t0\t0\t0", // down
	}, "\n")+"\n"), 0o644)
	testkit.WriteFile(t, filepath.Join(directory, "ipv6_route"), []byte(strings.Join([]string{
		"2a021234567800010000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000100 00000001 00000000 00000001     eth0",
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 00000003     eth0",
		"fd427777777700000000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000100 00000001 00000000 00000001 incusbr0",
		"00000000000000000000000000000001 80 00000000000000000000000000000000 00 00000000000000000000000000000000 00000000 00000001 00000000 80200001       lo",
		"2a021234567800010000000000000005 80 00000000000000000000000000000000 00 00000000000000000000000000000000 00000000 00000001 00000000 80200001     eth0",
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200       lo",
	}, "\n")+"\n"), 0o644)
	prefixes, err := EgressFirewall{RouteDirectory: directory}.ConnectedPrefixes("incusbr0")
	want := []netip.Prefix{netip.MustParsePrefix("81.2.3.0/24"), netip.MustParsePrefix("192.168.2.1/32"),
		netip.MustParsePrefix("2a02:1234:5678:1::/64")}
	if err != nil || !reflect.DeepEqual(prefixes, want) {
		t.Fatalf("connected prefixes = %v, %v; want %v", prefixes, err, want)
	}
	testkit.WriteFile(t, filepath.Join(directory, "route"), []byte("Iface\nbroken\n"), 0o644)
	if _, err := (EgressFirewall{RouteDirectory: directory}).ConnectedPrefixes("incusbr0"); err == nil {
		t.Fatal("accepted a malformed route table")
	}
}
