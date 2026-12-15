package yardnetwork_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	. "github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

func egressNetworks() map[string]Network {
	return map[string]Network{"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.80.0.1/24", "ipv6.address": "fd42::1/64"}}}
}

func TestRenderEgressDeniesHostAndSpecialUseFromTheBridge(t *testing.T) {
	script, err := RenderEgress("incusbr0", egressNetworks(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(script, "add table inet subyard_egress\ndelete table inet subyard_egress\ntable inet subyard_egress {\n") {
		t.Fatalf("script does not replace the table atomically:\n%s", script)
	}
	for _, rule := range []string{
		"type filter hook input priority filter; policy accept;",
		"iifname \"incusbr0\" jump yard_input",
		"type filter hook forward priority filter; policy accept;",
		"iifname \"incusbr0\" oifname != \"incusbr0\" jump yard_forward",
		"ct direction reply accept",
		"ip daddr { 10.80.0.1, 255.255.255.255 } udp dport 67 accept",
		"ip6 daddr ff02::1:2 udp dport 547 accept",
		"ip daddr 10.80.0.1 meta l4proto { tcp, udp } th dport 53 accept",
		"ip6 daddr fd42::1 meta l4proto { tcp, udp } th dport 53 accept",
		// dnsmasq may advertise its link-local address as the IPv6 resolver.
		"ip6 daddr fe80::/10 meta l4proto { tcp, udp } th dport 53 accept",
		"icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept",
		"\t\tdrop\n\t}",
		"ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, " +
			"192.0.0.0/24, 192.0.2.0/24, 192.168.0.0/16, 198.18.0.0/15, 198.51.100.0/24, 203.0.113.0/24, " +
			"224.0.0.0/4, 240.0.0.0/4 } drop",
		"ip6 daddr { 64:ff9b::/96, 64:ff9b:1::/48, fc00::/7, fe80::/10, ff00::/8 } drop",
	} {
		if !strings.Contains(script, rule) {
			t.Errorf("script lacks %q:\n%s", rule, script)
		}
	}
	// Base chains never drop by policy: only bridge traffic reaches a drop.
	if strings.Contains(script, "policy drop") || strings.Count(script, "accept;") != 2 {
		t.Fatalf("base chains must accept other traffic:\n%s", script)
	}
	removal, err := RenderEgress("", nil, nil)
	if err != nil || removal != "add table inet subyard_egress\ndelete table inet subyard_egress\n" {
		t.Fatalf("removal script = %q, %v", removal, err)
	}
	for _, bridge := range []string{"missing", "eth0\" accept #"} {
		if _, err := RenderEgress(bridge, egressNetworks(), nil); err == nil {
			t.Fatalf("rendered rules for unmanaged bridge %q", bridge)
		}
	}
	external := egressNetworks()
	uplinked := external["incusbr0"]
	uplinked.ForeignPorts = []string{"eth1"}
	external["incusbr0"] = uplinked
	if _, err := RenderEgress("incusbr0", external, nil); !errors.Is(err, ErrForeignBridgePort) || !strings.Contains(err.Error(), "eth1") {
		t.Fatalf("rendered rules for a bridge with an uplink: %v", err)
	}
	// A configured uplink refuses only once it is a port.
	external["incusbr0"].Config["bridge.external_interfaces"] = "eth1"
	uplinked.ForeignPorts = nil
	external["incusbr0"] = uplinked
	if _, err := RenderEgress("incusbr0", external, nil); err != nil {
		t.Fatalf("an absent configured uplink refused: %v", err)
	}
}

func TestRenderEgressDeniesTheHostConnectedPrefixes(t *testing.T) {
	var connected []netip.Prefix
	for _, text := range []string{
		"81.2.3.0/24", "81.2.3.128/25", // a public-space LAN and a route inside it
		"10.1.0.0/16", "100.101.0.0/16", // inside the special-use and CGNAT/tailnet ranges
		"0.0.0.0/0", "::/0", // default routes stay open
		"0.0.0.0/1", "128.0.0.0/1", "2000::/3", "8.0.0.0/7", // tunnels carrying all traffic
		"2a02:1234:5678:1::/64", "2001:db8:77::/64", // global IPv6 LANs
		"fe80::/64", "fd7a:115c:a1e0::/48", // link-local and tailnet unique-local
	} {
		connected = append(connected, netip.MustParsePrefix(text))
	}
	script, err := RenderEgress("incusbr0", egressNetworks(), connected)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		"ip daddr { 0.0.0.0/8, 10.0.0.0/8, 81.2.3.0/24, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, " +
			"192.0.0.0/24, 192.0.2.0/24, 192.168.0.0/16, 198.18.0.0/15, 198.51.100.0/24, 203.0.113.0/24, " +
			"224.0.0.0/4, 240.0.0.0/4 } drop",
		"ip6 daddr { 64:ff9b::/96, 64:ff9b:1::/48, 2001:db8:77::/64, 2a02:1234:5678:1::/64, fc00::/7, fe80::/10, ff00::/8 } drop",
	} {
		if !strings.Contains(script, rule) {
			t.Errorf("script lacks %q:\n%s", rule, script)
		}
	}
}

func TestHostPrefixChangesAreReportOnlyDrift(t *testing.T) {
	h, s, egress := isolatedEgressHost(t)
	ctx := context.Background()
	if err := s.ApplyEgress(ctx, ""); err != nil || startRefusal(s, h) != nil {
		t.Fatalf("initial apply: %v", err)
	}
	egress.Connected = []netip.Prefix{netip.MustParsePrefix("81.2.3.0/24")}
	// Changed host networks are drift for status and reconcile, not a start refusal.
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start after a new host LAN = %v", err)
	}
	if err := s.CheckEgress(ctx, ""); !errors.Is(err, ErrEgressHostNetworksChanged) {
		t.Fatalf("a new host LAN was not drift: %v", err)
	}
	if err := s.ApplyEgress(ctx, ""); err != nil || s.CheckEgress(ctx, "") != nil || !strings.Contains(egress.Script, "81.2.3.0/24") {
		t.Fatalf("reapply did not deny the new host LAN: %v\n%s", err, egress.Script)
	}
}

func isolatedEgressHost(t *testing.T) (*memoryHost, Service, *yardnetworktest.Egress) {
	t.Helper()
	h := newMemoryHost()
	s := bootService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	egress := &yardnetworktest.Egress{}
	s.Egress = egress
	return h, s, egress
}

func startRefusal(s Service, h *memoryHost) error {
	started := false
	err := s.WithStart(context.Background(), fixtureYards(h)[0], func() error { started = true; return nil })
	if err != nil && started {
		return errors.New("started despite a refusal")
	}
	return err
}

func TestStartRefusesUntilHostEgressMatchesThePolicy(t *testing.T) {
	h, s, egress := isolatedEgressHost(t)
	ctx := context.Background()
	if err := startRefusal(s, h); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("start without egress rules = %v", err)
	}
	if err := s.CheckEgress(ctx, "incusbr0"); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("egress check without rules = %v", err)
	}
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(egress.Script, "iifname \"incusbr0\" jump") || egress.Record.Bridge != "incusbr0" {
		t.Fatalf("applied rules do not cover the bound bridge: %#v", egress.Record)
	}
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start with current egress rules: %v", err)
	}
	if err := s.CheckEgress(ctx, "incusbr0"); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyEgress(ctx, "otherbr0"); err == nil {
		t.Fatal("applied rules for a bridge other than the isolated one")
	}

	// A changed gateway invalidates the applied DNS exception.
	network := h.Snapshot.Networks["incusbr0"]
	network.Config["ipv6.address"] = "fd42::1/64"
	h.Snapshot.Networks["incusbr0"] = network
	if err := startRefusal(s, h); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("start with stale gateway rules = %v", err)
	}
	if err := s.ApplyEgress(ctx, ""); err != nil || startRefusal(s, h) != nil {
		t.Fatalf("reapply did not converge: %v", err)
	}

	off := false
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{Isolation: &off})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	// Leftover drop-only rules are drift for reconcile, never a start refusal.
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start with leftover egress rules = %v", err)
	}
	if err := s.CheckEgress(ctx, "incusbr0"); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("leftover egress rules were not drift: %v", err)
	}
	// Removal follows the record alone, also after a flushed kernel ruleset.
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if egress.Script != "add table inet subyard_egress\ndelete table inet subyard_egress\n" || egress.Record.Bridge != "" {
		t.Fatalf("disabled isolation kept rules: %q %#v", egress.Script, egress.Record)
	}
	// Each converge runs the removal again and keeps the same state.
	script, record := egress.Script, *egress.Record
	if err := s.ApplyEgress(ctx, ""); err != nil || egress.Script != script || *egress.Record != record || s.CheckEgress(ctx, "incusbr0") != nil {
		t.Fatalf("removed rules were not idempotent: %v %q %+v", err, egress.Script, egress.Record)
	}
}

func TestStartCollectsEgressWithPolicyDrift(t *testing.T) {
	h, s, _ := isolatedEgressHost(t)
	h.Snapshot.Yards[0].ACL.Ingress = nil
	err := s.Check(context.Background(), fixtureYards(h)[0])
	if !errors.Is(err, ErrNotConverged) || !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("start check did not report both refusals: %v", err)
	}
}

// slowLock is a host lock whose holder keeps it for wait.
type slowLock struct {
	Locker
	wait time.Duration
}

func (l slowLock) Acquire(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(l.wait):
	}
	return l.Locker.Acquire(ctx)
}

// After a firewall reload drops the table, reapply restores it; when it
// cannot, the record stays pending and checks report drift. Without a
// record since boot it does nothing.
func TestReapplyRestoresTheTableOrLeavesDrift(t *testing.T) {
	ctx := context.Background()
	h, s, egress := isolatedEgressHost(t)
	if err := s.ReapplyEgress(ctx, time.Minute); err != nil || egress.Applied != 0 {
		t.Fatalf("reapply without a record = %v, applied %d", err, egress.Applied)
	}
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	// A lock held longer than the apply limit, as by a managed start, delays
	// the reapply but does not drop it.
	s.Lock = slowLock{Locker: s.Lock, wait: 20 * time.Millisecond}
	if err := s.ReapplyEgress(ctx, time.Millisecond); err != nil || egress.Applied != 2 || s.CheckEgress(ctx, "") != nil {
		t.Fatalf("reapply = %v, applied %d, check %v", err, egress.Applied, s.CheckEgress(ctx, ""))
	}
	h.FailInspect = errors.New("incus unavailable")
	if err := s.ReapplyEgress(ctx, time.Minute); err == nil {
		t.Fatal("reapply without Incus succeeded")
	}
	h.FailInspect = nil
	if err := s.CheckEgress(ctx, ""); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("check after a failed reapply = %v", err)
	}
}
