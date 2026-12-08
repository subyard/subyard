package yardnetwork_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	. "github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// defaultHost is a host that never chose isolation: it decodes with isolation
// on and binds nothing yet. Yard a runs, b and c are stopped.
func defaultHost(t *testing.T) *memoryHost {
	t.Helper()
	h := newMemoryHost()
	policy, byDefault, err := DecodeStored(nil, nil, nil)
	if err != nil || !byDefault {
		t.Fatal(err)
	}
	h.Stored = StoredPolicy{Policy: policy, Default: true, ETag: "0"}
	for i := range h.Snapshot.Yards[1:] {
		h.Snapshot.Yards[i+1].InstanceInfo.Status = "Stopped"
	}
	return h
}

// defaultService is the policy service of a host whose root context applied
// the egress rules for the yards' bridge before any yard was bound.
func defaultService(h *memoryHost, boot bool) Service {
	service := bootService(h)
	service.UseApprovedIngress = boot
	service.Egress = yardnetworktest.CurrentEgress{Host: h, Bridge: h.Snapshot.Yards[0].Network}
	return service
}

func bound(h *memoryHost) []string {
	var names []string
	for _, binding := range h.Stored.Policy.Bindings {
		names = append(names, binding.Yard.Name)
	}
	return names
}

func TestDefaultIsolationIsConvergedWithEveryYardPending(t *testing.T) {
	h := defaultHost(t)
	status, err := memoryService(h).Status(context.Background(), fixtureYards(h))
	if err != nil || !status.Converged || !slices.Equal(status.Pending, []string{"a", "b", "c"}) {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if len(h.Events) != 0 {
		t.Fatalf("status wrote %v", h.Events)
	}
}

func TestStartIsolatesOnlyTheStartedPendingYard(t *testing.T) {
	h := defaultHost(t)
	b := h.Snapshot.Yards[1].Yard
	started := false
	err := defaultService(h, false).WithStart(context.Background(), b, func() error {
		started = h.Snapshot.Yards[1].ProfileDevices["eth0"]["security.acls"] == ACLName(b)
		return nil
	})
	if err != nil || !started {
		t.Fatalf("start of pending b: isolated=%t err=%v", started, err)
	}
	if !slices.Equal(bound(h), []string{"b"}) || !h.Stored.Policy.Isolation || !h.Stored.Policy.AppliedIsolation ||
		h.Stored.Choice != IsolationDefault || !h.Stored.Default {
		t.Fatalf("policy after start = %+v choice=%q", h.Stored.Policy, h.Stored.Choice)
	}
	if slices.ContainsFunc(h.Events, func(event string) bool { return event == "stop:a" || event == "start:a" }) {
		t.Fatalf("starting b restarted running a: %v", h.Events)
	}
	status, err := memoryService(h).Status(context.Background(), fixtureYards(h))
	if err != nil || !status.Converged || !slices.Equal(status.Pending, []string{"a", "c"}) {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

func TestBootIsolatesAPendingContainerAndStartsAVMAsItIs(t *testing.T) {
	h := defaultHost(t)
	h.Snapshot.Yards[1].InstanceInfo.Type = domain.YardContainer
	h.Snapshot.Yards[2].InstanceInfo.Type = domain.YardVM
	service := defaultService(h, true)
	for _, index := range []int{1, 2} {
		started := false
		if err := service.WithStart(context.Background(), h.Snapshot.Yards[index].Yard, func() error {
			started = true
			return nil
		}); err != nil || !started {
			t.Fatalf("boot start of pending %s: %v", h.Snapshot.Yards[index].Name, err)
		}
	}
	// A VM's published ports need the operator's contracts.
	if !slices.Equal(bound(h), []string{"b"}) {
		t.Fatalf("boot bound %v, want only container b", bound(h))
	}
}

// Starts and boot publication retries also guard running yards: a running
// pending yard passes as it is, so neither restarts nor fails it.
func TestStartGuardOfARunningPendingYardIsolatesNothing(t *testing.T) {
	for _, boot := range []bool{false, true} {
		h := defaultHost(t)
		h.Snapshot.Yards[0].InstanceInfo.Type = domain.YardContainer
		ran := false
		if err := defaultService(h, boot).WithStart(context.Background(), h.Snapshot.Yards[0].Yard, func() error {
			ran = true
			return nil
		}); err != nil || !ran || len(h.Stored.Policy.Bindings) != 0 {
			t.Fatalf("boot=%t: running pending a: ran=%t bound=%v err=%v", boot, ran, bound(h), err)
		}
	}
}

func TestInitAndReconcileIsolateRunningPendingYards(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	service := memoryService(h)
	a := h.Snapshot.Yards[0].Yard
	if restarts, err := service.RestartsToIsolate(ctx, a); err != nil || !restarts {
		t.Fatalf("init of running pending a restarts it: %t %v", restarts, err)
	}
	if err := service.Ensure(ctx, a); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bound(h), []string{"a"}) || !slices.Contains(h.Events, "stop:a") || !slices.Contains(h.Events, "start:a") {
		t.Fatalf("init isolation: bound=%v events=%v", bound(h), h.Events)
	}
	plan, err := service.Prepare(ctx, fixtureYards(h), Change{BindRunning: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bound(h), []string{"a", "b", "c"}) {
		t.Fatalf("reconcile left pending yards: %v", bound(h))
	}
}

func TestIsolationOffRecordsTheOptOut(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	service := memoryService(h)
	off := false
	plan, err := service.Prepare(ctx, fixtureYards(h), Change{Isolation: &off})
	if err != nil || !plan.Changed {
		t.Fatalf("opt-out plan changed=%t err=%v", plan.Changed, err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if h.Stored.Policy.Isolation || h.Stored.Choice != IsolationOff || slices.ContainsFunc(h.Events, func(event string) bool { return event != "policy" }) {
		t.Fatalf("opt-out = %+v choice=%q events=%v", h.Stored.Policy, h.Stored.Choice, h.Events)
	}
}

func TestUpdateRecordsTheOptOutOnlyWhereIsolationCannotWork(t *testing.T) {
	ctx := context.Background()
	for _, firewall := range []string{"nftables", "xtables"} {
		h := defaultHost(t)
		h.Snapshot.Firewall = firewall
		service := defaultService(h, false)
		bridge := h.Snapshot.Yards[0].Network
		byDefault, initErr := service.DefaultIsolation(ctx, bridge)
		notice, err := service.OptOutUnsupported(ctx, bridge)
		if err != nil || !byDefault {
			t.Fatalf("%s: default=%t err=%v", firewall, byDefault, err)
		}
		if firewall == "nftables" {
			if initErr != nil || notice != "" || h.Stored.Choice != "" || slices.Contains(h.Events, "policy") {
				t.Fatalf("supported host: init=%v notice=%q choice=%q", initErr, notice, h.Stored.Choice)
			}
			continue
		}
		if !errors.Is(initErr, ErrIsolationUnsupported) || !strings.Contains(initErr.Error(), `"xtables"`) || !strings.Contains(initErr.Error(), "yard network isolation off") {
			t.Fatalf("init on an unsupported host: %v", initErr)
		}
		if !strings.HasPrefix(notice, "isolation stays off: ") || !strings.HasSuffix(notice, "fix it and run yard network isolation on") ||
			h.Stored.Policy.Isolation || h.Stored.Choice != IsolationOff {
			t.Fatalf("unsupported host: notice=%q policy=%+v choice=%q", notice, h.Stored.Policy, h.Stored.Choice)
		}
		// The recorded opt-out is a choice: a later update leaves it.
		h.Stored.Default = false
		if notice, err = service.OptOutUnsupported(ctx, bridge); err != nil || notice != "" {
			t.Fatalf("second update: %q %v", notice, err)
		}
	}
}

// A pending yard linked or paired to an isolated peer starts: with the peer
// stopped, the start admits the yard into the peer's ACL and isolates it;
// with the peer running, whose ACL change would restart it, the yard starts
// pending until yard network reconcile or init.
func TestStartOfAPendingYardWithAnIsolatedPeer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		declare   func(*Policy)
		peerState string
	}{
		{"link to running peer", func(p *Policy) { p.Links = []Link{{A: "a", B: "b"}} }, "Running"},
		{"pair to running peer", func(p *Policy) { p.Pairs = []Pair{{From: "b", To: "a", Protocol: "tcp", Port: 22}} }, "Running"},
		{"link to stopped peer", func(p *Policy) { p.Links = []Link{{A: "a", B: "b"}} }, "Stopped"},
		{"pair to stopped peer", func(p *Policy) { p.Pairs = []Pair{{From: "b", To: "a", Protocol: "tcp", Port: 22}} }, "Stopped"},
	} {
		for _, boot := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s boot=%t", tc.name, boot), func(t *testing.T) {
				ctx := context.Background()
				h := defaultHost(t)
				h.Snapshot.Yards[1].InstanceInfo.Type = domain.YardContainer
				tc.declare(&h.Stored.Policy)
				if err := defaultService(h, false).Ensure(ctx, h.Snapshot.Yards[0].Yard); err != nil {
					t.Fatal(err)
				}
				h.Snapshot.Yards[0].InstanceInfo.Status = tc.peerState
				h.Events = nil
				b := h.Snapshot.Yards[1].Yard
				started := false
				if err := defaultService(h, boot).WithStart(ctx, b, func() error { started = true; return nil }); err != nil || !started {
					t.Fatalf("start of pending b: started=%t err=%v", started, err)
				}
				if slices.ContainsFunc(h.Events, func(event string) bool { return strings.HasSuffix(event, ":a") }) {
					t.Fatalf("starting b restarted peer a: %v", h.Events)
				}
				status, err := memoryService(h).Status(ctx, fixtureYards(h))
				if err != nil || !status.Converged {
					t.Fatalf("status = %+v, %v", status, err)
				}
				if tc.peerState == "Running" {
					if !slices.Equal(bound(h), []string{"a"}) || !slices.Contains(status.Pending, "b") {
						t.Fatalf("b was isolated with running peer a: bound=%v pending=%v", bound(h), status.Pending)
					}
					return
				}
				if !slices.Equal(bound(h), []string{"a", "b"}) {
					t.Fatalf("b was not isolated with stopped peer a: %v", bound(h))
				}
				var bIPv4 string
				for _, binding := range h.Stored.Policy.Bindings {
					if binding.Yard.Name == "b" {
						bIPv4 = binding.IPv4
					}
				}
				if !slices.ContainsFunc(h.Snapshot.Yards[0].ACL.Ingress, func(rule Rule) bool { return rule.Source == bIPv4+"/32" }) {
					t.Fatalf("peer a does not admit b: %+v", h.Snapshot.Yards[0].ACL.Ingress)
				}
			})
		}
	}
}

// Isolation needs every yard on one managed bridge: a default isolation with
// yards on two bridges refuses init and records the opt-out at update.
func TestDefaultIsolationRefusesYardsOnMoreThanOneBridge(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	service := defaultService(h, false)
	bridge := h.Snapshot.Yards[0].Network
	service.YardBridges = func(context.Context) ([]string, error) { return []string{bridge, "otherbr0"}, nil }
	if _, err := service.DefaultIsolation(ctx, bridge); !errors.Is(err, ErrIsolationUnsupported) ||
		!strings.Contains(err.Error(), "bridges otherbr0, "+bridge) && !strings.Contains(err.Error(), "bridges "+bridge+", otherbr0") ||
		!strings.Contains(err.Error(), "yard network isolation off") {
		t.Fatalf("init with yards on two bridges: %v", err)
	}
	notice, err := service.OptOutUnsupported(ctx, bridge)
	if err != nil || !strings.Contains(notice, "one managed bridge") || h.Stored.Policy.Isolation || h.Stored.Choice != IsolationOff {
		t.Fatalf("update with yards on two bridges: notice=%q err=%v choice=%q", notice, err, h.Stored.Choice)
	}
	if bridges := ManagedBridges([]ports.InstanceInfo{
		{Config: map[string]string{"user.subyard.managed": "true", "user.subyard.bridge": "a"}},
		{Config: map[string]string{"user.subyard.managed": "true", "user.subyard.bridge": "a"}},
		{Config: map[string]string{"user.subyard.bridge": "b"}},
	}); !slices.Equal(bridges, []string{"a"}) {
		t.Fatalf("managed bridges = %v", bridges)
	}
}

// A boot without managed yards names no bridge: the rules keep covering the
// bridge they were last applied to, so plain instances stay denied.
func TestBootWithoutManagedYardsKeepsTheAppliedBridge(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	egress := &yardnetworktest.Egress{}
	service := memoryService(h)
	service.Egress = egress
	bridge := h.Snapshot.Yards[0].Network
	if err := service.ApplyEgress(ctx, bridge); err != nil || egress.Record == nil || egress.Record.Bridge != bridge {
		t.Fatalf("update egress: %+v %v", egress.Record, err)
	}
	if err := service.ApplyEgress(ctx, ""); err != nil || egress.Record.Bridge != bridge || !strings.Contains(egress.Script, `iifname "`+bridge+`" jump`) {
		t.Fatalf("boot egress without a bridge: %+v %v", egress.Record, err)
	}
}

// After an update, the boot reconciler isolates the stopped pending yards in
// one apply before it starts any: a client and its broker, or a broker that
// is isolated and stopped, admit each other without a restart, and the
// client never meets a running broker at its own start.
func TestBootIsolatesStoppedPendingPeersTogether(t *testing.T) {
	pair := Pair{From: "c", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}
	for _, brokerBound := range []bool{false, true} {
		ctx := context.Background()
		h := defaultHost(t)
		h.Stored.Policy.Pairs = []Pair{pair}
		for _, index := range []int{1, 2} {
			h.Snapshot.Yards[index].InstanceInfo.Type = domain.YardContainer
		}
		b, c := h.Snapshot.Yards[1].Yard, h.Snapshot.Yards[2].Yard
		if brokerBound {
			if err := defaultService(h, false).WithStart(ctx, b, func() error { return nil }); err != nil || !slices.Equal(bound(h), []string{"b"}) {
				t.Fatalf("isolating the broker: %v %v", bound(h), err)
			}
		}
		h.Events = nil
		boot := defaultService(h, true)
		if err := boot.IsolateStopped(ctx, []Yard{b, c}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(bound(h), []string{"b", "c"}) {
			t.Fatalf("broker bound=%t: boot isolated %v", brokerBound, bound(h))
		}
		for _, event := range h.Events {
			if strings.HasPrefix(event, "start:") || strings.HasPrefix(event, "stop:") {
				t.Fatalf("batch isolation powered a yard: %v", h.Events)
			}
		}
		for _, index := range []int{1, 2} {
			y := h.Snapshot.Yards[index].Yard
			if err := boot.WithStart(ctx, y, func() error {
				h.Snapshot.Yards[index].InstanceInfo.Status = "Running"
				return nil
			}); err != nil {
				t.Fatalf("boot start of %s: %v", y.Name, err)
			}
		}
		var client string
		for _, binding := range h.Stored.Policy.Bindings {
			if binding.Yard.Name == "c" {
				client = binding.IPv4 + "/32"
			}
		}
		if !slices.ContainsFunc(h.Snapshot.Yards[1].ACL.Ingress, func(rule Rule) bool { return rule.Source == client && rule.DestinationPort == "22" }) {
			t.Fatalf("the broker does not admit the client: %+v", h.Snapshot.Yards[1].ACL.Ingress)
		}
	}
}

// A manual start that leaves a yard not isolated names the running peer and
// the reconcile that restarts it.
func TestStartBesideARunningPeerTellsTheOperator(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	h.Stored.Policy.Pairs = []Pair{{From: "b", To: "a", Protocol: "tcp", Port: 22, Profile: "client"}}
	if err := defaultService(h, false).Ensure(ctx, h.Snapshot.Yards[0].Yard); err != nil {
		t.Fatal(err)
	}
	var notices []string
	service := defaultService(h, false)
	service.Notice = func(text string) { notices = append(notices, text) }
	if err := service.WithStart(ctx, h.Snapshot.Yards[1].Yard, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 || notices[0] != PendingStartNotice("b", []string{"a"}) ||
		!strings.Contains(notices[0], "yard network reconcile isolates it and restarts them") {
		t.Fatalf("notices = %q", notices)
	}
	notices = nil
	if err := service.WithStart(ctx, h.Snapshot.Yards[2].Yard, func() error { return nil }); err != nil || len(notices) != 0 {
		t.Fatalf("an isolated start noticed %q: %v", notices, err)
	}
}

// A boot on a host that never chose isolation and no longer meets its
// prerequisites records the opt-out and names the reason, so its yards keep
// starting; a host that enabled isolation records nothing and fails closed.
func TestBootRecordsTheOptOutWhereIsolationNoLongerWorks(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, firewall string
		explicit       bool
		optOut         bool
	}{
		{"supported", "nftables", false, false},
		{"default", "xtables", false, true},
		{"explicit", "xtables", true, false},
	} {
		h := defaultHost(t)
		h.Snapshot.Firewall = test.firewall
		if test.explicit {
			h.Stored.Default = false
		}
		service := defaultService(h, true)
		bridge := h.Snapshot.Yards[0].Network
		var notices []string
		err := service.ApplyBootEgress(ctx, []string{bridge}, func(notice string) { notices = append(notices, notice) })
		if test.optOut {
			if err != nil || len(notices) != 1 || !strings.Contains(notices[0], `"xtables"`) ||
				!strings.HasSuffix(notices[0], "fix it and run yard network isolation on") ||
				h.Stored.Policy.Isolation || h.Stored.Choice != IsolationOff {
				t.Fatalf("%s: err=%v notices=%q policy=%+v choice=%q", test.name, err, notices, h.Stored.Policy, h.Stored.Choice)
			}
			if notice, err := service.OptOutNotice(ctx, bridge); err != nil || notice != notices[0] {
				t.Fatalf("%s: status notice %q, %v; want %q", test.name, notice, err, notices[0])
			}
			continue
		}
		if len(notices) != 0 || !h.Stored.Policy.Isolation || h.Stored.Choice != "" {
			t.Fatalf("%s: notices=%q policy=%+v choice=%q", test.name, notices, h.Stored.Policy, h.Stored.Choice)
		}
		if notice, err := service.OptOutNotice(ctx, bridge); err != nil || notice != "" {
			t.Fatalf("%s: status notice %q, %v", test.name, notice, err)
		}
	}
}

// Several bridges also record the opt-out at boot, from the managed yards'
// bridges alone.
func TestBootRecordsTheOptOutForYardsOnSeveralBridges(t *testing.T) {
	h := defaultHost(t)
	bridge := h.Snapshot.Yards[0].Network
	var notices []string
	if err := defaultService(h, true).ApplyBootEgress(context.Background(), []string{bridge, "incusbr1"},
		func(notice string) { notices = append(notices, notice) }); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "incusbr1") || h.Stored.Choice != IsolationOff {
		t.Fatalf("notices=%q choice=%q", notices, h.Stored.Choice)
	}
}

type uninitializedLock struct{}

func (uninitializedLock) Acquire(context.Context) (func(), error) {
	return nil, fmt.Errorf("%w; run 'yard init': no such directory", ErrLockNotInitialized)
}

// Before the first init creates the host lock, the opt-out saves the policy
// alone; a plan that changes the host still needs the lock.
func TestOptOutBeforeTheFirstInitNeedsNoLock(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	service := memoryService(h)
	service.Lock = uninitializedLock{}
	off := false
	plan, err := service.Prepare(ctx, fixtureYards(h), Change{Isolation: &off})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatalf("opt-out before the first init: %v", err)
	}
	if h.Stored.Policy.Isolation || h.Stored.Choice != IsolationOff {
		t.Fatalf("opt-out not recorded: %+v choice=%q", h.Stored.Policy, h.Stored.Choice)
	}
	on := true
	if plan, err = service.Prepare(ctx, fixtureYards(h), Change{Isolation: &on, BindRunning: true}); err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); !errors.Is(err, ErrLockNotInitialized) {
		t.Fatalf("isolation of yards without the lock = %v", err)
	}
	if h.Stored.Choice != IsolationOff || len(h.Stored.Policy.Bindings) != 0 {
		t.Fatalf("refused plan wrote %+v choice=%q", h.Stored.Policy, h.Stored.Choice)
	}
}

// A host that isolated yards by default and then loses a prerequisite still
// counts as default at boot: the boot records the opt-out, restores the
// stopped yards' network settings and starts them.
func TestBootOptsOutAHostIsolatedByDefaultThatLostAPrerequisite(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	service := defaultService(h, true)
	b := h.Snapshot.Yards[1]
	if err := service.WithStart(ctx, b.Yard, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bound(h), []string{"b"}) || h.Stored.Choice != IsolationDefault {
		t.Fatalf("isolation by default: bound=%v choice=%q", bound(h), h.Stored.Choice)
	}
	// The host reboots: every yard is stopped, and the firewall changed.
	for i := range h.Snapshot.Yards {
		h.Snapshot.Yards[i].InstanceInfo.Status = "Stopped"
	}
	h.Snapshot.Firewall = "xtables"
	// The restore changes yards' network settings behind the host guard,
	// which the boot service therefore needs.
	guarded := 0
	service.Guard = func(context.Context) error { guarded++; return nil }
	var notices []string
	if err := service.ApplyBootEgress(ctx, []string{b.Network}, func(notice string) { notices = append(notices, notice) }); err != nil {
		t.Fatalf("boot egress: %v", err)
	}
	if guarded == 0 {
		t.Fatal("the boot restore ran without the host network guard")
	}
	if len(notices) != 1 || !strings.Contains(notices[0], `"xtables"`) || h.Stored.Choice != IsolationOff ||
		h.Stored.Policy.Isolation || h.Stored.Policy.AppliedIsolation || len(h.Stored.Policy.Bindings) != 0 {
		t.Fatalf("boot opt-out: notices=%q policy=%+v choice=%q", notices, h.Stored.Policy, h.Stored.Choice)
	}
	if acl := h.Snapshot.Yards[1].ProfileDevices["eth0"]["security.acls"]; acl != "" {
		t.Fatalf("boot left b isolated: %q", acl)
	}
	for _, index := range []int{0, 1, 2} {
		if err := service.WithStart(ctx, h.Snapshot.Yards[index].Yard, func() error { return nil }); err != nil {
			t.Fatalf("boot start of %s after the opt-out: %v", h.Snapshot.Yards[index].Name, err)
		}
	}
	if notice, err := service.OptOutNotice(ctx, b.Network); err != nil || notice != notices[0] {
		t.Fatalf("status notice %q, %v", notice, err)
	}
}

// Isolation the operator enabled explicitly is a choice: a host that loses a
// prerequisite records no opt-out at boot and fails closed.
func TestExplicitIsolationRemovesTheDefaultMarker(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	service := memoryService(h)
	on := true
	plan, err := service.Prepare(ctx, fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if h.Stored.Choice != "" || h.Stored.Default || !h.Stored.Policy.Isolation {
		t.Fatalf("explicit isolation: choice=%q default=%t", h.Stored.Choice, h.Stored.Default)
	}
	h.Snapshot.Firewall = "xtables"
	var notices []string
	_ = defaultService(h, true).ApplyBootEgress(ctx, []string{h.Snapshot.Yards[0].Network}, func(notice string) { notices = append(notices, notice) })
	if len(notices) != 0 || h.Stored.Choice != "" || !h.Stored.Policy.Isolation {
		t.Fatalf("explicit host opted out at boot: %q choice=%q", notices, h.Stored.Choice)
	}
}

// A 0.36 policy that enabled isolation, without the key, stays explicit, and
// the default marker decodes as isolation on by default.
func TestIsolationKeyDecodesTheDefaultMarker(t *testing.T) {
	for _, test := range []struct {
		content, choice     string
		isolation, defaults bool
	}{
		{`{"schema":1,"isolation":true,"revision":1,"appliedRevision":1,"appliedIsolation":true}`, "", true, false},
		{`{"schema":1,"isolation":true,"revision":1,"appliedRevision":1,"appliedIsolation":true}`, IsolationDefault, true, true},
		{`{"schema":1,"isolation":false,"revision":0,"appliedRevision":0,"appliedIsolation":false}`, "", true, true},
		{`{"schema":1,"isolation":false,"revision":0,"appliedRevision":0,"appliedIsolation":false}`, IsolationOff, false, false},
	} {
		policy, byDefault, err := DecodeStored([]byte(test.content), nil, []byte(test.choice))
		if err != nil || policy.Isolation != test.isolation || byDefault != test.defaults || policy.ByDefault != test.defaults {
			t.Errorf("%s + %q: isolation=%t default=%t err=%v", test.content, test.choice, policy.Isolation, byDefault, err)
			continue
		}
		_, _, choice, err := EncodeStored(policy)
		if want := map[bool]string{true: IsolationDefault, false: test.choice}[test.defaults]; err != nil || string(choice) != want && !(test.choice == "" && !test.defaults) {
			t.Errorf("%s + %q: encoded choice %q, %v", test.content, test.choice, choice, err)
		}
	}
	if _, _, err := DecodeStored(nil, nil, []byte("on")); err == nil {
		t.Error("an unknown isolation choice decoded")
	}
}

// A link from a pending yard to a running isolated peer leaves it pending,
// running or stopped, so its next start names that peer instead of isolating it.
func TestLinkOfAPendingYardToARunningPeerKeepsItPending(t *testing.T) {
	ctx := context.Background()
	h := defaultHost(t)
	service := defaultService(h, false)
	a, b := h.Snapshot.Yards[0], h.Snapshot.Yards[1]
	if err := service.WithStart(ctx, b.Yard, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	h.Snapshot.Yards[1].InstanceInfo.Status = "Running"
	h.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	plan, err := service.Prepare(ctx, fixtureYards(h), Change{Link: &Link{A: a.Name, B: b.Name}})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bound(h), []string{"b"}) || slices.ContainsFunc(h.Events, func(event string) bool { return strings.HasPrefix(event, "stop:") }) {
		t.Fatalf("link of stopped pending a: bound=%v events=%v", bound(h), h.Events)
	}
	var notices []string
	service.Notice = func(notice string) { notices = append(notices, notice) }
	if err := service.WithStart(ctx, a.Yard, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "yard a starts not isolated yet: isolating it restarts running yards b") || slices.Contains(bound(h), "a") {
		t.Fatalf("start of pending a beside running b: notices=%q bound=%v", notices, bound(h))
	}
}
