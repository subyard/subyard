package yardnetwork_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

func withForeignPort(h *memoryHost, port string) {
	network := h.Snapshot.Networks["incusbr0"]
	network.ForeignPorts = []string{port}
	h.Snapshot.Networks["incusbr0"] = network
}

func withUnknownPorts(h *memoryHost) {
	network := h.Snapshot.Networks["incusbr0"]
	network.PortsUnknown = true
	h.Snapshot.Networks["incusbr0"] = network
}

// Without isolation a foreign port refuses nothing; the egress check of the
// yard's bridge shows it.
func TestWithoutIsolationAForeignBridgePortIsAFinding(t *testing.T) {
	h := newMemoryHost()
	s := bootService(h)
	s.Egress = &yardnetworktest.Egress{}
	withForeignPort(h, "eth1")
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start without isolation = %v", err)
	}
	var finding *BridgePortError
	if err := s.CheckEgress(context.Background(), "incusbr0"); !errors.As(err, &finding) || err != error(finding) ||
		!strings.Contains(err.Error(), "eth1 on bridge incusbr0") {
		t.Fatalf("egress check of the yard bridge = %v", err)
	}
	if err := s.CheckEgress(context.Background(), ""); err != nil {
		t.Fatalf("egress check without a bridge = %v", err)
	}
}

func TestUnderIsolationAForeignOrUnknownBridgePortRefuses(t *testing.T) {
	for _, test := range []struct {
		name, text string
		change     func(*memoryHost)
	}{
		{"foreign port", "eth1 on bridge incusbr0", func(h *memoryHost) { withForeignPort(h, "eth1") }},
		{"unknown membership", "Incus did not list the ports of bridge incusbr0", withUnknownPorts},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, s, _ := isolatedEgressHost(t)
			test.change(h)
			// Without applied rules the finding is the single refusal, as with them.
			for _, apply := range []bool{false, true} {
				if apply {
					if err := s.ApplyEgress(context.Background(), ""); !errors.Is(err, ErrForeignBridgePort) {
						t.Fatalf("apply = %v", err)
					}
				}
				var finding *BridgePortError
				if err := startRefusal(s, h); !errors.As(err, &finding) || err != error(finding) || !strings.Contains(err.Error(), test.text) {
					t.Fatalf("start = %v", err)
				}
				if err := s.CheckEgress(context.Background(), ""); !errors.As(err, &finding) || err != error(finding) {
					t.Fatalf("egress check = %v", err)
				}
			}
		})
	}
}

// Before any yard is bound, the rules would cover the caller's bridge.
func TestPrepareEgressChecksTheBoundElseTheSelectedBridge(t *testing.T) {
	h := newMemoryHost()
	withForeignPort(h, "eth1")
	h.Snapshot.Networks["otherbr"] = Network{Name: "otherbr", Type: "bridge", Managed: true}
	policy := Policy{Isolation: true, AppliedIsolation: true}
	if needsTable, err := PrepareEgress(policy, "incusbr0", h.Snapshot.Networks); needsTable || !errors.Is(err, ErrForeignBridgePort) {
		t.Fatalf("selected bridge: table=%t err=%v", needsTable, err)
	}
	if _, err := PrepareEgress(policy, "otherbr", h.Snapshot.Networks); err != nil {
		t.Fatalf("other selected bridge = %v", err)
	}
	policy.Bindings = []Binding{{Yard: Yard{Name: "a", Project: "p-a", Instance: "a", Network: "otherbr"}, IPv4: "10.0.0.9"}}
	if needsTable, err := PrepareEgress(policy, "incusbr0", h.Snapshot.Networks); !needsTable || err != nil {
		t.Fatalf("bound bridge: table=%t err=%v", needsTable, err)
	}
}

func TestBridgePortErrorNamesTheBridgeAndTheStep(t *testing.T) {
	for _, test := range []struct {
		finding       BridgePortError
		message, next string
	}{
		{BridgePortError{Bridge: "incusbr0", Ports: []string{"eth1", "eth2"}}, "eth1, eth2 on bridge incusbr0", "detach it"},
		{BridgePortError{Bridge: "incusbr0", Unknown: true}, "did not list the ports of bridge incusbr0", "state of bridge incusbr0"},
	} {
		message, next := test.finding.ActivationDiagnostic()
		if !errors.Is(&test.finding, ErrForeignBridgePort) || !strings.Contains(message, test.message) || !strings.Contains(next, test.next) {
			t.Errorf("diagnostic = %q / %q", message, next)
		}
	}
}
