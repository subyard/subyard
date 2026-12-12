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
// bridge membership is unknown because a read failed.
func isolatedBridgeService() yardnetwork.Service {
	yard := yardnetwork.Yard{Name: "running", Project: "p", Instance: "running", Network: "incusbr0"}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"},
			PortsUnknown: yardnetwork.PortsUnreadable, PortsError: "list instances for bridge ports in project p: injected failure"}}})
	host.Stored.Policy = yardnetwork.Policy{Isolation: true, AppliedIsolation: true,
		Bindings: []yardnetwork.Binding{{Yard: yard, IPv4: "10.80.0.10"}}}
	service := yardnetworktest.Service(host)
	service.Egress = &yardnetworktest.Egress{}
	return service
}

func TestBootKeepsRunningYardsOnAForeignBridgePort(t *testing.T) {
	service := isolatedBridgeService()
	finding := yardnetwork.ForeignPortRefusal("incusbr0", yardnetwork.Network{ForeignPorts: []string{"eth1"}})
	planner := errors.New("yard isolation requires a standalone Incus host using nftables")
	for _, test := range []struct {
		name   string
		policy bootNetworkPolicyFunc
		egress func(context.Context) error
		stops  bool
	}{
		// The egress service refuses the unknown membership.
		{"egress apply", allowBootNetworkPolicy, func(ctx context.Context) error { return service.ApplyEgress(ctx, "") }, false},
		{"start check", func(context.Context, yardnetwork.Yard, func() error) error { return finding }, applyBootEgress, false},
		// Any other refusal beside a finding still stops yards fail-closed.
		{"start check beside a planner refusal", func(context.Context, yardnetwork.Yard, func() error) error {
			return domain.CollectRefusals(planner, finding)
		}, applyBootEgress, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"p/running": managedPowerInstance("p", "running", "Running", domain.PowerRunning),
				"p/stopped": managedPowerInstance("p", "stopped", "Stopped", domain.PowerRunning),
			}}
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake,
				NetworkPolicy: test.policy, EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: test.egress,
				Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
			}
			_, err := reconciler.Run(context.Background())
			if !errors.Is(err, yardnetwork.ErrForeignBridgePort) || strings.Contains(err.Error(), "fail-closed") != test.stops {
				t.Fatalf("err = %v", err)
			}
			if (len(fake.PowerUpdates) != 0) != test.stops {
				t.Fatalf("power updates: %#v", fake.PowerUpdates)
			}
		})
	}
}
