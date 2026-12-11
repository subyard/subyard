package yardnetwork_test

import (
	"context"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestPublishedSourcesAreOutsideTheBridgeSubnetAndItsGateway(t *testing.T) {
	sources := strings.Split(FixturePublished, ",")
	if len(sources) != 25 || !slices.Contains(sources, "10.80.0.1/32") {
		t.Fatalf("sources = %v", sources)
	}
	subnet := netip.MustParsePrefix("10.80.0.0/24")
	inside := func(address string) bool {
		addr := netip.MustParseAddr(address)
		return slices.ContainsFunc(sources, func(source string) bool { return netip.MustParsePrefix(source).Contains(addr) })
	}
	for _, address := range []string{"10.80.0.1", "0.0.0.0", "10.79.255.255", "10.80.1.0", "192.168.1.5", "203.0.113.7", "255.255.255.255"} {
		if !inside(address) {
			t.Errorf("published port does not admit %s", address)
		}
	}
	for _, address := range []string{"10.80.0.0", "10.80.0.10", "10.80.0.255"} {
		if inside(address) {
			t.Errorf("published port admits the bridge address %s", address)
		}
	}
	for _, source := range sources {
		prefix := netip.MustParsePrefix(source)
		if prefix.Bits() != 32 && prefix.Overlaps(subnet) {
			t.Errorf("source %s overlaps the bridge subnet", source)
		}
	}
}

// publishedVMHost isolates the fixture with yard a as a VM that publishes
// tcp/41999 through a selected resource route, then rewrites its ACL as an
// earlier release left it: open to every source.
func publishedVMHost(t *testing.T) (*memoryHost, Service) {
	t.Helper()
	ctx := context.Background()
	host := newMemoryHost()
	service := memoryService(host)
	contract := resource.ProxyContract{Profile: "sample", Resource: "relay", Device: "sample-relay",
		Connect: "tcp:guest:41999", AddressPolicy: resource.ProxyAddressOwnerIPv4TCP, OwnershipMetadata: true}
	service.ContractSource = func(Yard) ([]resource.ProxyContract, error) { return []resource.ProxyContract{contract}, nil }
	instance := &host.Snapshot.Yards[0].InstanceInfo
	instance.Type = domain.YardVM
	device := map[string]string{"type": "proxy", "listen": "tcp:203.0.113.10:42000", "connect": "tcp:10.80.0.10:41999", "bind": "host", "nat": "true"}
	instance.Devices = map[string]map[string]string{"eth0": {"type": "nic", "ipv4.address": "10.80.0.10"}, contract.Device: maps.Clone(device)}
	instance.LocalDevices = map[string]map[string]string{contract.Device: maps.Clone(device)}
	instance.LocalConfig = map[string]string{contract.OwnershipKey(): contract.OwnershipValue(device)}
	instance.Config = maps.Clone(instance.LocalConfig)
	on := true
	plan, err := service.Prepare(ctx, fixtureYards(host), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	acl := &host.Snapshot.Yards[0].ACL
	restricted := Rule{Action: "allow", State: "enabled", Source: FixturePublished, Protocol: "tcp", DestinationPort: "41999"}
	index := slices.Index(acl.Ingress, restricted)
	if index < 0 {
		t.Fatalf("published port is not restricted: %+v", acl.Ingress)
	}
	acl.Ingress[index].Source = ""
	host.Events = nil
	return host, service
}

func TestRunningYardKeepsUnrestrictedPublishedPortsUntilReconcile(t *testing.T) {
	ctx := context.Background()
	host, service := publishedVMHost(t)
	plan, err := service.Prepare(ctx, fixtureYards(host), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Changed || !slices.Equal(plan.Unrestricted, []string{"a"}) {
		t.Fatalf("an ensure would restart the running yard: changed=%t unrestricted=%v", plan.Changed, plan.Unrestricted)
	}
	status, err := service.Status(ctx, fixtureYards(host))
	if err != nil || !status.Converged || !strings.Contains(status.Diagnostic, "published ports of running yards a") {
		t.Fatalf("status = %+v, %v", status, err)
	}
	reconcile, err := service.Prepare(ctx, fixtureYards(host), Change{Restrict: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(reconcile.Updates) != 1 || reconcile.Updates[0].Yard.Name != "a" || len(reconcile.Unrestricted) != 0 {
		t.Fatalf("reconcile does not restrict yard a: %+v", reconcile.Updates)
	}
	if err := service.Apply(ctx, reconcile); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(host.Events, []string{"policy", "stop:a", "nic", "acl", "nic", "policy", "start:a", "policy"}) {
		t.Fatalf("events = %v", host.Events)
	}
	if !slices.ContainsFunc(host.Snapshot.Yards[0].ACL.Ingress, func(rule Rule) bool { return rule.DestinationPort == "41999" && rule.Source == FixturePublished }) {
		t.Fatalf("reconcile left the port open: %+v", host.Snapshot.Yards[0].ACL.Ingress)
	}
}

func TestStartRestrictsAStoppedYardsUnrestrictedPublishedPorts(t *testing.T) {
	ctx := context.Background()
	for _, detached := range []bool{false, true} {
		host, service := publishedVMHost(t)
		host.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
		if detached {
			// An interrupted earlier restriction detached the ACL only.
			delete(host.Snapshot.Yards[0].ProfileDevices["eth0"], "security.acls")
		}
		service.Host = bootService(host).Host
		started := false
		if err := service.WithStart(ctx, host.Snapshot.Yards[0].Yard, func() error { started = true; return nil }); err != nil {
			t.Fatal(err)
		}
		yard := host.Snapshot.Yards[0]
		if !started || yard.ProfileDevices["eth0"]["security.acls"] != ACLName(yard.Yard) ||
			!slices.ContainsFunc(yard.ACL.Ingress, func(rule Rule) bool { return rule.DestinationPort == "41999" && rule.Source == FixturePublished }) {
			t.Fatalf("detached=%t: started=%t nic=%v ingress=%+v", detached, started, yard.ProfileDevices["eth0"], yard.ACL.Ingress)
		}
		if slices.ContainsFunc(host.Events, func(event string) bool { return strings.HasPrefix(event, "stop:") || event == "policy" }) {
			t.Fatalf("start restarted yards or changed the policy: %v", host.Events)
		}
	}
}

// Boot knows the stable IDs only from the instance markers and relabels no
// ACL: restricting keeps the stable-ID owner label the ACL already has.
func TestBootRestrictionKeepsTheStableIDLabel(t *testing.T) {
	ctx := context.Background()
	host, service := publishedVMHost(t)
	host.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	host.Snapshot.Yards[0].ACL.Config[ACLYardLabel] = r3YardA
	service.Host = IDKeyedHost{Host: host, IDs: func() (map[string]string, error) { return map[string]string{"a": r3YardA}, nil }}
	if err := service.WithStart(ctx, host.Snapshot.Yards[0].Yard, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	acl := host.Snapshot.Yards[0].ACL
	if acl.Config[ACLYardLabel] != r3YardA ||
		!slices.ContainsFunc(acl.Ingress, func(rule Rule) bool { return rule.DestinationPort == "41999" && rule.Source == FixturePublished }) {
		t.Fatalf("label=%q ingress=%+v", acl.Config[ACLYardLabel], acl.Ingress)
	}
}
