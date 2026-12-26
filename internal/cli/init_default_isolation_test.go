package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// newHostInit is init's network-policy stage on a host without a saved
// policy, with the real policy service; plan it with planNetworkStage.
func newHostInit(instances bool) (*setup.Execution, reconcileruntime.Runtime, *yardnetworktest.Host) {
	yard := domain.Context{YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0"}
	y := networkYard(yard)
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
	runtime := reconcileruntime.Runtime{Yard: yard, Incus: &testkit.Incus{}, NetworkPolicy: &service}
	return &setup.Execution{Loaded: config.Loaded{Context: yard}, Mode: setup.Reconcile, Platform: nativeSetup(runtime)}, runtime, host
}

// planNetworkStage plans init with its network-policy stage alone.
func planNetworkStage(execution *setup.Execution) error {
	return execution.PrepareStageObservations(context.Background(),
		[]application.ReconcileStage{{ID: ports.ReconcileStageNetworkPolicy, Label: "Reconcile same-host yard network policy"}}, false, nil)
}

// networkStep is the plan step of the network-policy stage.
func networkStep(t *testing.T, execution *setup.Execution) domain.OperationStep {
	t.Helper()
	steps := execution.OperationSteps()
	index := slices.IndexFunc(steps, func(step domain.OperationStep) bool { return step.ID == "init.stage.network-policy" })
	if index < 0 {
		t.Fatalf("plan steps = %+v", steps)
	}
	return steps[index]
}

// yard init on a new host discloses that its network-policy stage enables
// isolation, from the one inspection that planned the stage, and the stage
// then enables it.
func TestInitOnANewHostEnablesIsolation(t *testing.T) {
	ctx := context.Background()
	execution, runtime, host := newHostInit(false)
	if err := planNetworkStage(execution); err != nil || host.Inspections != 1 {
		t.Fatalf("plan = %v after %d inspections", err, host.Inspections)
	}
	if step := networkStep(t, execution); !strings.Contains(step.Consequence, "enable yard network isolation on this new host") {
		t.Fatalf("network step = %+v", step)
	}
	before := execution.StateBinding()
	if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || !host.Stored.Policy.Isolation || len(host.Stored.Policy.Bindings) != 1 {
		t.Fatalf("stage = %v, policy %+v", err, host.Stored.Policy)
	}
	// A saved policy makes the host not new: a fresh plan differs.
	if err := planNetworkStage(execution); err != nil || execution.NetworkDefault || execution.StateBinding() == before {
		t.Fatalf("after the stage: default=%t err=%v", execution.NetworkDefault, err)
	}
}

// On a new host init discloses the services of the isolation-on plan its
// stage applies, and binds them to the approval.
func TestInitOnANewHostDisclosesTheServicesItSaves(t *testing.T) {
	ctx := context.Background()
	execution, runtime, host := newHostInit(false)
	y := host.Snapshot.Yards[0].Yard
	declared := yardnetwork.HostService{From: y.Name, Protocol: "tcp", Port: 5432, Destination: yardnetwork.ServiceGateway, Profile: "db"}
	service := runtime.NetworkPolicy.(*yardnetwork.Service)
	service.ServiceSource = func(yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
		return []yardnetwork.HostService{declared}, true, nil
	}
	if err := planNetworkStage(execution); err != nil || !slices.Equal(execution.NetworkServices[0], []yardnetwork.HostService{declared}) {
		t.Fatalf("plan: services=%v err=%v", execution.NetworkServices, err)
	}
	if step := networkStep(t, execution); !strings.Contains(step.Consequence, "save network service "+declared.String()) {
		t.Fatalf("network step = %+v", step)
	}
	bound := execution.StateBinding()
	execution.NetworkServices = [2][]yardnetwork.HostService{}
	if execution.StateBinding() == bound {
		t.Fatal("the state binding does not cover the services")
	}
	if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil || !slices.Equal(host.Stored.Policy.Services, []yardnetwork.HostService{declared}) {
		t.Fatalf("stage = %v, services %v", err, host.Stored.Policy.Services)
	}
}

// A new host that cannot isolate refuses init before any change, with a
// foreign port or ports Incus did not list, and every other independent
// finding.
func TestInitOnANewHostRefusesAForeignPort(t *testing.T) {
	for name, network := range map[string]yardnetwork.Network{
		"foreign port": {ForeignPorts: []string{"eth1"}},
		"unknown":      {PortsUnknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			execution, _, host := newHostInit(false)
			bridge := host.Snapshot.Networks["incusbr0"]
			bridge.ForeignPorts, bridge.PortsUnknown = network.ForeignPorts, network.PortsUnknown
			host.Snapshot.Networks["incusbr0"] = bridge
			host.Snapshot.Firewall = "xtables"
			err := planNetworkStage(execution)
			if !errors.Is(err, yardnetwork.ErrForeignBridgePort) || !strings.Contains(err.Error(), "using nftables") || len(host.Events) != 0 {
				t.Fatalf("plan = %v, events %v", err, host.Events)
			}
		})
	}
}

// Init on a host with an instance, as an updated host has, keeps isolation
// as it is and discloses nothing about it.
func TestInitOnAHostWithAnInstanceKeepsIsolationOff(t *testing.T) {
	execution, runtime, host := newHostInit(true)
	if err := planNetworkStage(execution); err != nil || execution.NetworkDefault {
		t.Fatalf("plan: default=%t err=%v", execution.NetworkDefault, err)
	}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil || len(host.Events) != 0 {
		t.Fatalf("stage = %v, events %v", err, host.Events)
	}
}

// The bootstrap init of a provision whose client yard has no project yet
// names the running broker its declared pair restarts: the targets come
// from the policy diff, not from the yards the plan binds now.
func TestBootstrapInitNamesThePairTargetOfAClientWithoutAProject(t *testing.T) {
	ctx := context.Background()
	execution, runtime, host := newHostInit(true)
	client := host.Snapshot.Yards[0]
	client.ProjectFound, client.ProfileFound = false, false
	broker := yardnetwork.Yard{Name: "broker", Project: "subyard-broker", Instance: "yard-broker", Network: "incusbr0"}
	host.Snapshot.Yards = []yardnetwork.ObservedYard{client, {Yard: broker, ProjectFound: true, ProfileFound: true, InstanceFound: true,
		ProjectConfig:  map[string]string{"restricted": "true"},
		ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": "incusbr0", "name": "eth0"}},
		InstanceInfo:   ports.InstanceInfo{Status: "Running"}, IPv4: "10.80.0.11", MAC: "00:16:3e:00:00:11", ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(broker)}}}
	service := runtime.NetworkPolicy.(*yardnetwork.Service)
	on := true
	plan, err := service.Prepare(ctx, []yardnetwork.Yard{broker}, yardnetwork.Change{Isolation: &on})
	if err == nil {
		err = service.Apply(ctx, plan)
	}
	if err != nil || !host.Stored.Policy.AppliedIsolation {
		t.Fatalf("isolate the broker: %v", err)
	}
	service.Egress = &yardnetworktest.Egress{}
	if err := service.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	pair := yardnetwork.Pair{From: "default", To: "broker", Protocol: "tcp", Port: 22, Profile: "peer-client"}
	service.PairSource = func(y yardnetwork.Yard) ([]yardnetwork.Pair, bool, error) {
		return []yardnetwork.Pair{pair}, y.Name == "default", nil
	}
	if err := planNetworkStage(execution); err != nil || !slices.Equal(execution.NetworkPairs[0], []yardnetwork.Pair{pair}) {
		t.Fatalf("plan: pairs=%v err=%v", execution.NetworkPairs, err)
	}
	if step := networkStep(t, execution); !strings.Contains(step.Consequence, "restarts target yards broker") {
		t.Fatalf("network step = %+v", step)
	}
}

// Reset and an init that cannot read Incus show every pair and service the
// yard's profiles declare, and that the stage may enable isolation.
func TestColdInitAndResetShowTheDeclarations(t *testing.T) {
	for _, mode := range []string{"reset", "cold"} {
		t.Run(mode, func(t *testing.T) {
			execution, runtime, host := newHostInit(true)
			y := host.Snapshot.Yards[0].Yard
			declared := yardnetwork.HostService{From: y.Name, Protocol: "tcp", Port: 5432, Destination: yardnetwork.ServiceGateway, Profile: "db"}
			service := runtime.NetworkPolicy.(*yardnetwork.Service)
			service.ServiceSource = func(yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
				return []yardnetwork.HostService{declared}, true, nil
			}
			var err error
			if mode == "reset" {
				execution.Mode = setup.Reset
				err = planNetworkStage(execution)
			} else {
				// Incus is not installed yet: the stage waits for it.
				execution.NetworkStageErr = errors.New("incus is not running")
				execution.Plan = application.ReconcilePlan{Steps: []application.ReconcileStep{
					{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}},
					{Stage: application.ReconcileStage{ID: ports.ReconcileStageNetworkPolicy}, Conditional: true}}}
				err = execution.RecordNetworkStage(nativeSetup(runtime))
			}
			if err != nil || !slices.Equal(execution.NetworkServices[0], []yardnetwork.HostService{declared}) {
				t.Fatalf("plan: services=%v err=%v", execution.NetworkServices, err)
			}
			if step := networkStep(t, execution); !strings.Contains(step.Consequence, "save network service "+declared.String()) ||
				!strings.Contains(step.Consequence, setup.DefaultIsolationConsequence) {
				t.Fatalf("network step = %+v", step)
			}
		})
	}
}

// Only yard init as the operator runs it, and the recreation of cleanup
// --hard, lets the network-policy stage enable isolation.
func TestOnlyOperatorInitMayEnableIsolation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	service := yardnetworktest.Service(yardnetworktest.NewHost(yardnetwork.Snapshot{}))
	program := fixture.New(Options{NetworkPolicy: &service})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	defaultOn := func(cli *CLI) bool {
		return cli.initPlatform(loaded, nil).(reconcileruntime.Runtime).NetworkPolicy.(*yardnetwork.Service).DefaultOn
	}
	if defaultOn(program) || !defaultOn(program.hardCleanupOperation()) {
		t.Fatal("only the recreation of cleanup --hard may enable isolation here")
	}
	for _, test := range []struct {
		service, release, want bool
	}{{false, false, true}, {true, false, false}, {false, true, false}} {
		program.releaseTransitionChild = test.release
		prepared := &preparedCommand{CLI: program, serviceChild: test.service, Loaded: loaded, Arguments: []string{"--bogus"}}
		_ = prepared.prepareOrdinaryInit(context.Background(), nil)
		if program.initDefaultIsolation != test.want {
			t.Fatalf("%+v: default on %t", test, program.initDefaultIsolation)
		}
	}
}

// A reset reports a foreign port on the yard's bridge together with a
// declaration it cannot resolve.
func TestResetReportsAForeignPortAndABadDeclaration(t *testing.T) {
	execution, runtime, host := newHostInit(false)
	execution.Mode = setup.Reset
	bridge := host.Snapshot.Networks["incusbr0"]
	bridge.ForeignPorts = []string{"eth1"}
	host.Snapshot.Networks["incusbr0"] = bridge
	runtime.NetworkPolicy.(*yardnetwork.Service).ServiceSource = func(yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
		return nil, false, errors.New("bad service declaration")
	}
	err := planNetworkStage(execution)
	if !errors.Is(err, yardnetwork.ErrForeignBridgePort) || !strings.Contains(err.Error(), "bad service declaration") {
		t.Fatalf("plan = %v", err)
	}
}

// On a host with an instance and isolation off, a conditional stage refuses
// no declaration it cannot resolve: the stage saves none.
func TestConditionalStageWithoutIsolationIgnoresBadDeclarations(t *testing.T) {
	execution, runtime, _ := newHostInit(true)
	runtime.NetworkPolicy.(*yardnetwork.Service).ServiceSource = func(yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
		return nil, false, errors.New("services registry is unreadable")
	}
	execution.Plan = application.ReconcilePlan{Steps: []application.ReconcileStep{
		{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}},
		{Stage: application.ReconcileStage{ID: ports.ReconcileStageNetworkPolicy}, Conditional: true}}}
	if err := execution.RecordNetworkStage(nativeSetup(runtime)); err != nil {
		t.Fatalf("conditional stage without isolation = %v", err)
	}
}
