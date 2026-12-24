package cli

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// projectIncus reads the whole yard from the network host, so that both the
// physical removal and the policy cleanup show up in every observation.
type projectIncus struct{ *isolatedYardIncus }

func (fake projectIncus) TeardownInventory(ctx context.Context, project string) ([]ports.TeardownResource, error) {
	yard := fake.host.Snapshot.Yards[0]
	if !yard.ProjectFound {
		return nil, nil
	}
	resources, err := fake.isolatedYardIncus.TeardownInventory(ctx, project)
	if yard.InstanceFound {
		resources = append(resources, ports.TeardownResource{Kind: "instance", Name: yard.Instance, Binding: strings.Repeat("c", 64)})
	}
	return resources, err
}

func (fake projectIncus) ReconcileState(context.Context, string, string, string, string, string) (ports.ReconcileState, error) {
	yard := yardnetworktest.Clone(fake.host.Snapshot.Yards[0])
	if yard.ProjectConfig["restricted.networks.access"] == "" {
		delete(yard.ProjectConfig, "restricted.networks.access")
	}
	return ports.ReconcileState{ProjectFound: yard.ProjectFound, ProjectConfig: yard.ProjectConfig, ProfileFound: yard.ProfileFound,
		ProfileConfig: map[string]string{}, ProfileDevices: yard.ProfileDevices, InstanceFound: yard.InstanceFound, VolumeFound: fake.volume != ""}, nil
}

type runnerFunc func(domain.AdapterRequest) error

func (run runnerFunc) Run(_ context.Context, request domain.AdapterRequest, _ io.Reader) (domain.AdapterResult, string, error) {
	return domain.AdapterResult{Schema: 1, OperationID: request.OperationID, Status: "ok"}, "", run(request)
}

// Incus may refuse to delete the yard's project, for example while something
// else is still in it. The uninstall then names the project and keeps its
// network policy, and the same command finishes once the project can go, also
// after an earlier release cleaned up around the project it had left behind.
func TestFullTeardownFinishesAfterTheProjectWasLeft(t *testing.T) {
	const stale = "operation plan is stale"
	for _, test := range []struct {
		name string
		// keepsDevices: Incus also refused the removal of the profile devices.
		keepsDevices, isolationOff bool
		// earlier: the first run was that of a release that went on to the
		// network policy.
		earlier   bool
		access    string
		interfere func(*projectIncus, *yardnetwork.ObservedYard)
		refusal   string
	}{
		{name: "isolated"},
		{name: "isolated, devices kept", keepsDevices: true},
		{name: "isolation off", isolationOff: true},
		{name: "earlier release", earlier: true},
		{name: "earlier release, devices kept", earlier: true, keepsDevices: true},
		{name: "earlier release, devices kept, original access", earlier: true, keepsDevices: true, access: "incusbr0,other"},
		{name: "earlier release, isolation off", earlier: true, isolationOff: true},
		{name: "foreign project setting", earlier: true, keepsDevices: true, refusal: stale,
			interfere: func(_ *projectIncus, yard *yardnetwork.ObservedYard) {
				yard.ProjectConfig["user.subyard.data_home"] = "/other"
			}},
		{name: "foreign network access", earlier: true, keepsDevices: true, refusal: stale,
			interfere: func(_ *projectIncus, yard *yardnetwork.ObservedYard) {
				yard.ProjectConfig["restricted.networks.access"] = "other"
			}},
		{name: "foreign NIC", earlier: true, keepsDevices: true, refusal: stale,
			interfere: func(_ *projectIncus, yard *yardnetwork.ObservedYard) {
				yard.ProfileDevices["eth0"]["network"] = "other"
			}},
		{name: "foreign device", earlier: true, refusal: stale,
			interfere: func(_ *projectIncus, yard *yardnetwork.ObservedYard) {
				yard.ProfileDevices["data"] = map[string]string{"type": "disk"}
			}},
		{name: "changed volume", earlier: true, refusal: stale,
			interfere: func(incus *projectIncus, _ *yardnetwork.ObservedYard) { incus.volume = strings.Repeat("b", 64) }},
		{name: "instance again", earlier: true, refusal: stale,
			interfere: func(_ *projectIncus, yard *yardnetwork.ObservedYard) { yard.InstanceFound = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
			store, plan := interruptedFullUninstall(t, fixture, yardstate.BootID(), false)
			loaded, err := fixture.New(Options{Incus: lifecycleIncus(), NetworkPolicy: allowTestNetworkPolicy()}).loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			yard := networkYard(loaded.Context)
			projectConfig := map[string]string{"restricted": "true"}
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
			base := lifecycleIncus()
			base.Instances = nil
			incus := projectIncus{&isolatedYardIncus{Incus: base, host: host, volume: strings.Repeat("a", 64)}}
			isolation := !test.isolationOff
			change, err := service.Prepare(ctx, []yardnetwork.Yard{yard}, yardnetwork.Change{Isolation: &isolation})
			if err != nil {
				t.Fatal(err)
			}
			if err := service.Apply(ctx, change); err != nil {
				t.Fatal(err)
			}

			// The approved plan of the running uninstall.
			approved := &fullTeardown{full: true, Assessed: true}
			approved.selectYard(loaded)
			if err := fixture.New(Options{Incus: incus, NetworkPolicy: &service}).observeTeardownYard(ctx, loaded, approved, false); err != nil {
				t.Fatal(err)
			}
			plan.Stage, plan.Yards = uninstall.RecoveryProducersStopped, approved.Yards
			plan.BindInstances()
			_, binding, err := store.Read()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Save(plan, &binding); err != nil {
				t.Fatal(err)
			}

			observed := &host.Snapshot.Yards[0]
			leaves := true
			remove := func() {
				observed.InstanceFound, incus.volume = false, ""
				if !test.keepsDevices {
					delete(observed.ProfileDevices, "eth0")
					delete(observed.ProfileDevices, "root")
				}
				if !leaves {
					observed.ProjectFound, observed.ProfileFound = false, false
					observed.ProjectConfig, observed.ProfileDevices = nil, nil
				}
			}
			var actions []string
			runner := runnerFunc(func(request domain.AdapterRequest) error {
				actions = append(actions, request.Action)
				switch request.Action {
				case "apply":
					remove()
				case "remove-files":
					return os.Remove(plan.Trees[0].Path)
				}
				return nil
			})
			run := func() fixtureRun {
				actions = nil
				return fixture.Run(Options{AdapterRunner: runner, Incus: incus, NetworkPolicy: &service}, "teardown", "--full", "--yes")
			}

			if test.earlier {
				// It reported either this policy failure or the project after
				// a complete policy cleanup.
				_ = service.WithRemoval(ctx, *approved.networkRemoval(), func() error { remove(); return nil })
			} else {
				before := yardnetworktest.Clone(host.Stored)
				access := observed.ProjectConfig["restricted.networks.access"]
				if first := run(); first.Code == 0 || !strings.Contains(first.Stderr, "project "+yard.Project) || !slices.Contains(actions, "apply") {
					t.Fatalf("a project left behind: exit=%d actions=%v stderr=%s", first.Code, actions, first.Stderr)
				}
				if !host.Stored.SameContent(before) || observed.ProjectConfig["restricted.networks.access"] != access {
					t.Error("the network policy of the remaining project was changed")
				}
			}
			if test.interfere != nil {
				test.interfere(&incus, observed)
			}
			leaves = false
			again := run()
			if test.refusal != "" {
				if again.Code == 0 || !strings.Contains(again.Stderr, test.refusal) || slices.Contains(actions, "apply") || !observed.ProjectFound {
					t.Fatalf("exit=%d actions=%v stderr=%s", again.Code, actions, again.Stderr)
				}
				return
			}
			if again.Code != 0 || observed.ProjectFound || len(host.Stored.Policy.Bindings) != 0 {
				t.Fatalf("repeated uninstall: exit=%d actions=%v stderr=%s", again.Code, actions, again.Stderr)
			}
			if _, err := os.Lstat(store.Directory); !os.IsNotExist(err) {
				t.Fatalf("recovery directory remains: %v", err)
			}
		})
	}
}
