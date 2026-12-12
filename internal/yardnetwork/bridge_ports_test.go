package yardnetwork_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/resource"
	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

func withForeignPort(h *memoryHost, port string) {
	network := h.Snapshot.Networks["incusbr0"]
	network.ForeignPorts = []string{port}
	h.Snapshot.Networks["incusbr0"] = network
}

func withUnknownPorts(h *memoryHost) {
	network := h.Snapshot.Networks["incusbr0"]
	network.PortsUnknown = PortsUnlisted
	h.Snapshot.Networks["incusbr0"] = network
}

func TestStartWithoutIsolationProceedsWithAForeignBridgePort(t *testing.T) {
	h := newMemoryHost()
	s := bootService(h)
	withForeignPort(h, "eth1")
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start without isolation = %v", err)
	}
}

func TestStartUnderIsolationRefusesAForeignOrUnknownBridgePort(t *testing.T) {
	for _, test := range []struct {
		name, text string
		change     func(*memoryHost)
	}{
		{"foreign port", "eth1 on bridge incusbr0", func(h *memoryHost) { withForeignPort(h, "eth1") }},
		{"unknown membership", "the ports of bridge incusbr0 are unknown", withUnknownPorts},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, s, _ := isolatedEgressHost(t)
			if err := s.ApplyEgress(context.Background(), ""); err != nil {
				t.Fatal(err)
			}
			test.change(h)
			if err := startRefusal(s, h); !errors.Is(err, ErrForeignBridgePort) || !strings.Contains(err.Error(), test.text) {
				t.Fatalf("start = %v", err)
			}
			// Isolation on refuses the bridge before any change.
			if _, err := RenderEgress("incusbr0", h.Snapshot.Networks, nil); !errors.Is(err, ErrForeignBridgePort) {
				t.Fatalf("render = %v", err)
			}
		})
	}
}

func TestStartUnderIsolationReportsAForeignPortBesideEgressDrift(t *testing.T) {
	h, s, _ := isolatedEgressHost(t)
	withForeignPort(h, "eth1")
	// No rules were applied, so the egress drift alone would hide the port.
	err := s.Check(context.Background(), fixtureYards(h)[0])
	if !errors.Is(err, ErrEgressNotConverged) || !errors.Is(err, ErrForeignBridgePort) {
		t.Fatalf("start check = %v", err)
	}
}

// countingHost counts network inspections.
type countingHost struct {
	*memoryHost
	inspections int
	fail        error
}

func (h *countingHost) InspectNetwork(ctx context.Context, yards []Yard) (Snapshot, error) {
	h.inspections++
	if h.fail != nil {
		return Snapshot{}, h.fail
	}
	return h.memoryHost.InspectNetwork(ctx, yards)
}

func withBridge(h *memoryHost, name string, ports ...string) {
	h.Snapshot.Networks[name] = Network{Name: name, Type: "bridge", Managed: true, ForeignPorts: ports}
}

func TestAssessCoversEveryYardBridgeFromOneRead(t *testing.T) {
	ctx := context.Background()
	h := &countingHost{memoryHost: newMemoryHost()}
	s := bootService(h)
	if a := s.Assess(ctx, "", nil); a.Isolated || a.Bridges != nil || a.Refusal() != nil || h.inspections != 1 {
		t.Fatalf("clean host = %+v after %d reads", a, h.inspections)
	}
	withForeignPort(h.memoryHost, "eth1")
	if a := s.Assess(ctx, "", nil); a.Isolated || len(a.Bridges) != 1 || a.Refusal() != nil {
		t.Fatalf("without isolation = %+v", a)
	}
	// Under isolation: bridges of the live yards, of a saved binding whose
	// instance is gone and of a registration not yet bound.
	h.memoryHost, s, _ = isolatedEgressHost(t)
	s.Host = h
	withForeignPort(h.memoryHost, "eth1")
	// The drift is reported apart from the bridge finding.
	if a := s.Assess(ctx, "", nil); len(a.Egress) != 1 || !errors.Is(a.Egress[0], ErrEgressNotConverged) || errors.Is(a.Egress[0], ErrForeignBridgePort) || len(a.Bridges) != 1 {
		t.Fatalf("drift beside a foreign port = %+v", a)
	}
	withBridge(h.memoryHost, "boundbr", "eth2")
	withBridge(h.memoryHost, "registeredbr", "eth3")
	withBridge(h.memoryHost, "otherbr", "eth4")
	h.Stored.Policy.Bindings = append(h.Stored.Policy.Bindings, Binding{Yard: Yard{Name: "gone", Project: "p-gone", Instance: "gone", Network: "boundbr"}, IPv4: "10.0.0.99"})
	h.inspections = 0
	a := s.Assess(ctx, "", []Yard{{Name: "new", Project: "p-new", Instance: "new", Network: "registeredbr"}})
	refusal := a.Refusal()
	for _, text := range []string{"eth1 on bridge incusbr0", "eth2 on bridge boundbr", "eth3 on bridge registeredbr"} {
		if !strings.Contains(fmt.Sprint(refusal), text) {
			t.Fatalf("refusal lacks %q: %v", text, refusal)
		}
	}
	if !a.Isolated || len(a.Bridges) != 3 || strings.Contains(fmt.Sprint(refusal), "otherbr") || h.inspections != 1 {
		t.Fatalf("isolated assessment = %+v after %d reads", a, h.inspections)
	}
	// A failed read refuses under isolation, once.
	h.fail = errors.New("injected failure")
	if a := s.Assess(ctx, "", nil); a.Refusal() != h.fail || a.Bridges != nil || h.inspections != 2 {
		t.Fatalf("failed read = %+v", a)
	}
}

func TestIsolatedStartReportsABridgeFindingBesideAPlannerRefusal(t *testing.T) {
	h, s, _ := isolatedEgressHost(t)
	if err := s.ApplyEgress(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	withForeignPort(h, "eth1")
	h.Snapshot.Firewall = "xtables"
	err := startRefusal(s, h)
	if !errors.Is(err, ErrForeignBridgePort) || !strings.Contains(fmt.Sprint(err), "nftables") {
		t.Fatalf("start = %v", err)
	}
	if OnlyBridgePortFindings(err) {
		t.Fatal("a planner refusal was taken for a bridge finding alone")
	}
}

func TestIsolatedStartReportsABridgeFindingBesideAnInvalidContract(t *testing.T) {
	h, s, _ := isolatedEgressHost(t)
	if err := s.ApplyEgress(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	withForeignPort(h, "eth1")
	s.ContractSource = func(Yard) ([]resource.ProxyContract, error) { return nil, errors.New("invalid contract") }
	if err := startRefusal(s, h); !errors.Is(err, ErrForeignBridgePort) || !strings.Contains(fmt.Sprint(err), "invalid contract") {
		t.Fatalf("start = %v", err)
	}
}

func TestUnlistedPortsNameNoCause(t *testing.T) {
	var finding *BridgePortError
	if !errors.As(ForeignPortRefusal("incusbr0", Network{PortsUnknown: PortsUnlisted}), &finding) ||
		strings.Contains(finding.Public(), "kernel") || !strings.Contains(finding.Public(), "did not list") ||
		!strings.Contains(finding.Retry(), "state of bridge incusbr0") {
		t.Fatalf("finding = %q / %q", finding.Public(), finding.Retry())
	}
}

func TestBridgePortErrorKeepsTheReadFailureLocal(t *testing.T) {
	err := ForeignPortRefusal("incusbr0", Network{PortsUnknown: PortsUnreadable, PortsError: "read the network state: socket closed"})
	var finding *BridgePortError
	if !errors.As(err, &finding) || !errors.Is(err, ErrForeignBridgePort) || !strings.Contains(err.Error(), "socket closed") {
		t.Fatalf("refusal = %v", err)
	}
	for _, public := range []string{finding.Public(), finding.Retry()} {
		if strings.Contains(public, "socket") || strings.Contains(public, "detach") {
			t.Fatalf("public text = %q", public)
		}
	}
	if !strings.Contains(finding.Public(), "incusbr0") || !strings.Contains(finding.Retry(), "incusbr0") {
		t.Fatalf("public text does not name the bridge: %q / %q", finding.Public(), finding.Retry())
	}
}

// transientHost fails each bridge state read with a different text.
type transientHost struct {
	*memoryHost
	reads int
}

func (h *transientHost) InspectNetwork(ctx context.Context, yards []Yard) (Snapshot, error) {
	snapshot, err := h.memoryHost.InspectNetwork(ctx, yards)
	h.reads++
	network := snapshot.Networks["incusbr0"]
	network.PortsUnknown = PortsUnreadable
	network.PortsError = fmt.Sprintf("read the network state: timeout after %d ms", h.reads)
	snapshot.Networks["incusbr0"] = network
	return snapshot, err
}

func TestATransientPortsReadErrorKeepsTheApprovedPlan(t *testing.T) {
	h := &transientHost{memoryHost: newMemoryHost()}
	s := memoryService(h)
	ctx := context.Background()
	off := false
	approved, err := s.Prepare(ctx, fixtureYards(h.memoryHost), Change{Isolation: &off})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := s.Prepare(ctx, fixtureYards(h.memoryHost), Change{Isolation: &off})
	if err != nil {
		t.Fatal(err)
	}
	if approved.Fingerprint != fresh.Fingerprint {
		t.Fatal("a transient read error changed the plan fingerprint")
	}
	// A plan that converges is compared field by field.
	approved.Changed, fresh.Fingerprint = true, "fresh"
	if err := CheckApproved(approved, fresh); err != nil {
		t.Fatalf("a transient read error made the plan stale: %v", err)
	}
	// The refusal still names the failure.
	if err := ForeignPortRefusal("incusbr0", fresh.Snapshot.Networks["incusbr0"]); err == nil || !strings.Contains(err.Error(), "timeout after 2 ms") {
		t.Fatalf("refusal = %v", err)
	}
}
