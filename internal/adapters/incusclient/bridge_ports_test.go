package incusclient

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

func bridgePortsServer(t *testing.T) *networkIncusServer {
	t.Helper()
	fake := newNetworkIncusServer(t)
	fake.projects["default"] = fakeProject{ETag: "default-v1"}
	fake.projects["other"] = fakeProject{ETag: "other-v1", Config: map[string]string{"features.networks": "true"}}
	fake.instances["default/yard-a"] = fakeInstance{Data: map[string]any{
		"name": "yard-a", "project": "default", "type": "container", "status": "Running",
		"config": map[string]string{"volatile.eth0.host_name": "veth1a2b"},
	}}
	fake.instances["other/vm"] = fakeInstance{Data: map[string]any{
		"name": "vm", "project": "other", "type": "virtual-machine", "status": "Running",
		"expanded_config": map[string]string{"volatile.lan.host_name": "tap77"},
	}}
	return fake
}

func TestInspectNetworkStoresOnlyForeignBridgePorts(t *testing.T) {
	fake := bridgePortsServer(t)
	fake.networks["incusbr0"] = fakeNetwork{Type: "bridge", Managed: true, Config: map[string]string{},
		Ports: []string{"veth1a2b", "wlan0", "eth1", "tap77", "incusbr0-mtu", "yardbr1-mtu"}}
	fake.networks["yardbr1"] = fakeNetwork{Type: "bridge", Managed: true, Config: map[string]string{},
		Ports: []string{"veth1a2b"}}
	fake.networks["emptybr"] = fakeNetwork{Type: "bridge", Managed: true, Config: map[string]string{}}
	snapshot, err := New(fake.socket, "projects").InspectNetwork(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Instance ports in any project are allowed and never stored: they change
	// on every start and would make approved plans stale. So is the bridge's
	// own Incus MTU port, but not another bridge's.
	if got := snapshot.Networks["incusbr0"]; !reflect.DeepEqual(got.ForeignPorts, []string{"eth1", "wlan0", "yardbr1-mtu"}) || got.PortsUnknown {
		t.Fatalf("incusbr0 = %#v", got)
	}
	for _, name := range []string{"yardbr1", "emptybr"} {
		if got := snapshot.Networks[name]; got.ForeignPorts != nil || got.PortsUnknown {
			t.Fatalf("%s = %#v", name, got)
		}
	}
}

func TestInspectNetworkRecordsUnknownBridgeMembership(t *testing.T) {
	fake := bridgePortsServer(t)
	// No kernel interface: no ports.
	fake.networks["downbr"] = fakeNetwork{Type: "bridge", Managed: true, Config: map[string]string{}, Down: true}
	// Incus lists no ports for a bridge that is not a kernel bridge.
	fake.networks["ovsbr"] = fakeNetwork{Type: "bridge", Managed: true, Config: map[string]string{}, Unlisted: true}
	fake.networks["failbr"] = fakeNetwork{Type: "bridge", Managed: true, Config: map[string]string{}}
	fake.failures["GET /1.0/networks/failbr/state"] = http.StatusInternalServerError
	snapshot, err := New(fake.socket, "projects").InspectNetwork(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Networks["downbr"]; got.ForeignPorts != nil || got.PortsUnknown {
		t.Fatalf("bridge without an interface = %#v", got)
	}
	if got := snapshot.Networks["ovsbr"]; !got.PortsUnknown {
		t.Fatalf("bridge without listed ports = %#v", got)
	}
	if got := snapshot.Networks["failbr"]; !got.PortsUnknown {
		t.Fatalf("bridge whose state read failed = %#v", got)
	}
}

func TestInspectNetworkRereadsHostNamesForAPortAttachedDuringTheRead(t *testing.T) {
	for _, test := range []struct {
		name      string
		saved     bool
		foreign   []string
		instances int
	}{{"saved after attach", true, nil, 3}, {"still foreign", false, []string{"veth9c"}, 2}} {
		t.Run(test.name, func(t *testing.T) {
			fake := bridgePortsServer(t)
			fake.networks["incusbr0"] = fakeNetwork{Type: "bridge", Managed: true, Config: map[string]string{},
				Ports: []string{"veth1a2b", "veth9c"}}
			// Incus saves the host name just after it attaches the port.
			fake.onNetworkState = func() {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				if test.saved {
					fake.instances["default/yard-b"] = fakeInstance{Data: map[string]any{
						"name": "yard-b", "project": "default", "type": "container", "status": "Running",
						"config": map[string]string{"volatile.eth0.host_name": "veth9c"},
					}}
				}
			}
			snapshot, err := New(fake.socket, "projects").InspectNetwork(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := snapshot.Networks["incusbr0"].ForeignPorts; !reflect.DeepEqual(got, test.foreign) || fake.stateReads != 2 {
				t.Fatalf("foreign ports = %#v after %d state reads", got, fake.stateReads)
			}
			// The instance the second read listed counts: the host is not new.
			if snapshot.Instances != test.instances {
				t.Fatalf("instances = %d, want %d", snapshot.Instances, test.instances)
			}
		})
	}
}

// isolatedClient is the Incus client with an isolation policy bound to bridge.
type isolatedClient struct {
	*Client
	bridge string
}

func (client isolatedClient) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	yard := yardnetwork.Yard{Name: "default", Project: "default", Instance: "yard-a", Network: client.bridge}
	return yardnetwork.StoredPolicy{Policy: yardnetwork.Policy{Isolation: true, AppliedIsolation: true,
		Bindings: []yardnetwork.Binding{{Yard: yard, IPv4: "10.80.0.10"}}}}, nil
}

// A failed second inspection leaves no partial snapshot: the read fails as
// a bridge finding, which boot never answers by stopping yards.
func TestInspectNetworkFailsAsABridgeFindingWhenTheRereadFails(t *testing.T) {
	fake := bridgePortsServer(t)
	fake.networks["incusbr0"] = fakeNetwork{Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.80.0.1/24"}, Ports: []string{"veth1a2b", "veth9c"}}
	fake.onNetworkState = func() {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.failures["GET /1.0/instances"] = http.StatusInternalServerError
	}
	client := New(fake.socket, "projects")
	if snapshot, err := client.InspectNetwork(context.Background(), nil); !errors.Is(err, yardnetwork.ErrForeignBridgePort) || snapshot.Networks != nil {
		t.Fatalf("inspection = %#v, %v", snapshot, err)
	}
	fake.mu.Lock()
	delete(fake.failures, "GET /1.0/instances")
	fake.mu.Unlock()
	service := yardnetworktest.Service(isolatedClient{client, "incusbr0"})
	service.Egress = &yardnetworktest.Egress{}
	if err := service.ApplyEgress(context.Background(), ""); !errors.Is(err, yardnetwork.ErrForeignBridgePort) {
		t.Fatalf("egress apply = %v", err)
	}
}
