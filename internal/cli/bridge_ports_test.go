package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// failingInspectHost fails every network inspection, as a failed Incus read.
type failingInspectHost struct{ yardnetwork.Host }

func (failingInspectHost) InspectNetwork(context.Context, []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	return yardnetwork.Snapshot{}, errors.New("list projects for network reservations: injected failure")
}

// failingPolicyHost fails the policy read with err.
type failingPolicyHost struct {
	yardnetwork.Host
	err error
}

func (host failingPolicyHost) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return yardnetwork.StoredPolicy{}, host.err
}

type bridgeCase struct {
	isolated bool
	// finding is "foreign", "unknown" (not listed), "unreadable" (a failed
	// state read), "read" (a failed inspection), "policy" (an unreadable
	// policy), "unreachable" (no Incus socket) or "" for a clean bridge.
	finding string
}

// foreignPortHost is a host whose yard bridge has the case's finding, with
// isolation on (the yard bound) or off.
func foreignPortHost(yard domain.Context, test bridgeCase) (*yardnetworktest.Host, *yardnetwork.Service) {
	bridge := yard.IncusBridge
	network := yardnetwork.Network{Name: bridge, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}
	switch test.finding {
	case "foreign":
		network.ForeignPorts = []string{"eth1"}
	case "unknown":
		network.PortsUnknown = yardnetwork.PortsUnlisted
	case "unreadable":
		network.PortsUnknown, network.PortsError = yardnetwork.PortsUnreadable, "read the network state: injected failure"
	}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables",
		Networks: map[string]yardnetwork.Network{bridge: network},
		Yards:    []yardnetwork.ObservedYard{{Yard: networkYard(yard), InstanceFound: true}}})
	if test.isolated {
		host.Stored.Policy = yardnetwork.Policy{Isolation: true, AppliedIsolation: true,
			Bindings: []yardnetwork.Binding{{Yard: networkYard(yard), IPv4: "10.80.0.10"}}}
	}
	var inner yardnetwork.Host = host
	switch test.finding {
	case "read":
		inner = failingInspectHost{host}
	case "policy":
		inner = failingPolicyHost{host, errors.New("decode the network policy: injected failure")}
	case "unreachable":
		inner = failingPolicyHost{failingInspectHost{host}, fmt.Errorf("connect to Incus: %w", os.ErrNotExist)}
	}
	keyed := yardnetwork.IDKeyedHost{Host: inner, IDs: func() (map[string]string, error) { return map[string]string{}, nil }}
	service := yardnetworktest.Service(keyed)
	service.Egress = yardnetworktest.CurrentEgress{Host: keyed}
	return host, &service
}

func bridgeFindingText(yard domain.Context, finding string) string {
	switch finding {
	case "foreign":
		return "eth1 on bridge " + yard.IncusBridge
	case "unknown":
		return "the ports of bridge " + yard.IncusBridge + " are unknown"
	}
	return "injected failure"
}

func TestStatusViewsNameAForeignBridgePort(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	loaded, err := fixture.New(Options{}).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []bridgeCase{{false, "foreign"}, {true, "foreign"}, {false, "unknown"}, {false, "read"}, {true, "read"}} {
		text := bridgeFindingText(loaded.Context, test.finding)
		_, service := foreignPortHost(loaded.Context, test)
		var stdout, stderr bytes.Buffer
		incus := lifecycleIncus()
		status := fixture.New(Options{Arguments: []string{"status"}, Incus: incus, Executor: incus, NetworkPolicy: service,
			RemoteControl: &remoteControlStub{}, StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
		// A failed read on an isolated host is a status failure.
		want := 0
		if test.isolated && test.finding == "read" {
			want = 1
		}
		if code := status.Run(context.Background()); code != want {
			t.Fatalf("%+v: exit=%d stderr=%q", test, code, stderr.String())
		}
		if strings.Count(stdout.String(), text) != 1 {
			t.Fatalf("%+v: yard status does not name %q once:\n%s", test, text, stdout.String())
		}
		// The selected yard's status fails the same way.
		stdout.Reset()
		incus = lifecycleIncus()
		selected := fixture.New(Options{Arguments: []string{"-Y", "default", "status"}, Incus: incus, Executor: incus, NetworkPolicy: service,
			RemoteControl: &remoteControlStub{}, StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
		if code := selected.Run(context.Background()); code != want || strings.Count(stdout.String(), text) != 1 {
			t.Fatalf("%+v: yard -Y default status exit=%d stdout=%q stderr=%q", test, code, stdout.String(), stderr.String())
		}
		stdout.Reset()
		network := fixture.New(Options{Arguments: []string{"network", "status"}, Incus: &testkit.Incus{}, NetworkPolicy: service, Stdout: &stdout, Stderr: &stderr})
		if code := network.Run(context.Background()); code != 0 || strings.Count(stdout.String(), text) != 1 {
			t.Fatalf("%+v: yard network status exit=%d stdout=%q stderr=%q", test, code, stdout.String(), stderr.String())
		}
		// Without isolation a bridge finding only warns.
		failures, warnings := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: service}).networkSecurityFindings(context.Background(), loaded)
		reported, other := warnings, failures
		if test.isolated || test.finding == "read" {
			reported, other = failures, warnings
		}
		if strings.Count(strings.Join(reported, "\n"), text) != 1 || strings.Contains(strings.Join(other, "\n"), text) {
			t.Fatalf("%+v: yard security failures = %q, warnings = %q", test, failures, warnings)
		}
	}
}

// updateRequest is an update to release b, or an inspection of the active
// release a, as mutation admission makes after a completed update.
func updateRequest(t *testing.T, configHome string, active bool) releasetransition.ProcessRequest {
	runtimeRoot := testkit.TempDir(t)
	for _, release := range []string{"release-a", "release-b"} {
		if err := os.MkdirAll(filepath.Join(runtimeRoot, "releases", release), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("releases/release-a", filepath.Join(runtimeRoot, "current")); err != nil {
		t.Fatal(err)
	}
	target := releasetransition.ReleaseID("release-b")
	if active {
		target = "release-a"
	}
	return releasetransition.ProcessRequest{Mode: releasetransition.ProcessInspect, RuntimeRoot: runtimeRoot, ConfigHome: configHome,
		Target: target, Direction: releasetransition.DirectionActivateTarget}
}

func TestUpdateRefusesBridgePortFindingsOnlyUnderIsolation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	loaded, err := fixture.New(Options{}).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	update := updateRequest(t, fixture.ConfigHome, false)
	for _, test := range []bridgeCase{
		{false, "foreign"}, {false, "unknown"}, {false, "read"}, {true, ""}, {false, "unreachable"},
		{true, "foreign"}, {true, "unknown"}, {true, "unreadable"}, {true, "read"}, {false, "policy"},
	} {
		host, service := foreignPortHost(loaded.Context, test)
		owner := fixture.New(Options{NetworkPolicy: service}).networkGuardActivationReconciler(update).(*activationStageReconciler)
		changes := 0
		owner.platform = func(context.Context, activationApplicability) (ports.ReconcileStageRunner, error) {
			changes++
			return nil, errors.New("the platform was built")
		}
		owner.authorize = func(context.Context) error {
			changes++
			return nil
		}
		_, err := owner.inspectApplicability(context.Background())
		// An unreadable policy may hide isolation; an unreachable Incus runs no yard.
		if (!test.isolated && test.finding != "policy") || test.finding == "" {
			if err != nil {
				t.Fatalf("%+v: the update was refused: %v", test, err)
			}
			continue
		}
		_, observeErr := owner.Observe(context.Background(), releasetransition.ReleasePair{From: "release-a", Target: "release-b"}, releasetransition.ReleaseLinks{Active: "release-a"})
		reconcileErr := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{Active: "release-a"})
		var diagnostic interface{ ActivationDiagnostic() (string, string) }
		if observeErr == nil || reconcileErr == nil || !errors.As(observeErr, &diagnostic) || changes != 0 || len(host.Events) != 0 {
			t.Fatalf("%+v: observe=%v reconcile=%v changes=%d events=%v", test, observeErr, reconcileErr, changes, host.Events)
		}
		message, retry := diagnostic.ActivationDiagnostic()
		switch test.finding {
		case "foreign", "unknown":
			if !strings.Contains(message, bridgeFindingText(loaded.Context, test.finding)) || !strings.Contains(retry, "rerun yard update") {
				t.Fatalf("%+v: refusal = %q / %q (%v)", test, message, retry, observeErr)
			}
		case "unreadable":
			// The bridge and a fixed reason are public; the Incus error is local.
			if !strings.Contains(message, loaded.Context.IncusBridge) || strings.Contains(message+retry, "injected") ||
				strings.Contains(message+retry, "detach") {
				t.Fatalf("%+v: refusal = %q / %q (%v)", test, message, retry, observeErr)
			}
		default:
			if retry == "" {
				t.Fatalf("%+v: refusal = %q / %q (%v)", test, message, retry, observeErr)
			}
		}
	}
}

// After an update completes, the same owner admits yard stop and yard
// network isolation off: their inspection names the active release.
func TestCompletedUpdateAdmitsCommandsWithAnAttachedPort(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	loaded, err := fixture.New(Options{}).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	_, service := foreignPortHost(loaded.Context, bridgeCase{true, "foreign"})
	for _, request := range []releasetransition.ProcessRequest{
		updateRequest(t, fixture.ConfigHome, true),
		{Mode: releasetransition.ProcessInspect, RuntimeRoot: updateRequest(t, fixture.ConfigHome, false).RuntimeRoot,
			ConfigHome: fixture.ConfigHome, Target: "release-b", Direction: releasetransition.DirectionActivatePrevious},
		{ConfigHome: fixture.ConfigHome},
	} {
		owner := fixture.New(Options{NetworkPolicy: service}).networkGuardActivationReconciler(request).(*activationStageReconciler)
		if _, err := owner.inspectApplicability(context.Background()); err != nil {
			t.Fatalf("%+v: refused = %v", request, err)
		}
	}
}

// Update covers a saved binding whose instance is gone and a registration
// not yet bound, beside the live yards.
func TestUpdateCoversBoundAndRegisteredBridges(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	loaded, err := fixture.New(Options{}).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	update := updateRequest(t, fixture.ConfigHome, false)
	for _, name := range []string{"binding", "registration"} {
		host, service := foreignPortHost(loaded.Context, bridgeCase{true, ""})
		host.Snapshot.Yards = nil
		bridge := loaded.Context.IncusBridge
		if name == "binding" {
			bridge = "boundbr"
			host.Stored.Policy.Bindings = []yardnetwork.Binding{{Yard: yardnetwork.Yard{Name: "gone", Project: "p-gone", Instance: "gone", Network: bridge}, IPv4: "10.81.0.10"}}
		} else {
			host.Stored.Policy.Bindings = nil
		}
		host.Snapshot.Networks[bridge] = yardnetwork.Network{Name: bridge, Type: "bridge", Managed: true, ForeignPorts: []string{"eth9"}}
		owner := fixture.New(Options{NetworkPolicy: service}).networkGuardActivationReconciler(update).(*activationStageReconciler)
		if _, err := owner.inspectApplicability(context.Background()); !errors.Is(err, yardnetwork.ErrForeignBridgePort) || !strings.Contains(err.Error(), "eth9 on bridge "+bridge) {
			t.Fatalf("%s: update = %v", name, err)
		}
	}
}

// Init admission refuses an isolated host's bridge finding before consent,
// on reset and when no stage observes the network policy; without isolation
// reset proceeds.
func TestInitAdmissionChecksTheBridgeUnderIsolation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	loaded, err := fixture.New(Options{}).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	// The host's systemctl does not answer: the instance stage check fails
	// the same way on every host, before the network-policy stage.
	bin := testkit.TempDir(t)
	writeCLIFile(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\nexit 1\n", 0o700)
	yard := loaded.Context
	yard.YardKind = domain.YardContainer
	for _, test := range []struct {
		isolated bool
		mode     initMode
	}{{true, initReset}, {true, initReconcile}, {false, initReset}} {
		host, service := foreignPortHost(yard, bridgeCase{test.isolated, "foreign"})
		runtime := reconcileruntime.Runtime{RepositoryRoot: fixture.Root, NetworkPolicy: service, Incus: &testkit.Incus{}, Yard: yard,
			Environment: []string{"PATH=" + bin}, Stderr: &bytes.Buffer{}}
		execution := &initExecution{platform: runtime, mode: test.mode}
		// The pending instance stage leaves the network-policy stage conditional.
		stages := []application.ReconcileStage{{ID: ports.ReconcileStageInstance, Label: "instance"}, {ID: ports.ReconcileStageNetworkPolicy, Label: "network policy"}}
		err := execution.prepareStages(context.Background(), stages)
		if test.isolated != errors.Is(err, yardnetwork.ErrForeignBridgePort) || len(host.Events) != 0 {
			t.Fatalf("%+v: admission = %v, events %v", test, err, host.Events)
		}
		if test.isolated && execution.approvedPlan.Steps != nil {
			t.Fatalf("%+v: a refused admission approved a plan", test)
		}
		// The stage planning error is reported beside the bridge finding.
		if test.mode == initReconcile && !strings.Contains(fmt.Sprint(err), "AppArmor") {
			t.Fatalf("%+v: admission = %v", test, err)
		}
	}
}

func TestHostNetworkDriftWaitsOnlyAsTheSoleEgressFinding(t *testing.T) {
	changed := yardnetwork.ErrEgressHostNetworksChanged
	foreign := yardnetwork.ForeignPortRefusal("incusbr0", yardnetwork.Network{ForeignPorts: []string{"eth1"}})
	if egressApplyNeeded("on", changed) || !egressApplyNeeded("on", domain.CollectRefusals(changed, foreign)) || !egressApplyNeeded("reconcile", changed) {
		t.Fatal("host network drift beside another finding was ignored, or alone was applied")
	}
}

func TestUpdateAdmissionFollowsTheUnfinishedJournal(t *testing.T) {
	update := releasetransition.ProcessRequest{Mode: releasetransition.ProcessInspect, Target: "b", Direction: releasetransition.DirectionActivateTarget}
	unfinished := &releasetransition.JournalRecord{Goal: releasetransition.Goal{Target: "b", Direction: releasetransition.DirectionActivateTarget},
		Checkpoint: releasetransition.JournalReconciling}
	complete := *unfinished
	complete.Checkpoint = releasetransition.JournalComplete
	rollback := update
	rollback.Direction = releasetransition.DirectionActivatePrevious
	for _, test := range []struct {
		name    string
		request releasetransition.ProcessRequest
		journal *releasetransition.JournalRecord
		active  releasetransition.ReleaseID
		update  bool
	}{
		{"fresh update", update, nil, "a", true},
		// A resume after the link switch still runs the bridge guard.
		{"resumed after the link switch", update, unfinished, "b", true},
		// Stop and isolation off are admitted against a completed journal.
		{"completed journal", update, &complete, "b", false},
		{"no journal on the active release", update, nil, "b", false},
		{"rollback", rollback, unfinished, "a", false},
	} {
		if got := updateAdmission(test.request, test.journal, test.active, nil); got != test.update {
			t.Fatalf("%s: update = %t", test.name, got)
		}
	}
}
