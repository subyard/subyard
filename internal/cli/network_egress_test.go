package cli

import (
	"bytes"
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
// fake helper creates the marker, and the record then covers the bridge;
// a marker that says removed records the removal.
type markerEgress struct {
	marker string
	bridge string
}

func (e markerEgress) ReadEgress() (*yardnetwork.EgressRecord, error) {
	content, err := os.ReadFile(e.marker)
	if err != nil {
		return nil, nil
	}
	if strings.TrimSpace(string(content)) == "corrupt" {
		return nil, errors.New("decode applied host egress rules: corrupt")
	}
	if strings.TrimSpace(string(content)) == "removed" {
		removal, err := yardnetwork.RenderEgress("", nil, nil)
		digest := yardnetwork.EgressDigest(removal)
		return &yardnetwork.EgressRecord{Digest: digest, BaseDigest: digest}, err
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
			helper := []string{"-n", "--", "/engine/yard", "_network-egress", "apply"}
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

func TestOnlyReconcileAppliesChangedHostNetworks(t *testing.T) {
	stale := fmt.Errorf("%w: gateway changed", yardnetwork.ErrEgressNotConverged)
	for _, test := range []struct {
		command string
		drift   error
		want    bool
	}{
		{"link", nil, false},
		{"link", yardnetwork.ErrEgressHostNetworksChanged, false},
		{"unlink", yardnetwork.ErrEgressHostNetworksChanged, false},
		{"reconcile", yardnetwork.ErrEgressHostNetworksChanged, true},
		{"link", stale, true},
		{"isolation", stale, true},
	} {
		if got := egressApplyNeeded(test.command, test.drift); got != test.want {
			t.Errorf("egressApplyNeeded(%s, %v) = %t", test.command, test.drift, got)
		}
	}
}

// The command schedules the root helper on the rules the policy it leaves
// needs: isolation off removes the table. Creating or removing a table needs
// nft, checked before anything changes.
func TestIsolationOffRemovesTheHostRules(t *testing.T) {
	fixture := newFixture(t, withCommands("sudo"))
	marker := filepath.Join(testkit.TempDir(t), "applied")
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{})
	fixture.Exec().On(testkit.Match{Tool: "sudo", Contains: []string{"_network-egress", "apply"}}, testkit.Reply{
		Script: "if [ -s " + marker + " ]; then echo removed > " + marker + "; else echo applied > " + marker + "; fi"})
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{})
	service := &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{},
		Guard: func(context.Context) error { return nil }}
	program := fixture.New(Options{Incus: &testkit.Incus{}, DispatcherPath: "/engine/yard", NetworkPolicy: service})
	program.effectiveUID = func() int { return 1000 }
	program.operatorTerminal = func() bool { return false }
	nft := false
	program.findNFT = func() (string, bool) { return "/usr/sbin/nft", nft }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	bridge := loaded.Context.IncusBridge
	host.Snapshot = yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		bridge: {Name: bridge, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
		Yards: []yardnetwork.ObservedYard{{Yard: networkYard(loaded.Context), ProjectFound: true, ProfileFound: true,
			ProjectConfig:  map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": bridge, "name": "eth0"}},
			IPv4:           "10.80.0.10", MAC: "00:16:3e:00:00:10", ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(networkYard(loaded.Context))},
			InstanceFound: true, InstanceInfo: ports.InstanceInfo{Type: domain.YardContainer, Status: "Stopped"}}}}
	service.Egress = markerEgress{marker: marker, bridge: bridge}
	definition := command.Definition{Name: "network", Handler: "@network", Remote: command.RemoteLocal,
		Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
	run := func(arguments ...string) error {
		prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
			prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments})
		if err != nil {
			return err
		}
		defer prepared.Close()
		orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, loaded, nil, &definition)
		if _, err = prepared.Confirm(context.Background(), orchestrator, true); err != nil {
			return err
		}
		_, err = prepared.Execute(context.Background(), orchestrator, io.Discard)
		return err
	}
	helperRuns := func() int {
		count := 0
		for _, call := range fixture.Exec().Calls() {
			if slices.Equal(call.Args, []string{"-n", "--", "/engine/yard", "_network-egress", "apply"}) {
				count++
			}
		}
		return count
	}
	if err := run("isolation", "on"); err == nil || !strings.Contains(err.Error(), "install nftables") || len(host.Events) != 0 {
		t.Fatalf("isolation on without nft: err=%v events=%v", err, host.Events)
	}
	nft = true
	if err := run("isolation", "on"); err != nil || helperRuns() != 1 {
		t.Fatalf("isolation on: err=%v helper runs=%d", err, helperRuns())
	}
	nft = false
	events := len(host.Events)
	if err := run("isolation", "off"); err == nil || !strings.Contains(err.Error(), "install nftables") || len(host.Events) != events {
		t.Fatalf("isolation off without nft: err=%v events=%v", err, host.Events[events:])
	}
	// An unreadable record may name a table, which the helper removes only with nft.
	testkit.WriteFile(t, marker, []byte("corrupt\n"), 0o600)
	if err := run("isolation", "off"); err == nil || !strings.Contains(err.Error(), "install nftables") || len(host.Events) != events {
		t.Fatalf("isolation off without nft and with an unreadable record: err=%v events=%v", err, host.Events[events:])
	}
	testkit.WriteFile(t, marker, []byte("applied\n"), 0o600)
	// A planner refusal does not hide the missing nft that the removal needs.
	service.ServiceSource = func(yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
		return nil, false, errors.New("service registry unreadable")
	}
	if err := run("isolation", "off"); err == nil || !strings.Contains(err.Error(), "install nftables") ||
		!strings.Contains(err.Error(), "service registry unreadable") || len(host.Events) != events {
		t.Fatalf("isolation off without nft and with a planner refusal: err=%v events=%v", err, host.Events[events:])
	}
	service.ServiceSource = nil
	nft = true
	if err := run("isolation", "off"); err != nil || helperRuns() != 2 || host.Stored.Policy.AppliedIsolation {
		t.Fatalf("isolation off: err=%v helper runs=%d policy=%+v", err, helperRuns(), host.Stored.Policy)
	}
	if record, _ := service.Egress.ReadEgress(); record == nil || record.Bridge != "" {
		t.Fatalf("isolation off left the table: %+v", record)
	}
}

// A teardown whose root egress apply fails still finishes: it warns, and the
// rules of the removed yard stay drift for status until a reconcile.
func TestTeardownWarnsWhenTheHostRulesWereNotApplied(t *testing.T) {
	ctx := context.Background()
	yard := yardnetwork.Yard{Name: "client", Project: "subyard-client", Instance: "yard-client", Network: "incusbr0"}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
		Yards: []yardnetwork.ObservedYard{{Yard: yard, ProjectFound: true, ProfileFound: true,
			ProjectConfig:  map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": "incusbr0", "name": "eth0"}},
			IPv4:           "10.80.0.10", MAC: "00:16:3e:00:00:10", ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(yard)},
			InstanceFound: true, InstanceInfo: ports.InstanceInfo{Type: domain.YardContainer, Status: "Stopped"}}}})
	service := yardnetworktest.Service(host)
	yards := []yardnetwork.Yard{}
	for _, observed := range host.Snapshot.Yards {
		yards = append(yards, observed.Yard)
	}
	on := true
	plan, err := service.Prepare(ctx, yards, yardnetwork.Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	egress := &yardnetworktest.Egress{}
	service.Egress = egress
	service.Host.(*yardnetworktest.Host).Stored.Policy.Services = []yardnetwork.HostService{
		{From: yards[0].Name, Protocol: "tcp", Port: 5432, Destination: yardnetwork.ServiceGateway, Profile: "db"}}
	if err := service.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	var diagnostics strings.Builder
	service.ApplyEgressAsRoot = warnOnEgressFailure(&diagnostics, func(context.Context) error { return errors.New("root helper failed") })
	removal, err := service.PrepareRemoval(ctx, yards[0])
	if err != nil {
		t.Fatal(err)
	}
	remove := func() error {
		host.Snapshot.Yards[0].InstanceFound = false
		return nil
	}
	if err := service.WithRemovals(ctx, []yardnetwork.RemovalPlan{removal}, remove, nil); err != nil {
		t.Fatalf("teardown failed on the root egress apply: %v", err)
	}
	if !strings.Contains(diagnostics.String(), "root helper failed") || !strings.Contains(diagnostics.String(), "yard network reconcile") {
		t.Fatalf("no warning: %q", diagnostics.String())
	}
	if err := service.CheckEgress(ctx, ""); !errors.Is(err, yardnetwork.ErrEgressNotConverged) {
		t.Fatalf("rules of the removed yard are not drift: %v", err)
	}
}

// Both status views name host egress rules that differ from the saved
// policy, such as a removed service left applied, until a reconcile.
func TestYardStatusReportsHostEgressDrift(t *testing.T) {
	fixture := newFixture(t)
	yard := yardnetwork.Yard{Name: "default", Project: "subyard-default", Instance: "yard-default", Network: "incusbr0"}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}})
	host.Stored.Policy = yardnetwork.Policy{Schema: 1, Isolation: true, AppliedIsolation: true,
		Bindings: []yardnetwork.Binding{{Yard: yard, IPv4: "10.80.0.10", MAC: "00:16:3e:00:00:10"}}}
	egress := &yardnetworktest.Egress{}
	service := &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}, Egress: egress}
	// The applied rules still admit a service the policy no longer saves.
	removed := yardnetwork.HostService{From: "default", Protocol: "tcp", Port: 5432, Destination: yardnetwork.ServiceGateway, Profile: "db"}
	host.Stored.Policy.Services = []yardnetwork.HostService{removed}
	if err := service.ApplyEgress(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	host.Stored.Policy.Services = nil
	status := func() string {
		var output strings.Builder
		for _, arguments := range [][]string{{"status"}, {"-Y", "default", "status"}} {
			var stdout, stderr bytes.Buffer
			incus := lifecycleIncus()
			program := fixture.New(Options{Arguments: arguments, Incus: incus, Executor: incus, NetworkPolicy: service,
				StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("%v exit=%d, stdout=%q, stderr=%q", arguments, code, stdout.String(), stderr.String())
			}
			output.WriteString(stdout.String())
		}
		return output.String()
	}
	if output := status(); strings.Count(output, "host egress rules drift") != 2 {
		t.Fatalf("status views do not report the drift:\n%s", output)
	}
	if err := service.ApplyEgress(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if output := status(); strings.Contains(output, "host egress rules drift") {
		t.Fatalf("status views report drift after a reconcile:\n%s", output)
	}
}

// A full uninstall continues past a failed egress apply after its yards are
// gone, with a warning, as an ordinary removal does.
func TestFullUninstallWarnsWhenTheHostRulesWereNotApplied(t *testing.T) {
	var diagnostics strings.Builder
	calls := 0
	convergeEgressAfterYards(context.Background(), &diagnostics, func(context.Context) error {
		calls++
		return errors.New("nft refused")
	})
	if calls != 1 || !strings.Contains(diagnostics.String(), "Warning: nft refused") || !strings.Contains(diagnostics.String(), "yard network reconcile") {
		t.Fatalf("calls=%d diagnostics=%q", calls, diagnostics.String())
	}
}
