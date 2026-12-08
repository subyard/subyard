package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// An update names what it does on a host that never chose yard isolation:
// it turns isolation on without restarting yards, or keeps it off and says why.
func TestUpdatePlansDefaultIsolation(t *testing.T) {
	for _, firewall := range []string{"nftables", "xtables", ""} {
		t.Run(firewall, func(t *testing.T) {
			fixture := newFixture(t)
			host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: firewall, Networks: map[string]yardnetwork.Network{
				"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}})
			host.Stored.Policy.Isolation, host.Stored.Default = true, firewall != ""
			program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host}})
			reconciler := filepath.Join(testkit.TempDir(t), "yard-boot-reconcile")
			testkit.WriteFile(t, reconciler, []byte("#!/bin/sh\n"), 0o700)
			program.env["SUBYARD_POWER_RECONCILER_PATH"] = reconciler
			program.env["INCUS_BRIDGE"] = "incusbr0"
			lines := program.defaultIsolationPlanned()
			switch firewall {
			case "nftables":
				if len(lines) != 1 || !strings.Contains(lines[0], "turn on yard isolation") || !strings.Contains(lines[0], "without restarting") {
					t.Fatalf("supported host plan: %q", lines)
				}
			case "xtables":
				if len(lines) != 1 || !strings.HasPrefix(lines[0], `isolation stays off: the Incus firewall driver is "xtables", not nftables`) {
					t.Fatalf("unsupported host plan: %q", lines)
				}
			default:
				// A host that chose already plans nothing here.
				if len(lines) != 0 {
					t.Fatalf("chosen host plan: %q", lines)
				}
			}
			if len(host.Events) != 0 {
				t.Fatalf("planning wrote %v", host.Events)
			}
		})
	}
}

// Status names why isolation stays off on a host whose opt-out an update or
// a boot recorded because the host cannot isolate its yards.
func TestStatusNamesWhyARecordedOptOutStaysOff(t *testing.T) {
	for _, firewall := range []string{"nftables", "xtables"} {
		t.Run(firewall, func(t *testing.T) {
			fixture := newFixture(t)
			const manifestPath = "config/commands.registry"
			fixture.Write(manifestPath, fixture.Read(manifestPath)+"network||@network||local|mutate|dynamic|public|lifecycle|simple|network <command>|network|--json --yes --port --help|status link unlink isolation reconcile\n")
			host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: firewall, Networks: map[string]yardnetwork.Network{
				"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}})
			host.Stored.Policy.Schema, host.Stored.Choice = yardnetwork.SchemaVersion, yardnetwork.IsolationOff
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{Arguments: []string{"network", "status"}, Stdout: &stdout, Stderr: &stderr,
				Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}})
			program.env["INCUS_BRIDGE"] = "incusbr0"
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("status exit=%d: %s", code, stderr.String())
			}
			named := strings.Contains(stdout.String(), `isolation stays off: the Incus firewall driver is "xtables", not nftables; fix it and run yard network isolation on`)
			if named != (firewall == "xtables") {
				t.Fatalf("status output: %s", stdout.String())
			}
		})
	}
}
