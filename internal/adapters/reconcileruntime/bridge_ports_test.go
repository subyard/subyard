package reconcileruntime

import (
	"bytes"
	"context"
	"errors"
	"strings"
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
		host.Stored.Policy = yardnetwork.Policy{Schema: yardnetwork.SchemaVersion, Isolation: true, AppliedIsolation: true, Revision: 1, AppliedRevision: 1,
			Bindings: []yardnetwork.Binding{{Yard: observed, IPv4: "10.80.0.10"}}}
	}
	service := yardnetworktest.Service(yardnetwork.IDKeyedHost{Host: host,
		IDs: func() (map[string]string, error) { return map[string]string{}, nil }})
	return Runtime{NetworkPolicy: &service, Incus: &testkit.Incus{}, Yard: yard}, host
}

// Without isolation a foreign bridge port is a finding: the init
// network-policy stage and the start proceed, and the start shows it.
func TestInitWithoutIsolationProceedsWithAForeignBridgePort(t *testing.T) {
	runtime, host := bridgePortRuntime(false)
	if _, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil {
		t.Fatalf("network-policy stage check = %v", err)
	}
	var stderr bytes.Buffer
	runtime.Stderr = &stderr
	started := false
	if err := runtime.withNetworkStart(context.Background(), func() error { started = true; return nil }); err != nil || !started {
		t.Fatalf("init start = %v, started %v, events %v", err, started, host.Events)
	}
	if !strings.Contains(stderr.String(), "warning: "+yardnetwork.ErrForeignBridgePort.Error()+": eth1 on bridge incusbr0") {
		t.Fatalf("start output = %q", stderr.String())
	}
}

// Under isolation the stage check refuses the port even when the stage has
// drift that applying it would fix.
func TestInitUnderIsolationRefusesAForeignPortBesideDrift(t *testing.T) {
	runtime, _ := bridgePortRuntime(true)
	converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy)
	if !errors.Is(err, yardnetwork.ErrForeignBridgePort) || converged {
		t.Fatalf("network-policy stage check = %v, %v", converged, err)
	}
}

// An update refuses the port while its power installer, which applies the
// host egress rules, is pending, and only under isolation.
func TestPendingPowerInstallerRefusesABridgeFindingUnderIsolation(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		runtime, host := bridgePortRuntime(isolated)
		converged, err := runtime.VerifyStage(context.Background(), ports.ReconcileStagePower)
		if converged || isolated != errors.Is(err, yardnetwork.ErrForeignBridgePort) || len(host.Events) != 0 {
			t.Fatalf("isolated=%t: converged %v, err %v, events %v", isolated, converged, err, host.Events)
		}
	}
}
