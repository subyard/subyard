package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

type bridgeCase struct {
	isolated bool
	// finding is "foreign", "unknown" or "" for a clean bridge.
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
		network.PortsUnknown = true
	}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables",
		Networks: map[string]yardnetwork.Network{bridge: network},
		Yards:    []yardnetwork.ObservedYard{{Yard: networkYard(yard), InstanceFound: true}}})
	if test.isolated {
		host.Stored.Policy = yardnetwork.Policy{Isolation: true, AppliedIsolation: true,
			Bindings: []yardnetwork.Binding{{Yard: networkYard(yard), IPv4: "10.80.0.10"}}}
	}
	keyed := yardnetwork.IDKeyedHost{Host: host, IDs: func() (map[string]string, error) { return map[string]string{}, nil }}
	service := yardnetworktest.Service(keyed)
	service.Egress = yardnetworktest.CurrentEgress{Host: keyed}
	return host, &service
}

func bridgeFindingText(yard domain.Context, finding string) string {
	if finding == "unknown" {
		return "did not list the ports of bridge " + yard.IncusBridge
	}
	return "eth1 on bridge " + yard.IncusBridge
}

func TestStatusViewsNameAForeignBridgePort(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	loaded, err := fixture.New(Options{}).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []bridgeCase{{false, "foreign"}, {true, "foreign"}, {false, "unknown"}, {true, "unknown"}} {
		text := bridgeFindingText(loaded.Context, test.finding)
		_, service := foreignPortHost(loaded.Context, test)
		var stdout, stderr bytes.Buffer
		incus := lifecycleIncus()
		status := fixture.New(Options{Arguments: []string{"status"}, Incus: incus, Executor: incus, NetworkPolicy: service,
			RemoteControl: &remoteControlStub{}, StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
		// A finding is no status failure.
		want := 0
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
		failures, warnings := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: service}).networkAudit(loaded).Findings(context.Background(), nil)
		reported, other := warnings, failures
		if test.isolated {
			reported, other = failures, warnings
		}
		if strings.Count(strings.Join(reported, "\n"), text) != 1 || strings.Contains(strings.Join(other, "\n"), text) {
			t.Fatalf("%+v: yard security failures = %q, warnings = %q", test, failures, warnings)
		}
	}
}

// Init refuses an isolated host's bridge finding before consent, on reset and
// while the network-policy stage is conditional; without isolation reset
// proceeds.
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
		mode     setup.Mode
	}{{true, setup.Reset}, {true, setup.Reconcile}, {false, setup.Reset}} {
		host, service := foreignPortHost(yard, bridgeCase{test.isolated, "foreign"})
		runtime := reconcileruntime.Runtime{RepositoryRoot: fixture.Root, NetworkPolicy: service, Incus: &testkit.Incus{}, Yard: yard,
			Environment: []string{"PATH=" + bin}, Stderr: &bytes.Buffer{}}
		execution := &setup.Execution{Platform: nativeSetup(runtime), Mode: test.mode}
		// The pending instance stage leaves the network-policy stage conditional.
		stages := []application.ReconcileStage{{ID: ports.ReconcileStageInstance, Label: "instance"}, {ID: ports.ReconcileStageNetworkPolicy, Label: "network policy"}}
		err := execution.PrepareStageObservations(context.Background(), stages, false, nil)
		if test.isolated != errors.Is(err, yardnetwork.ErrForeignBridgePort) || len(host.Events) != 0 {
			t.Fatalf("%+v: admission = %v, events %v", test, err, host.Events)
		}
		if test.isolated && execution.ApprovedPlan.Steps != nil {
			t.Fatalf("%+v: a refused admission approved a plan", test)
		}
		// The stage planning error is reported beside the bridge finding.
		if test.mode == setup.Reconcile && !strings.Contains(fmt.Sprint(err), "AppArmor") {
			t.Fatalf("%+v: admission = %v", test, err)
		}
	}
}
