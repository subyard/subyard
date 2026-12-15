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

// newHostRuntime is the network-policy stage of a first yard init: the yard
// has no instance yet, and the host has no saved policy.
func newHostRuntime(instances bool) (Runtime, *yardnetworktest.Host) {
	yard := domain.Context{YardName: "demo", IncusProject: "subyard-demo", YardInstanceName: "yard-demo", IncusBridge: "incusbr0"}
	y := yardnetwork.Yard{Name: "demo", Project: "subyard-demo", Instance: "yard-demo", Network: "incusbr0"}
	// The fake host counts an absent instance as stopped: no NIC is live.
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables",
		Networks: map[string]yardnetwork.Network{"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true,
			Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
		Yards: []yardnetwork.ObservedYard{{Yard: y, ProjectFound: true, ProfileFound: true, ProjectConfig: map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": "incusbr0", "name": "eth0"}},
			InstanceInfo:   ports.InstanceInfo{Status: "Stopped"}, ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(y)}}}})
	service := yardnetworktest.Service(host)
	service.DefaultOn = true
	if instances {
		host.Snapshot.Instances = 1
	}
	return Runtime{Yard: yard, NetworkPolicy: &service, Incus: &testkit.Incus{}}, host
}

// On a new host the network-policy stage of yard init enables isolation as
// yard network isolation on does, binding the yard before it exists.
func TestInitNetworkStageEnablesIsolationOnANewHost(t *testing.T) {
	ctx := context.Background()
	runtime, host := newHostRuntime(false)
	if converged, err := runtime.CheckStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || converged {
		t.Fatalf("new host: converged %v, err %v", converged, err)
	}
	if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil {
		t.Fatal(err)
	}
	policy := host.Stored.Policy
	if !policy.Isolation || !policy.AppliedIsolation || len(policy.Bindings) != 1 || policy.Bindings[0].Yard.Name != "demo" {
		t.Fatalf("policy after init = %+v", policy)
	}
	if converged, err := runtime.VerifyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || !converged {
		t.Fatalf("after init: converged %v, err %v", converged, err)
	}
}

// A host with an Incus instance, as every updated host has, keeps isolation
// off: the stage writes nothing.
func TestInitNetworkStageKeepsIsolationOffOnAHostWithAnInstance(t *testing.T) {
	ctx := context.Background()
	runtime, host := newHostRuntime(true)
	if converged, err := runtime.CheckStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || !converged {
		t.Fatalf("host with an instance: converged %v, err %v", converged, err)
	}
	if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil {
		t.Fatal(err)
	}
	if len(host.Events) != 0 || host.Stored.Content != "" || host.Stored.Policy.Isolation {
		t.Fatalf("stage wrote %v: %+v", host.Events, host.Stored)
	}
}

// A new host whose bridge carries a foreign port, or whose ports Incus did
// not list, cannot isolate the yard: the stage check
// refuses before init changes anything, and so does the stage itself.
func TestInitNetworkStageRefusesAForeignPortOnANewHost(t *testing.T) {
	for name, network := range map[string]yardnetwork.Network{
		"foreign port": {ForeignPorts: []string{"eth1"}},
		"unknown":      {PortsUnknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			runtime, host := newHostRuntime(false)
			bridge := host.Snapshot.Networks["incusbr0"]
			bridge.ForeignPorts, bridge.PortsUnknown = network.ForeignPorts, network.PortsUnknown
			host.Snapshot.Networks["incusbr0"] = bridge
			if _, err := runtime.CheckStage(ctx, ports.ReconcileStageNetworkPolicy); !errors.Is(err, yardnetwork.ErrForeignBridgePort) {
				t.Fatalf("stage check = %v", err)
			}
			if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); !errors.Is(err, yardnetwork.ErrForeignBridgePort) || len(host.Events) != 0 {
				t.Fatalf("stage = %v, events %v", err, host.Events)
			}
		})
	}
}

// One check of the stage inspects the network once.
func TestInitNetworkStageCheckInspectsTheNetworkOnce(t *testing.T) {
	ctx := context.Background()
	runtime, host := newHostRuntime(false)
	if _, err := runtime.CheckStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || host.Inspections != 1 {
		t.Fatalf("new host: err=%v inspections=%d", err, host.Inspections)
	}
}

// Outside yard init, as in a release-owned service reinstall, no host is
// new: an empty inventory enables nothing and a failed inventory read
// refuses nothing.
func TestOnlyYardInitEnablesIsolation(t *testing.T) {
	ctx := context.Background()
	runtime, host := newHostRuntime(false)
	runtime.NetworkPolicy.(*yardnetwork.Service).DefaultOn = false
	if converged, err := runtime.CheckStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || !converged {
		t.Fatalf("empty inventory: converged %v, err %v", converged, err)
	}
	if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || len(host.Events) != 0 {
		t.Fatalf("empty inventory: stage = %v, events %v", err, host.Events)
	}
	host.FailInspect = errors.New("lease read failed")
	if converged, err := runtime.CheckStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || !converged {
		t.Fatalf("failed inventory: converged %v, err %v", converged, err)
	}
	if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || len(host.Events) != 0 {
		t.Fatalf("failed inventory: stage = %v, events %v", err, host.Events)
	}
}
