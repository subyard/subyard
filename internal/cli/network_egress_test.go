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

	"github.com/Subyard/Subyard/internal/application/security"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// markerEgress reports the host egress rules a root helper applied: the
// fake helper creates the marker, and the record then covers the bridge;
// a marker that says removed records the removal.
type countingEgress struct {
	markerEgress
	reads *int
}

func (e countingEgress) ReadEgress() (*yardnetwork.EgressRecord, error) {
	*e.reads++
	return e.markerEgress.ReadEgress()
}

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
	if strings.TrimSpace(string(content)) == "stale" {
		// Rules rendered for another policy, such as a removed service.
		return &yardnetwork.EgressRecord{Digest: "stale", BaseDigest: "stale", Bridge: e.bridge}, nil
	}
	if strings.TrimSpace(string(content)) == "hostchanged" {
		// Rules for the policy, applied before the host networks changed.
		networks := map[string]yardnetwork.Network{e.bridge: {Name: e.bridge, Type: "bridge", Managed: true,
			Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}
		base, err := yardnetwork.RenderEgress(e.bridge, networks, nil)
		return &yardnetwork.EgressRecord{Digest: "older-host-networks", BaseDigest: yardnetwork.EgressDigest(base), Bridge: e.bridge}, err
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

func (markerEgress) MarkEgressPending(string) error { return nil }

func (markerEgress) ApplyEgress(context.Context, string, yardnetwork.EgressRecord) error {
	return errors.New("the network command applies egress rules only through its root helper")
}

func TestNetworkIsolationAppliesHostEgressThroughRootHelper(t *testing.T) {
	for _, test := range []struct {
		helperApplies, uplink, planner bool
		// prior is "hostchanged" for rules applied before the host networks
		// changed, or "noproject" for a registered yard without a project.
		prior string
	}{{true, false, false, ""}, {false, false, false, ""}, {false, true, false, ""}, {false, true, true, ""},
		{false, true, false, "hostchanged"}, {false, true, false, "noproject"}} {
		helperApplies := test.helperApplies
		t.Run(fmt.Sprintf("applied=%t/uplink=%t/planner=%t/%s", helperApplies, test.uplink, test.planner, test.prior), func(t *testing.T) {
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
				network := host.Snapshot.Networks[bridge]
				network.ForeignPorts = []string{"eth1"}
				host.Snapshot.Networks[bridge] = network
			}
			if test.planner {
				// The planner refuses the firewall; the uplink is reported with it.
				host.Snapshot.Firewall = "xtables"
			}
			switch test.prior {
			case "hostchanged":
				// The uplink is reported beside drift that alone would wait.
				writeCLIFile(t, marker, "hostchanged", 0o600)
				host.Stored.Policy = yardnetwork.Policy{Schema: yardnetwork.SchemaVersion, Isolation: true, AppliedIsolation: true, Revision: 1, AppliedRevision: 1,
					Bindings: []yardnetwork.Binding{{Yard: networkYard(loaded.Context), IPv4: "10.80.0.10"}}}
			case "noproject":
				host.Snapshot.Yards = nil
			}
			service.Egress = markerEgress{marker: marker, bridge: bridge}
			definition := command.Definition{Name: "network", Family: command.FamilyNetwork, Remote: command.RemoteLocal,
				Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
			prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
				prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: []string{"isolation", "on"}})
			if test.uplink {
				// A bridge with an uplink refuses before any policy write or restart.
				if err == nil || !strings.Contains(err.Error(), "eth1") || test.planner && !strings.Contains(err.Error(), "nftables") || len(host.Events) != 0 {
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
	definition := command.Definition{Name: "network", Family: command.FamilyNetwork, Remote: command.RemoteLocal,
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
	// Reconcile replaces or removes an unreadable record whatever the planner refuses.
	testkit.WriteFile(t, marker, []byte("corrupt\n"), 0o600)
	if err := run("reconcile"); err == nil || !strings.Contains(err.Error(), "install nftables") ||
		!strings.Contains(err.Error(), "service registry unreadable") || len(host.Events) != events {
		t.Fatalf("reconcile without nft, with an unreadable record and a planner refusal: err=%v events=%v", err, host.Events[events:])
	}
	testkit.WriteFile(t, marker, []byte("applied\n"), 0o600)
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

// Both status views, and the summary under a remote selector, name this
// host's egress rules that differ from the saved policy until a reconcile.
func TestYardStatusReportsHostEgressDrift(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withCommands("sudo"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "peer", "config.env"),
		"ACCESS_KIND=remote\nOWNER_ENDPOINT=peer.example\n")
	marker := filepath.Join(testkit.TempDir(t), "applied")
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{})
	fixture.Exec().On(testkit.Match{Tool: "sudo", Contains: []string{"_network-egress", "apply"}}, testkit.Reply{
		Script: "echo applied > " + marker})
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{})
	service := &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{},
		Guard: func(context.Context) error { return nil }}
	// Status refreshes the owner inventory, so each network command starts anew.
	networkProgram := func() (*CLI, config.Loaded) {
		t.Helper()
		program := fixture.New(Options{Incus: &testkit.Incus{}, DispatcherPath: "/engine/yard", NetworkPolicy: service})
		program.effectiveUID = func() int { return 1000 }
		program.operatorTerminal = func() bool { return false }
		program.findNFT = func() (string, bool) { return "/usr/sbin/nft", true }
		loaded, err := program.loadContext("default")
		if err != nil {
			t.Fatal(err)
		}
		return program, loaded
	}
	_, loaded := networkProgram()
	bridge := loaded.Context.IncusBridge
	host.Snapshot = yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		bridge: {Name: bridge, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
		Yards: []yardnetwork.ObservedYard{{Yard: networkYard(loaded.Context), ProjectFound: true, ProfileFound: true,
			ProjectConfig:  map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": bridge, "name": "eth0"}},
			IPv4:           "10.80.0.10", MAC: "00:16:3e:00:00:10", ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(networkYard(loaded.Context))},
			InstanceFound: true, InstanceInfo: ports.InstanceInfo{Type: domain.YardContainer, Status: "Stopped"}}}}
	service.Egress = markerEgress{marker: marker, bridge: bridge}
	definition := command.Definition{Name: "network", Family: command.FamilyNetwork, Remote: command.RemoteLocal,
		Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
	network := func(arguments ...string) {
		t.Helper()
		program, loaded := networkProgram()
		prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
			prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments})
		if err != nil {
			t.Fatalf("network %v: %v", arguments, err)
		}
		defer prepared.Close()
		orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, loaded, nil, &definition)
		if _, err = prepared.Confirm(context.Background(), orchestrator, true); err != nil {
			t.Fatalf("network %v: %v", arguments, err)
		}
		if _, err = prepared.Execute(context.Background(), orchestrator, io.Discard); err != nil {
			t.Fatalf("network %v: %v", arguments, err)
		}
	}
	views := [][]string{{"status"}, {"-Y", "default", "status"}, {"-Y", "peer", "status", "--all"}}
	drifting := func() []int {
		reported := []int{}
		for _, arguments := range views {
			var stdout, stderr bytes.Buffer
			incus := lifecycleIncus()
			status := fixture.New(Options{Arguments: arguments, Incus: incus, Executor: incus, NetworkPolicy: service,
				RemoteControl: &remoteControlStub{}, StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
			if code := status.Run(context.Background()); code != 0 {
				t.Fatalf("%v exit=%d, stdout=%q, stderr=%q", arguments, code, stdout.String(), stderr.String())
			}
			reported = append(reported, strings.Count(stdout.String(), "host egress rules drift"))
		}
		return reported
	}
	network("isolation", "on")
	if reported := drifting(); !slices.Equal(reported, []int{0, 0, 0}) {
		t.Fatalf("status views report drift on applied rules: %v", reported)
	}
	// The applied rules still admit a service the policy no longer saves.
	testkit.WriteFile(t, marker, []byte("stale\n"), 0o600)
	if reported := drifting(); !slices.Equal(reported, []int{1, 1, 1}) {
		t.Fatalf("status views %v do not all report the drift: %v", views, reported)
	}
	// Detailed status reuses its security audit's egress check once.
	reads := 0
	service.Egress = countingEgress{markerEgress{marker: marker, bridge: bridge}, &reads}
	var audited bytes.Buffer
	program, loaded := networkProgram()
	program.options.Stdout = &audited
	var egress security.Egress
	program.networkAudit(loaded).Findings(context.Background(), &egress)
	program.printEgressDrift(context.Background(), loaded, "  ", &egress)
	if reads != 1 || strings.Count(audited.String(), "host egress rules drift") != 1 {
		t.Fatalf("audit and status line read the rules %d times: %q", reads, audited.String())
	}
	service.Egress = markerEgress{marker: marker, bridge: bridge}
	// A failed inventory refresh does not hide the independently read drift.
	broken := filepath.Join(fixture.ConfigHome, "yards", "broken.env")
	nested := filepath.Join(fixture.ConfigHome, "yards", "broken", "config.env")
	fixture.Write(broken, "")
	fixture.Write(nested, "")
	var stdout, stderr bytes.Buffer
	incus := lifecycleIncus()
	summary := fixture.New(Options{Arguments: []string{"status", "--all"}, Incus: incus, Executor: incus, NetworkPolicy: service,
		RemoteControl: &remoteControlStub{}, StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
	if code := summary.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), "Warning: owner inventory refresh:") ||
		strings.Count(stdout.String(), "host egress rules drift") != 1 {
		t.Fatalf("summary with a broken registration: exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	for _, path := range []string{broken, nested, filepath.Dir(nested)} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	network("reconcile")
	if reported := drifting(); !slices.Equal(reported, []int{0, 0, 0}) {
		t.Fatalf("status views report drift after a reconcile: %v", reported)
	}
}

// A full uninstall continues past a failed egress apply after its yards are
// gone, with a warning, and still removes its files, as an ordinary removal does.
func TestFullUninstallWarnsWhenTheHostRulesWereNotApplied(t *testing.T) {
	var diagnostics strings.Builder
	leaves := []string{}
	saved := &uninstall.RecoveryPlan{Yards: []uninstall.RecoveryYard{{}}}
	err := removeFilesAfterYards(context.Background(), &diagnostics, saved, func(action string) error {
		leaves = append(leaves, action)
		if action == "converge-egress" {
			return errors.New("nft refused")
		}
		return nil
	}, func() error { return nil })
	if err != nil || !slices.Equal(leaves, []string{"converge-egress", "remove-files"}) ||
		!strings.Contains(diagnostics.String(), "Warning: nft refused") || !strings.Contains(diagnostics.String(), "yard network reconcile") {
		t.Fatalf("err=%v leaves=%v diagnostics=%q", err, leaves, diagnostics.String())
	}
}

// While nothing is bound, a selected yard bridge that does not exist yet
// refuses no network command; only a foreign port on it would.
func TestNetworkCommandsAcceptAMissingUnboundBridge(t *testing.T) {
	fixture := newFixture(t)
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables"})
	service := &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}, Guard: func(context.Context) error { return nil }}
	program := fixture.New(Options{Incus: &testkit.Incus{}, DispatcherPath: "/engine/yard", NetworkPolicy: service})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition := command.Definition{Name: "network", Family: command.FamilyNetwork, Remote: command.RemoteLocal,
		Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
		prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: []string{"isolation", "on"}})
	if err != nil {
		t.Fatalf("isolation on without the bridge = %v", err)
	}
	prepared.Close()
}
