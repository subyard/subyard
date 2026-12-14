package application

import (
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

func TestBootAppliesEgressBeforeAnyPowerChange(t *testing.T) {
	for _, test := range []struct {
		name      string
		instances map[string]ports.InstanceInfo
		failure   error
	}{
		{"no managed yard", map[string]ports.InstanceInfo{}, nil},
		{"failing apply", map[string]ports.InstanceInfo{
			"p/start": managedPowerInstance("p", "start", "Stopped", domain.PowerRunning)}, errors.New("nft refused")},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &testkit.Incus{Instances: test.instances}
			applied := 0
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake,
				NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock,
				ApplyEgress: func(context.Context) error {
					applied++
					return test.failure
				},
				Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
			}
			result, err := reconciler.Run(context.Background())
			if applied != 1 || len(fake.PowerUpdates) != 0 || len(result.Started) != 0 {
				t.Fatalf("applied=%#v updates=%#v result=%#v", applied, fake.PowerUpdates, result)
			}
			if test.failure == nil && err != nil ||
				test.failure != nil && (!errors.Is(err, test.failure) || !strings.Contains(err.Error(), "fail-closed")) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// isolatedBridgeService is the egress service of an isolated host whose
// bridge ports Incus did not list.
func isolatedBridgeService() yardnetwork.Service {
	yard := yardnetwork.Yard{Name: "running", Project: "p", Instance: "running", Network: "incusbr0"}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"},
			PortsUnknown: true}}})
	host.Stored.Policy = yardnetwork.Policy{Isolation: true, AppliedIsolation: true,
		Bindings: []yardnetwork.Binding{{Yard: yard, IPv4: "10.80.0.10"}}}
	service := yardnetworktest.Service(host)
	service.Egress = &yardnetworktest.Egress{}
	return service
}

// A bridge finding withholds starts only: the host network guard and the
// desired stops still run, and a failing guard still stops every yard.
func TestBootOnABridgeFindingKeepsTheGuardAndDesiredStops(t *testing.T) {
	service := isolatedBridgeService()
	for _, test := range []struct {
		name    string
		guard   error
		updates int
	}{
		{"safe host network", nil, 1},
		{"unsafe host network", errors.New("NetworkManager manages the yard bridge"), 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"p/running": managedPowerInstance("p", "running", "Running", domain.PowerRunning),
				"p/stop":    managedPowerInstance("p", "stop", "Running", domain.PowerStopped),
				"p/stopped": managedPowerInstance("p", "stopped", "Stopped", domain.PowerRunning),
			}}
			guarded := 0
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake,
				NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock,
				ApplyEgress: func(ctx context.Context) error { return service.ApplyEgress(ctx, "") },
				Network:     networkGuardFunc(func(context.Context, []string) error { guarded++; return test.guard }),
			}
			result, err := reconciler.Run(context.Background())
			if !errors.Is(err, yardnetwork.ErrForeignBridgePort) || strings.Contains(err.Error(), "fail-closed") != (test.guard != nil) {
				t.Fatalf("err = %v", err)
			}
			if guarded != 1 || len(fake.PowerUpdates) != test.updates || len(result.Started) != 0 {
				t.Fatalf("guard calls %d, power updates %#v, result %#v", guarded, fake.PowerUpdates, result)
			}
		})
	}
}
