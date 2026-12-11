package yardnetwork_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestRenderEgressAdmitsServicesBeforeTheDrops(t *testing.T) {
	base, err := RenderEgress("incusbr0", egressNetworks(), nil)
	if err != nil {
		t.Fatal(err)
	}
	script, err := RenderEgress("incusbr0", egressNetworks(), nil,
		EgressAllow{Source: "10.80.0.10", Protocol: "tcp", Port: 5432, Destination: ServiceGateway},
		EgressAllow{Source: "10.80.0.10", Protocol: "udp", Port: 514, Destination: "192.168.1.10/32"})
	if err != nil {
		t.Fatal(err)
	}
	input := "ip saddr 10.80.0.10 ip daddr 10.80.0.1 tcp dport 5432 accept"
	forward := "ip saddr 10.80.0.10 ip daddr 192.168.1.10/32 udp dport 514 accept"
	inputAt, forwardAt := strings.Index(script, input), strings.Index(script, forward)
	drop := strings.Index(script, "\t\tdrop\n")
	deny := strings.Index(script, "ip daddr { 0.0.0.0/8")
	if inputAt < 0 || forwardAt < 0 || inputAt > drop || forwardAt > deny || forwardAt < drop {
		t.Fatalf("services are not admitted before the drops:\n%s", script)
	}
	if strings.Count(script, "accept") != strings.Count(base, "accept")+2 {
		t.Fatalf("services changed other rules:\n%s", script)
	}
	for _, allow := range []EgressAllow{
		{Source: "10.80.0.10", Protocol: "tcp", Port: 22, Destination: "192.168.1.10/24"},
		{Source: "fd42::10", Protocol: "tcp", Port: 22, Destination: ServiceGateway},
		{Source: "10.80.0.10", Protocol: "icmp", Port: 22, Destination: ServiceGateway},
		{Source: "10.80.0.10", Protocol: "tcp", Port: 0, Destination: ServiceGateway},
	} {
		if _, err := RenderEgress("incusbr0", egressNetworks(), nil, allow); err == nil {
			t.Errorf("rendered invalid service %+v", allow)
		}
	}
}

func TestSavingAServiceAppliesTheHostRulesAsRoot(t *testing.T) {
	ctx := context.Background()
	h, s, egress := isolatedEgressHost(t)
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	declared := HostService{From: "a", Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}
	s.ServiceSource = func(y Yard) ([]HostService, bool, error) {
		if y.Name == "a" {
			return []HostService{declared}, true, nil
		}
		return nil, true, nil
	}
	added, removed, err := s.ServiceChanges(ctx, fixtureYards(h)[0])
	if err != nil || len(added) != 1 || added[0] != declared || len(removed) != 0 {
		t.Fatalf("changes = %+v %+v %v", added, removed, err)
	}
	rootCalls := 0
	s.ApplyEgressAsRoot = func(context.Context) error { rootCalls++; return nil }
	h.Events = nil
	if err := s.Ensure(ctx, fixtureYards(h)[0]); err != nil {
		t.Fatal(err)
	}
	if rootCalls != 1 || strings.Contains(strings.Join(h.Events, " "), "stop:") {
		t.Fatalf("saving a service: root applies=%d events=%v", rootCalls, h.Events)
	}
	// Until the root helper ran, the applied rules lack the service.
	s.ServiceSource = nil
	if err := startRefusal(s, h); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("start with rules lacking a saved service = %v", err)
	}
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(egress.Script, "ip daddr 10.80.0.1 tcp dport 5432 accept") {
		t.Fatalf("applied rules lack the service:\n%s", egress.Script)
	}
	// Subyard leaves UFW to the operator and names the rule it needs.
	rules := HostFirewallRules(h.Stored.Policy, h.Snapshot.Networks)
	if len(rules) != 1 || !strings.HasPrefix(rules[0], "ufw allow in on incusbr0 from 10.80.0.") ||
		!strings.HasSuffix(rules[0], " to 10.80.0.1 port 5432 proto tcp") {
		t.Fatalf("host firewall rules = %q", rules)
	}
	s.HostFirewallActive = func() bool { return true }
	if status, err := s.Status(ctx, fixtureYards(h)); err != nil || !slices.Equal(status.HostFirewall, rules) {
		t.Fatalf("status host firewall = %q, %v", status.HostFirewall, err)
	}
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start with applied service rules: %v", err)
	}
	s.ApplyEgressAsRoot = func(context.Context) error { rootCalls++; return errors.New("root helper failed") }
	s.ServiceSource = func(Yard) ([]HostService, bool, error) { return nil, true, nil }
	if err := s.Ensure(ctx, fixtureYards(h)[0]); err == nil || !strings.Contains(err.Error(), "yard network reconcile") {
		t.Fatalf("a failed root apply was not reported with its repair: %v", err)
	}
}

// A removal under isolation converges the host egress table as root when it
// changes: without the removed yard's services and, with the last binding,
// the table.
func TestRemovingAYardConvergesTheHostRulesAsRoot(t *testing.T) {
	ctx := context.Background()
	for _, services := range []bool{true, false} {
		h, s, _ := isolatedEgressHost(t)
		if err := s.ApplyEgress(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if services {
			s.ServiceSource = func(y Yard) ([]HostService, bool, error) {
				if y.Name == "a" {
					return []HostService{{From: "a", Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}}, true, nil
				}
				return nil, true, nil
			}
			s.ApplyEgressAsRoot = func(ctx context.Context) error { return s.ApplyEgress(ctx, "") }
			if err := s.Ensure(ctx, fixtureYards(h)[0]); err != nil {
				t.Fatal(err)
			}
			s.ServiceSource = nil
		}
		rootCalls := 0
		s.ApplyEgressAsRoot = func(ctx context.Context) error { rootCalls++; return s.ApplyEgress(ctx, "") }
		plan, err := s.PrepareRemoval(ctx, fixtureYards(h)[0])
		if err != nil || !plan.Cleanup {
			t.Fatalf("removal plan: %+v %v", plan, err)
		}
		remove := func() error {
			h.Snapshot.Yards[0].InstanceFound = false
			h.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
			return nil
		}
		if err := s.WithRemovals(ctx, []RemovalPlan{plan}, remove, nil); err != nil {
			t.Fatal(err)
		}
		// Without services the rules of the remaining yards stay as they are.
		want := 0
		if services {
			want = 1
		}
		if rootCalls != want || len(h.Stored.Policy.Services) != 0 || s.CheckEgress(ctx, "") != nil {
			t.Fatalf("services=%t: root applies=%d services=%+v check=%v", services, rootCalls, h.Stored.Policy.Services, s.CheckEgress(ctx, ""))
		}
	}
}

// With the last binding gone, rules a failed root apply left behind are drift
// that reconcile repairs, not convergence.
func TestLeftoverRulesWithoutABoundYardAreDrift(t *testing.T) {
	ctx := context.Background()
	h, s, egress := isolatedEgressHost(t)
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	h.Stored.Policy.Bindings = nil
	if err := s.CheckEgress(ctx, ""); !errors.Is(err, ErrEgressNotConverged) {
		t.Fatalf("leftover rules without a bound yard = %v", err)
	}
	if err := s.ApplyEgress(ctx, ""); err != nil || egress.Record.Bridge != "" || s.CheckEgress(ctx, "") != nil {
		t.Fatalf("converge kept the rules: %v %+v", err, egress.Record)
	}
}

// A first apply that committed its table but not its record still has the
// table removed by the next converge.
func TestConvergeRemovesATableWhoseRecordWasNeverWritten(t *testing.T) {
	ctx := context.Background()
	h, s, egress := isolatedEgressHost(t)
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	egress.Record = nil
	off := false
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{Isolation: &off})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	applied := egress.Applied
	if err := s.ApplyEgress(ctx, ""); err != nil || egress.Applied != applied+1 ||
		egress.Script != "add table inet subyard_egress\ndelete table inet subyard_egress\n" {
		t.Fatalf("converge skipped the removal: %v applied=%d script=%q", err, egress.Applied-applied, egress.Script)
	}
}

// The first binding on the host creates the table, with a service saved
// before it or without one.
func TestFirstBindingAppliesTheHostRules(t *testing.T) {
	ctx := context.Background()
	for _, services := range []bool{true, false} {
		h, s, egress := isolatedEgressHost(t)
		p := h.Stored.Policy
		y := h.Snapshot.Yards[0].Yard
		for _, binding := range slices.Clone(p.Bindings) {
			p.Forget(binding.Yard.Name)
		}
		if services {
			p.Services = []HostService{{From: y.Name, Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}}
		}
		if _, err := h.WritePolicy(ctx, h.Stored, p); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyEgress(ctx, ""); err != nil || egress.Record.Bridge != "" {
			t.Fatalf("no binding: %v %+v", err, egress.Record)
		}
		// No yard has taken the isolation settings yet.
		h.Snapshot.Yards = newMemoryHost().Snapshot.Yards
		for index := range h.Snapshot.Yards {
			h.Snapshot.Yards[index].InstanceFound = false
			h.Snapshot.Yards[index].InstanceInfo.Status = "Stopped"
		}
		rootCalls := 0
		s.ApplyEgressAsRoot = func(ctx context.Context) error { rootCalls++; return s.ApplyEgress(ctx, "") }
		if err := s.Ensure(ctx, y); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckEgress(ctx, ""); rootCalls != 1 || err != nil || egress.Record.Bridge != "incusbr0" {
			t.Fatalf("services=%t: first binding: root applies=%d check=%v record=%+v", services, rootCalls, err, egress.Record)
		}
	}
}

// Pair and service declarations fail independently; status reports both.
func TestStatusReportsEveryDeclarationFailure(t *testing.T) {
	ctx := context.Background()
	h, s, _ := isolatedEgressHost(t)
	s.PairSource = func(Yard) ([]Pair, bool, error) { return nil, false, errors.New("route registry unavailable") }
	s.ServiceSource = func(Yard) ([]HostService, bool, error) { return nil, false, errors.New("invalid egress services") }
	status, err := s.Status(ctx, fixtureYards(h))
	if err != nil || !strings.Contains(status.Diagnostic, "route registry unavailable") ||
		!strings.Contains(status.Diagnostic, "invalid egress services") {
		t.Fatalf("status = %q, %v", status.Diagnostic, err)
	}
}

// The host firewall commands come from the saved policy, so a planner
// refusal does not hide them.
func TestStatusKeepsTheHostFirewallHintOnAPlannerError(t *testing.T) {
	ctx := context.Background()
	h, s, _ := isolatedEgressHost(t)
	p := h.Stored.Policy
	p.Services = []HostService{{From: "a", Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}}
	if _, err := h.WritePolicy(ctx, h.Stored, p); err != nil {
		t.Fatal(err)
	}
	s.HostFirewallActive = func() bool { return true }
	s.PairSource = func(Yard) ([]Pair, bool, error) { return nil, false, errors.New("route registry unavailable") }
	status, err := s.Status(ctx, fixtureYards(h))
	want := "ufw allow in on incusbr0 from 10.80.0.10 to 10.80.0.1 port 5432 proto tcp"
	if err != nil || !strings.Contains(status.Diagnostic, "route registry unavailable") || !slices.Equal(status.HostFirewall, []string{want}) {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

// A host updated from 0.37.0 keeps starting yards on the record that
// release applied: rules without services render byte for byte the same.
func TestRulesWithoutServicesKeepTheDigestOf0370(t *testing.T) {
	networks := map[string]Network{"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.80.0.1/24", "ipv6.address": "fd42:1::1/64"}}}
	script, err := RenderEgress("incusbr0", networks, []netip.Prefix{netip.MustParsePrefix("192.168.178.0/24"), netip.MustParsePrefix("81.2.3.0/24")})
	if err != nil {
		t.Fatal(err)
	}
	base, err := RenderEgress("incusbr0", networks, nil)
	if err != nil {
		t.Fatal(err)
	}
	removal, err := RenderEgress("", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{
		"rules":   EgressDigest(script),
		"base":    EgressDigest(base),
		"removal": EgressDigest(removal),
	} {
		want := map[string]string{
			"rules":   "f1ec605b7f3f0befdc77d72c42436c5846bbe00e7fdbcdda795ec89ba6c5d309",
			"base":    "11f44545788b502a4d3407aa4cd1530e5481fc14cb0d6cba17ab1d436c07f242",
			"removal": "2250d5c3036ca6836863c5bb4a86f94e410549909dc11b98a4ff6da752ecb0db",
		}[name]
		if got != want {
			t.Errorf("%s digest = %s, 0.37.0 rendered %s", name, got, want)
		}
	}
}

// A failed pair declaration does not hide a service declared and unsaved.
func TestStatusReportsAnUnsavedServiceBesideAFailedPairDeclaration(t *testing.T) {
	ctx := context.Background()
	h, s, _ := isolatedEgressHost(t)
	s.PairSource = func(Yard) ([]Pair, bool, error) { return nil, false, errors.New("route registry unavailable") }
	s.ServiceSource = func(y Yard) ([]HostService, bool, error) {
		if y.Name == "a" {
			return []HostService{{From: "a", Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}}, true, nil
		}
		return nil, true, nil
	}
	status, err := s.Status(ctx, fixtureYards(h))
	if err != nil || !strings.Contains(status.Diagnostic, "route registry unavailable") ||
		!strings.Contains(status.Diagnostic, ErrServicesNotSaved.Error()) {
		t.Fatalf("status = %q, %v", status.Diagnostic, err)
	}
}

// A yard restarts only under the host egress rules of the policy it restarts
// under: with a removed service still applied, its restart stays pending.
func TestRestartWaitsForTheRulesWithoutARemovedService(t *testing.T) {
	ctx := context.Background()
	h, s, egress := isolatedEgressHost(t)
	service := HostService{From: "a", Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}
	p := h.Stored.Policy
	p.Services = []HostService{service}
	if _, err := h.WritePolicy(ctx, h.Stored, p); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	// One reconcile removes the service and pairs b to a, which restarts a.
	s.ServiceSource = func(Yard) ([]HostService, bool, error) { return nil, true, nil }
	s.PairSource = func(y Yard) ([]Pair, bool, error) {
		if y.Name == "b" {
			return []Pair{{From: "b", To: "a", Protocol: "tcp", Port: 8080, Profile: "web"}}, true, nil
		}
		return nil, true, nil
	}
	failure := errors.New("root helper failed")
	s.ApplyEgressAsRoot = func(context.Context) error { return failure }
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, plan); !errors.Is(err, failure) {
		t.Fatalf("apply with a failed root helper = %v", err)
	}
	a := h.Snapshot.Yards[0]
	if a.Name != "a" || !strings.EqualFold(a.InstanceInfo.Status, "stopped") || !slices.Contains(h.Stored.Policy.PendingStart, "a") {
		t.Fatalf("yard a restarted under the rules of the removed service: status=%s pending=%v", a.InstanceInfo.Status, h.Stored.Policy.PendingStart)
	}
	if status, err := s.Status(ctx, fixtureYards(h)); err != nil || status.Converged {
		t.Fatalf("status of the pending restart = %+v, %v", status, err)
	}
	// Once the root helper applies the rules, the restart follows.
	s.ApplyEgressAsRoot = func(ctx context.Context) error { return s.ApplyEgress(ctx, "") }
	reconcile, err := s.Prepare(ctx, fixtureYards(h), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, reconcile); err != nil || len(h.Stored.Policy.PendingStart) != 0 ||
		!strings.EqualFold(h.Snapshot.Yards[0].InstanceInfo.Status, "running") || strings.Contains(egress.Script, "5432") {
		t.Fatalf("reconcile: %v pending=%v status=%s", err, h.Stored.Policy.PendingStart, h.Snapshot.Yards[0].InstanceInfo.Status)
	}
}

// A planner refusal does not hide a service declared and unsaved.
func TestStatusReportsAnUnsavedServiceBesideAPlannerRefusal(t *testing.T) {
	ctx := context.Background()
	h, s, _ := isolatedEgressHost(t)
	h.Snapshot.Firewall = "xtables"
	s.ServiceSource = func(y Yard) ([]HostService, bool, error) {
		if y.Name == "a" {
			return []HostService{{From: "a", Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}}, true, nil
		}
		return nil, true, nil
	}
	status, err := s.Status(ctx, fixtureYards(h))
	if err != nil || !strings.Contains(status.Diagnostic, "nftables") || !strings.Contains(status.Diagnostic, ErrServicesNotSaved.Error()) {
		t.Fatalf("status = %q, %v", status.Diagnostic, err)
	}
}
