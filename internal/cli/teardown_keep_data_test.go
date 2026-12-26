package cli

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// isolatedYardIncus reads the yard's project and profile from the network
// host, as Incus does, so a policy cleanup shows up in the inventory.
type isolatedYardIncus struct {
	*testkit.Incus
	host   *yardnetworktest.Host
	volume string
}

func (fake *isolatedYardIncus) TeardownInventory(_ context.Context, project string) ([]ports.TeardownResource, error) {
	yard := yardnetworktest.Clone(*projectYard(fake.host, project))
	if yard.ProjectConfig["restricted.networks.access"] == "" {
		delete(yard.ProjectConfig, "restricted.networks.access")
	}
	var resources []ports.TeardownResource
	for kind, observed := range map[string]map[string]any{
		"project": {"name": yard.Project, "config": yard.ProjectConfig, "description": ""},
		"profile": {"name": "default", "config": map[string]string{}, "devices": yard.ProfileDevices, "description": ""},
	} {
		binding, err := ports.TeardownBinding(kind, observed)
		if err != nil {
			return nil, err
		}
		resources = append(resources, ports.TeardownResource{Kind: kind, Name: observed["name"].(string), Binding: binding, Observed: observed})
	}
	if fake.volume != "" {
		resources = append(resources, ports.TeardownResource{Kind: "volume", Name: "yard-srv", Pool: "default", Binding: fake.volume})
	}
	return resources, nil
}

func projectYard(host *yardnetworktest.Host, project string) *yardnetwork.ObservedYard {
	return &host.Snapshot.Yards[slices.IndexFunc(host.Snapshot.Yards, func(yard yardnetwork.ObservedYard) bool { return yard.Project == project })]
}

// Forgetting an isolated yard restores its project network access and profile
// NIC. A teardown that keeps data accepts exactly that change and no other.
func TestTeardownKeepDataAcceptsOnlyTheNetworkPolicyCleanup(t *testing.T) {
	for _, test := range []struct {
		name, access, refusal string
		isolationOff          bool
		interfere             func(*isolatedYardIncus, *yardnetwork.ObservedYard)
	}{
		{name: "isolated"},
		{name: "isolated with original access", access: "incusbr0,other"},
		{name: "isolation off", isolationOff: true},
		{name: "foreign NIC setting", refusal: "kind=profile name=default pool= state=changed",
			interfere: func(_ *isolatedYardIncus, yard *yardnetwork.ObservedYard) {
				yard.ProfileDevices["eth0"]["limits.max"] = "private-value"
			}},
		{name: "foreign device", refusal: "kind=profile name=default pool= state=changed",
			interfere: func(_ *isolatedYardIncus, yard *yardnetwork.ObservedYard) {
				yard.ProfileDevices["root"]["size"] = "private-value"
			}},
		{name: "foreign project setting", refusal: "kind=project name=subyard pool= state=changed",
			interfere: func(_ *isolatedYardIncus, yard *yardnetwork.ObservedYard) {
				yard.ProjectConfig["features.images"] = "private-value"
			}},
		{name: "foreign network access", refusal: "kind=project name=subyard pool= state=changed",
			interfere: func(_ *isolatedYardIncus, yard *yardnetwork.ObservedYard) {
				yard.ProjectConfig["restricted.networks.access"] = "private-value"
			}},
		{name: "changed volume", refusal: "kind=volume name=yard-srv pool=default state=changed",
			interfere: func(incus *isolatedYardIncus, _ *yardnetwork.ObservedYard) { incus.volume = strings.Repeat("b", 64) }},
		{name: "lost volume", refusal: "kind=volume name=yard-srv pool=default state=missing",
			interfere: func(incus *isolatedYardIncus, _ *yardnetwork.ObservedYard) { incus.volume = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			program, loaded, incus, _, _ := teardownResetFixture(t)
			yard := networkYard(loaded.Context)
			projectConfig := map[string]string{"features.images": "true", "restricted": "true"}
			if test.access != "" {
				projectConfig["restricted.networks.access"] = test.access
			}
			host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables",
				Networks: map[string]yardnetwork.Network{yard.Network: {Name: yard.Network, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
				Yards: []yardnetwork.ObservedYard{{Yard: yard, ProjectFound: true, ProfileFound: true, InstanceFound: true,
					InstanceInfo: ports.InstanceInfo{Status: "Stopped"}, ProjectConfig: projectConfig,
					ProfileDevices: map[string]map[string]string{
						"eth0": {"type": "nic", "network": yard.Network},
						"root": {"type": "disk", "path": "/", "pool": "default"},
					}}}})
			service := yardnetworktest.Service(yardnetwork.IDKeyedHost{Host: host, IDs: func() (map[string]string, error) { return map[string]string{}, nil }})
			fake := &isolatedYardIncus{Incus: incus, host: host, volume: strings.Repeat("a", 64)}
			program.options.Incus, program.options.NetworkPolicy = fake, &service
			isolation := !test.isolationOff
			plan, err := service.Prepare(ctx, []yardnetwork.Yard{yard}, yardnetwork.Change{Isolation: &isolation})
			if err != nil {
				t.Fatal(err)
			}
			if err := service.Apply(ctx, plan); err != nil {
				t.Fatal(err)
			}
			observed := &host.Snapshot.Yards[0]
			if isolated := observed.ProfileDevices["eth0"]["security.acls"] != ""; isolated != isolation {
				t.Fatalf("fixture isolation = %t, want %t", isolated, isolation)
			}

			execution := &teardown.Execution{KeepData: true}
			if err := program.teardown().Observe(ctx, loaded, execution); err != nil {
				t.Fatal(err)
			}
			if err := service.WithRemoval(ctx, *execution.NetworkRemoval(), func() error {
				observed.InstanceFound = false
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if test.interfere != nil {
				test.interfere(fake, observed)
			}
			err = (&teardown.ResetBaseline{Loaded: loaded, Execution: execution}).Verify(ctx, program.teardown())
			if test.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.HasSuffix(err.Error(), ": "+test.refusal) || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("verification = %v, want refusal %q", err, test.refusal)
			}
		})
	}
}
