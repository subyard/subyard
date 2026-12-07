package yardnetwork_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

func egressNetworks() map[string]Network {
	return map[string]Network{"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.80.0.1/24", "ipv6.address": "fd42::1/64"}}}
}

func TestRenderEgressDeniesHostAndSpecialUseFromTheBridge(t *testing.T) {
	script, err := RenderEgress([]string{"incusbr0"}, egressNetworks())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(script, "add table inet subyard_egress\ndelete table inet subyard_egress\ntable inet subyard_egress {\n") {
		t.Fatalf("script does not replace the table atomically:\n%s", script)
	}
	for _, rule := range []string{
		"type filter hook input priority filter; policy accept;",
		"iifname \"incusbr0\" jump yard_input_0",
		"type filter hook forward priority filter; policy accept;",
		"iifname \"incusbr0\" oifname != \"incusbr0\" jump yard_forward_0",
		"ct direction reply accept",
		"ip daddr { 10.80.0.1, 255.255.255.255 } udp dport 67 accept",
		"ip6 daddr { fd42::1, ff02::1:2 } udp dport 547 accept",
		"ip daddr 10.80.0.1 meta l4proto { tcp, udp } th dport 53 accept",
		"ip6 daddr fd42::1 meta l4proto { tcp, udp } th dport 53 accept",
		"icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept",
		"\t\tdrop\n\t}",
		"ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, " +
			"192.0.0.0/24, 192.0.2.0/24, 192.168.0.0/16, 198.18.0.0/15, 198.51.100.0/24, 203.0.113.0/24, " +
			"224.0.0.0/4, 240.0.0.0/4 } drop",
		"ip6 daddr { fc00::/7, fe80::/10, ff00::/8 } drop",
	} {
		if !strings.Contains(script, rule) {
			t.Errorf("script lacks %q:\n%s", rule, script)
		}
	}
	// Base chains never drop by policy: only bridge traffic reaches a drop.
	if strings.Contains(script, "policy drop") || strings.Count(script, "accept;") != 2 {
		t.Fatalf("base chains must accept other traffic:\n%s", script)
	}
	removal, err := RenderEgress(nil, nil)
	if err != nil || removal != "add table inet subyard_egress\ndelete table inet subyard_egress\n" {
		t.Fatalf("removal script = %q, %v", removal, err)
	}
	for _, bridge := range []string{"missing", "eth0\" accept #"} {
		if _, err := RenderEgress([]string{bridge}, egressNetworks()); err == nil {
			t.Fatalf("rendered rules for unmanaged bridge %q", bridge)
		}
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
	s.Egress, s.ApplyEgressOnStart = egress, false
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
	if err := s.CheckEgress(ctx, []string{"incusbr0"}); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("egress check without rules = %v", err)
	}
	if err := s.ApplyEgress(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(egress.Script, "iifname \"incusbr0\" jump") || len(egress.Record.Bridges) != 1 {
		t.Fatalf("applied rules do not cover the bound bridge: %#v", egress.Record)
	}
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start with current egress rules: %v", err)
	}
	if err := s.CheckEgress(ctx, []string{"incusbr0"}); err != nil {
		t.Fatal(err)
	}

	// A changed gateway invalidates the applied DNS/DHCP exception.
	network := h.Snapshot.Networks["incusbr0"]
	network.Config["ipv6.address"] = "fd42::1/64"
	h.Snapshot.Networks["incusbr0"] = network
	if err := startRefusal(s, h); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("start with stale gateway rules = %v", err)
	}
	if err := s.ApplyEgress(ctx, nil); err != nil || startRefusal(s, h) != nil {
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
	if err := startRefusal(s, h); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("start with leftover egress rules = %v", err)
	}
	if err := s.ApplyEgress(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if egress.Script != "add table inet subyard_egress\ndelete table inet subyard_egress\n" || len(egress.Record.Bridges) != 0 {
		t.Fatalf("disabled isolation kept rules: %q %#v", egress.Script, egress.Record)
	}
	applied := egress.Applied
	if err := s.ApplyEgress(ctx, nil); err != nil || egress.Applied != applied || startRefusal(s, h) != nil {
		t.Fatalf("removed rules were not idempotent: %v applied=%d", err, egress.Applied)
	}
}

func TestApplyEgressKeepsCoveredBridgesAndRejectsUnknownOnes(t *testing.T) {
	h, s, egress := isolatedEgressHost(t)
	ctx := context.Background()
	h.Snapshot.Networks["otherbr0"] = Network{Name: "otherbr0", Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.82.0.1/24"}}
	egress.Record = &EgressRecord{Bridges: []string{"gonebr0", "otherbr0"}}
	if err := s.ApplyEgress(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(egress.Record.Bridges, ","); got != "incusbr0,otherbr0" {
		t.Fatalf("covered bridges = %s", got)
	}
	if err := s.ApplyEgress(ctx, []string{"unknownbr0"}); err == nil {
		t.Fatal("applied rules for a bridge Incus does not manage")
	}
}

func TestBootStartFailsClosedWhenEgressCannotApply(t *testing.T) {
	h, s, egress := isolatedEgressHost(t)
	s.ApplyEgressOnStart = true
	egress.Fail = errors.New("nft unavailable")
	if err := startRefusal(s, h); err == nil || !strings.Contains(err.Error(), "nft unavailable") {
		t.Fatalf("boot start without egress rules = %v", err)
	}
	egress.Fail = nil
	if err := startRefusal(s, h); err != nil || egress.Applied != 1 {
		t.Fatalf("boot start did not apply egress rules first: %v applied=%d", err, egress.Applied)
	}
}
