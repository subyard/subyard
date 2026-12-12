package reconcileruntime

import (
	"context"
	"errors"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

func bridgePortRuntime(isolated bool) (Runtime, *yardnetworktest.Host) {
	yard := domain.Context{YardName: "demo", IncusProject: "subyard-demo", YardInstanceName: "yard-demo", IncusBridge: "incusbr0"}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"},
			ForeignPorts: []string{"eth1"}}}})
	observed := yardnetwork.Yard{Name: "demo", Project: "subyard-demo", Instance: "yard-demo", Network: "incusbr0"}
	host.Snapshot.Yards = []yardnetwork.ObservedYard{{Yard: observed, ProjectFound: true, ProfileFound: true,
		ProjectConfig:  map[string]string{"restricted": "true"},
		ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": "incusbr0", "name": "eth0"}},
		IPv4:           "10.80.0.10", MAC: "00:16:3e:00:00:10", ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(observed)}}}
	if isolated {
		host.Stored.Policy = yardnetwork.Policy{Schema: yardnetwork.SchemaVersion, Isolation: true, AppliedIsolation: true, Revision: 1, AppliedRevision: 1}
	}
	service := yardnetworktest.Service(yardnetwork.IDKeyedHost{Host: host,
		IDs: func() (map[string]string, error) { return map[string]string{}, nil }})
	return Runtime{NetworkPolicy: service, Incus: &testkit.Incus{}, Yard: yard}, host
}

// Without isolation a foreign bridge port is a status finding: the init
// network-policy stage and the start proceed.
func TestInitWithoutIsolationProceedsWithAForeignBridgePort(t *testing.T) {
	runtime, host := bridgePortRuntime(false)
	if _, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil {
		t.Fatalf("network-policy stage check = %v", err)
	}
	started := false
	if err := runtime.withNetworkStart(context.Background(), func() error { started = true; return nil }); err != nil || !started {
		t.Fatalf("init start = %v, started %v, events %v", err, started, host.Events)
	}
}

// Under isolation the stage check refuses the port even when it is collected
// with drift that applying the stage would fix.
func TestInitUnderIsolationRefusesAForeignPortBesideDrift(t *testing.T) {
	runtime, _ := bridgePortRuntime(true)
	converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy)
	if !errors.Is(err, yardnetwork.ErrForeignBridgePort) || !errors.Is(err, yardnetwork.ErrNotConverged) || converged {
		t.Fatalf("network-policy stage check = %v, %v", converged, err)
	}
}

// Init admission assesses the bridge before any stage observation, and only
// isolation makes a finding refuse.
func TestInitAdmissionRefusesABridgeFindingOnlyUnderIsolation(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		runtime, host := bridgePortRuntime(isolated)
		err := runtime.BridgePortRefusal(context.Background())
		if isolated != errors.Is(err, yardnetwork.ErrForeignBridgePort) || len(host.Events) != 0 {
			t.Fatalf("isolated=%t: refusal = %v, events %v", isolated, err, host.Events)
		}
	}
	var none *yardnetwork.Service
	if err := (Runtime{NetworkPolicy: none}).BridgePortRefusal(context.Background()); err != nil {
		t.Fatalf("no network policy service = %v", err)
	}
}
