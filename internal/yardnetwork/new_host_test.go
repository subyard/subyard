package yardnetwork_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	. "github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// newHost is a host before its first yard init: one yard whose instance
// does not exist yet and no saved policy.
func newHost() (*memoryHost, Service, Yard) {
	h := newMemoryHost()
	h.Snapshot.Yards = h.Snapshot.Yards[:1]
	h.Snapshot.Yards[0].InstanceFound = false
	h.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	s := memoryService(h)
	s.DefaultOn = true
	return h, s, h.Snapshot.Yards[0].Yard
}

// A host is new to yard init without a saved network policy and without
// any Incus instance in the one inspection its plan reads; a failed read
// refuses rather than guess. Only yard init sets DefaultOn.
func TestNewHostNeedsNoSavedPolicyAndNoInstance(t *testing.T) {
	ctx := context.Background()
	saved, _, _, err := EncodeStored(Policy{Schema: SchemaVersion})
	if err != nil {
		t.Fatal(err)
	}
	readErr := errors.New("instance list unavailable")
	for _, test := range []struct {
		name      string
		setup     func(*memoryHost, *Service)
		isNew     bool
		err       error
		inspected int
	}{
		{name: "no policy and no instance", setup: func(*memoryHost, *Service) {}, isNew: true, inspected: 1},
		{name: "an instance in another project", inspected: 1, setup: func(h *memoryHost, _ *Service) {
			h.Snapshot.Instances = 1
			h.Snapshot.Firewall = "xtables"
		}},
		{name: "a saved policy", setup: func(h *memoryHost, _ *Service) { h.Stored.Content = string(saved) }},
		{name: "saved pairs only", setup: func(h *memoryHost, _ *Service) { h.Stored.Pairs = "[]" }},
		{name: "not yard init", setup: func(_ *memoryHost, s *Service) { s.DefaultOn = false }},
		{name: "a failed read", setup: func(h *memoryHost, _ *Service) { h.FailInspect = readErr }, err: readErr, inspected: 1},
	} {
		h, s, y := newHost()
		test.setup(h, &s)
		stage, err := s.PlanStage(ctx, y)
		if stage.Default != test.isNew || stage.Work != test.isNew || !errors.Is(err, test.err) || (test.err == nil) != (err == nil) ||
			h.Inspections != test.inspected {
			t.Errorf("%s: new=%t work=%t err=%v inspections=%d", test.name, stage.Default, stage.Work, err, h.Inspections)
		}
		events := len(h.Events)
		err = s.EnsureInit(ctx, y)
		if !errors.Is(err, test.err) || (test.err == nil) != (err == nil) || h.Stored.Policy.Isolation != test.isNew {
			t.Errorf("%s: init = %v, isolation %t, events %v", test.name, err, h.Stored.Policy.Isolation, h.Events[events:])
		}
		if test.err != nil && len(h.Events) != 0 {
			t.Errorf("%s: a failed read wrote %v", test.name, h.Events)
		}
	}
}

// One plan of the stage inspects the network once, on an isolated host too.
func TestStagePlanInspectsTheNetworkOnceUnderIsolation(t *testing.T) {
	ctx := context.Background()
	h, s, y := newHost()
	if err := s.EnsureInit(ctx, y); err != nil || !h.Stored.Policy.Isolation {
		t.Fatalf("init = %v", err)
	}
	// Applied rules are a record, not an inspection, as on a real host.
	s.Egress = &yardnetworktest.Egress{}
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	h.Inspections = 0
	if stage, err := s.PlanStage(ctx, y); err != nil || stage.Default || h.Inspections != 1 {
		t.Fatalf("isolated host: %+v err=%v inspections=%d", stage, err, h.Inspections)
	}
}

// Under isolation, a bridge finding and a declaration that does not resolve
// are independent: the stage reports both.
func TestStagePlanReportsTheBridgeAndABadDeclaration(t *testing.T) {
	ctx := context.Background()
	h, s, y := newHost()
	if err := s.EnsureInit(ctx, y); err != nil {
		t.Fatal(err)
	}
	network := h.Snapshot.Networks[y.Network]
	network.ForeignPorts = []string{"eth1"}
	h.Snapshot.Networks[y.Network] = network
	s.ServiceSource = func(Yard) ([]HostService, bool, error) { return nil, false, errors.New("profile db is malformed") }
	stage, err := s.PlanStage(ctx, y)
	if err != nil || !errors.Is(stage.Bridge, ErrForeignBridgePort) || stage.Refusal == nil || !strings.Contains(stage.Refusal.Error(), "profile db is malformed") {
		t.Fatalf("stage = %+v, err %v", stage, err)
	}
}

// Before the yard's project exists, the planner binds nothing, yet the
// bridge the yard will use is known: a foreign port on it refuses.
func TestNewHostChecksTheBridgeBeforeTheYardProjectExists(t *testing.T) {
	h, s, y := newHost()
	h.Snapshot.Yards[0] = ObservedYard{Yard: y}
	network := h.Snapshot.Networks[y.Network]
	network.ForeignPorts = []string{"eth1"}
	h.Snapshot.Networks[y.Network] = network
	if stage, err := s.PlanStage(context.Background(), y); err != nil || !stage.Default || !errors.Is(stage.Bridge, ErrForeignBridgePort) {
		t.Fatalf("stage = %+v, err %v", stage, err)
	}
	if err := s.EnsureInit(context.Background(), y); !errors.Is(err, ErrForeignBridgePort) || len(h.Events) != 0 {
		t.Fatalf("init = %v, events %v", err, h.Events)
	}
}

// On a new host, the services that init reports come from the isolation-on
// plan it applies.
func TestNewHostReportsAndSavesTheDeclaredServices(t *testing.T) {
	ctx := context.Background()
	h, s, y := newHost()
	declared := HostService{From: y.Name, Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}
	s.ServiceSource = func(Yard) ([]HostService, bool, error) { return []HostService{declared}, true, nil }
	stage, err := s.PlanStage(ctx, y)
	if err != nil || !stage.Default || !slices.Equal(stage.Services[0], []HostService{declared}) {
		t.Fatalf("stage = %+v, err %v", stage, err)
	}
	if err := s.EnsureInit(ctx, y); err != nil || !slices.Equal(h.Stored.Policy.Services, []HostService{declared}) {
		t.Fatalf("init = %v, services %v", err, h.Stored.Policy.Services)
	}
}

// An explicit isolation off on a host without a saved policy is saved, so
// a later yard init keeps it.
func TestIsolationOffOnAHostWithoutAPolicyIsSaved(t *testing.T) {
	h, s, y := newHost()
	off := false
	plan, err := s.Prepare(context.Background(), []Yard{y}, Change{Isolation: &off})
	if err != nil || !plan.Changed {
		t.Fatalf("isolation off: changed=%t err=%v", plan.Changed, err)
	}
	if err := s.Apply(context.Background(), plan); err != nil || h.Stored.Content == "" || h.Stored.Policy.Isolation {
		t.Fatalf("saved %+v err=%v", h.Stored, err)
	}
	if stage, err := s.PlanStage(context.Background(), y); err != nil || stage.Default || stage.Work {
		t.Fatalf("after isolation off: %+v err=%v", stage, err)
	}
}

// Isolation that outlives its yards needs no host egress rules: apply,
// check and drift agree whatever bridge the caller names, including one that
// no longer exists, and a missing table is no drift.
func TestUnboundIsolationNeedsNoRules(t *testing.T) {
	ctx := context.Background()
	h, s, y := newHost()
	h.Stored.Policy = Policy{Schema: SchemaVersion, Isolation: true, AppliedIsolation: true}
	s.Egress = &yardnetworktest.Egress{}
	for _, bridge := range []string{y.Network, "gonebr0", ""} {
		if err := s.CheckEgress(ctx, bridge); err != nil {
			t.Fatalf("check of %q without rules = %v", bridge, err)
		}
	}
	if err := s.EgressDrift(h.Stored.Policy, h.Snapshot.Networks); err != nil {
		t.Fatalf("drift without rules = %v", err)
	}
	if err := s.ApplyEgress(ctx, y.Network); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckEgress(ctx, y.Network); err != nil {
		t.Fatalf("check after apply = %v", err)
	}
	if needsTable, err := PrepareEgress(h.Stored.Policy, "gonebr0", h.Snapshot.Networks); needsTable || err != nil {
		t.Fatalf("prepare of a missing bridge: table=%t err=%v", needsTable, err)
	}
}

// A VM yard isolated before its IPv4 pin keeps the address isolation gave
// it when isolation is turned off.
func TestIsolationOffKeepsTheFixedIPv4OfAVM(t *testing.T) {
	ctx := context.Background()
	h := newMemoryHost()
	h.Snapshot.Yards = h.Snapshot.Yards[:1]
	h.Snapshot.Yards[0].InstanceInfo.Type = domain.YardVM
	delete(h.Snapshot.Yards[0].ProfileDevices["eth0"], "ipv4.address")
	s := memoryService(h)
	y := h.Snapshot.Yards[0].Yard
	for _, on := range []bool{true, false} {
		plan, err := s.Prepare(ctx, []Yard{y}, Change{Isolation: &on})
		if err == nil {
			err = s.Apply(ctx, plan)
		}
		if err != nil {
			t.Fatalf("isolation %t: %v", on, err)
		}
	}
	if address := h.Snapshot.Yards[0].ProfileDevices["eth0"]["ipv4.address"]; address == "" {
		t.Fatalf("VM eth0 lost its fixed IPv4: %v", h.Snapshot.Yards[0].ProfileDevices["eth0"])
	}
}
