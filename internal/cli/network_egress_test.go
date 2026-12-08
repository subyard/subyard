package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// markerEgress reports the host egress rules a root helper applied: the
// fake helper creates the marker, and the record then covers the bridge.
type markerEgress struct {
	marker string
	bridge string
}

func (e markerEgress) ReadEgress() (*yardnetwork.EgressRecord, error) {
	if _, err := os.Stat(e.marker); err != nil {
		return nil, nil
	}
	networks := map[string]yardnetwork.Network{e.bridge: {Name: e.bridge, Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}
	script, err := yardnetwork.RenderEgress(e.bridge, networks, nil)
	digest := yardnetwork.EgressDigest(script)
	return &yardnetwork.EgressRecord{Digest: digest, BaseDigest: digest, Bridge: e.bridge}, err
}

func (markerEgress) ConnectedPrefixes(string) ([]netip.Prefix, error) { return nil, nil }

func (markerEgress) ApplyEgress(context.Context, string, yardnetwork.EgressRecord) error {
	return errors.New("the network command applies egress rules only through its root helper")
}

func TestNetworkIsolationAppliesHostEgressThroughRootHelper(t *testing.T) {
	for _, test := range []struct {
		helperApplies, uplink bool
	}{{true, false}, {false, false}, {false, true}} {
		helperApplies := test.helperApplies
		t.Run(fmt.Sprintf("applied=%t/uplink=%t", helperApplies, test.uplink), func(t *testing.T) {
			fixture := newFixture(t, withCommands("sudo", "nft"))
			marker := filepath.Join(testkit.TempDir(t), "applied")
			fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{})
			script := "true"
			if helperApplies {
				script = ": > " + marker
			}
			fixture.Exec().On(testkit.Match{Tool: "sudo", Contains: []string{"_network-egress", "apply"}}, testkit.Reply{Script: script})
			host := yardnetworktest.NewHost(yardnetwork.Snapshot{})
			service := &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{},
				Guard: func(context.Context) error { return nil }}
			program := fixture.New(Options{Incus: &testkit.Incus{}, DispatcherPath: "/engine/yard", NetworkPolicy: service})
			program.effectiveUID = func() int { return 1000 }
			program.operatorTerminal = func() bool { return false }
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			bridge := loaded.Context.IncusBridge
			// A stopped yard takes its ACL without a restart.
			host.Snapshot = yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
				bridge: {Name: bridge, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
				Yards: []yardnetwork.ObservedYard{{Yard: networkYard(loaded.Context), ProjectFound: true, ProfileFound: true,
					ProjectConfig:  map[string]string{"restricted": "true"},
					ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": bridge, "name": "eth0"}},
					IPv4:           "10.80.0.10", MAC: "00:16:3e:00:00:10", ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(networkYard(loaded.Context))},
					InstanceFound: true, InstanceInfo: ports.InstanceInfo{Type: domain.YardContainer, Status: "Stopped"}}}}
			if test.uplink {
				host.Snapshot.Networks[bridge].Config["bridge.external_interfaces"] = "eth1"
			}
			service.Egress = markerEgress{marker: marker, bridge: bridge}
			definition := command.Definition{Name: "network", Handler: "@network", Remote: command.RemoteLocal,
				Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
			prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
				prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: []string{"isolation", "on"}})
			if test.uplink {
				// A bridge with an uplink refuses before any policy write or restart.
				if err == nil || !strings.Contains(err.Error(), "eth1") || len(host.Events) != 0 {
					t.Fatalf("isolation of a bridge with an uplink: err=%v events=%v", err, host.Events)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			if assessment := prepared.Plan.Assessment; assessment == nil ||
				!slices.ContainsFunc(assessment.Consequences, func(line string) bool { return strings.Contains(line, "inet subyard_egress") }) {
				t.Fatalf("plan does not disclose host egress rules: %#v", assessment)
			}
			orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, loaded, nil, &definition)
			if _, err = prepared.Confirm(context.Background(), orchestrator, true); err != nil {
				t.Fatal(err)
			}
			_, err = prepared.Execute(context.Background(), orchestrator, io.Discard)
			helper := []string{"-n", "--", "/engine/yard", "_network-egress", "apply", "incusbr0"}
			if !slices.ContainsFunc(fixture.Exec().Calls(), func(call testkit.Call) bool { return slices.Equal(call.Args, helper) }) {
				t.Fatalf("root egress helper was not run: %#v", fixture.Exec().Calls())
			}
			if helperApplies != (err == nil) || !host.Stored.Policy.AppliedIsolation {
				t.Fatalf("isolation result: err=%v policy=%+v", err, host.Stored.Policy)
			}
			if !helperApplies && !errors.Is(err, yardnetwork.ErrEgressNotConverged) {
				t.Fatalf("unverified egress rules = %v", err)
			}
		})
	}
}

type uninitializedNetworkPolicyLock struct{}

func (uninitializedNetworkPolicyLock) Acquire(context.Context) (func(), error) {
	return nil, fmt.Errorf("%w; run 'yard init': no such directory", yardnetwork.ErrLockNotInitialized)
}

func TestIsolationOffBeforeAnyEgressRulesNeedsNoRootHelper(t *testing.T) {
	fixture := newFixture(t, withCommands("sudo", "nft"))
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{})
	fixture.Exec().On(testkit.Match{Tool: "sudo", Contains: []string{"_network-egress", "apply"}},
		testkit.Reply{Script: "echo 'host network policy lock is not initialized' >&2; exit 1"})
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{})
	// A host that never chose has isolation on by default.
	host.Stored.Policy.Isolation, host.Stored.Default = true, true
	// Before the first init, the host lock does not exist either.
	service := &yardnetwork.Service{Host: host, Lock: uninitializedNetworkPolicyLock{},
		Guard: func(context.Context) error { return nil }}
	program := fixture.New(Options{Incus: &testkit.Incus{}, DispatcherPath: "/engine/yard", NetworkPolicy: service})
	program.effectiveUID = func() int { return 1000 }
	program.operatorTerminal = func() bool { return false }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	bridge := loaded.Context.IncusBridge
	host.Snapshot = yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		bridge: {Name: bridge, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}}
	// No helper ever applied rules on this host, as before its first init.
	service.Egress = markerEgress{marker: filepath.Join(testkit.TempDir(t), "applied"), bridge: bridge}
	definition := command.Definition{Name: "network", Handler: "@network", Remote: command.RemoteLocal,
		Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
		prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: []string{"isolation", "off"}})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, loaded, nil, &definition)
	if _, err = prepared.Confirm(context.Background(), orchestrator, true); err != nil {
		t.Fatal(err)
	}
	if _, err = prepared.Execute(context.Background(), orchestrator, io.Discard); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(fixture.Exec().Calls(), func(call testkit.Call) bool { return slices.Contains(call.Args, "_network-egress") }) {
		t.Fatalf("isolation off ran the root egress helper with no rules applied: %#v", fixture.Exec().Calls())
	}
	if host.Stored.Policy.Isolation || host.Stored.Choice != yardnetwork.IsolationOff {
		t.Fatalf("isolation off was not recorded: %+v", host.Stored)
	}
}

func TestOnlyReconcileAppliesChangedHostNetworks(t *testing.T) {
	stale := fmt.Errorf("%w: gateway changed", yardnetwork.ErrEgressNotConverged)
	for _, test := range []struct {
		command string
		toggled bool
		drift   error
		want    bool
	}{
		{"link", false, nil, false},
		{"link", false, yardnetwork.ErrEgressHostNetworksChanged, false},
		{"unlink", false, yardnetwork.ErrEgressHostNetworksChanged, false},
		{"reconcile", false, yardnetwork.ErrEgressHostNetworksChanged, true},
		{"link", false, stale, true},
		{"isolation", true, nil, true},
	} {
		if got := egressApplyNeeded(test.command, test.toggled, test.drift); got != test.want {
			t.Errorf("egressApplyNeeded(%s, %t, %v) = %t", test.command, test.toggled, test.drift, got)
		}
	}
}
