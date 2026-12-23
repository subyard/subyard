package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// brokenYardsFixture is an isolated host of the default yard, alpha, beta and
// gamma whose saved policy is applied.
func brokenYardsFixture(t *testing.T) (*cliFixture, *yardnetworktest.Host, Options) {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig(), withYards("alpha", "beta", "gamma"))
	names := []string{"default", "alpha", "beta", "gamma"}
	var observed []yardnetwork.ObservedYard
	var yards []yardnetwork.Yard
	for index, name := range names {
		if name != "default" {
			fixture.Write(filepath.Join(fixture.ConfigHome, "yards", name, "config.env"), "SSH_PORT="+[]string{"", "2231", "2232", "2233"}[index]+"\n")
		}
		loaded, err := fixture.New(Options{}).loadContext(name)
		if err != nil {
			t.Fatal(err)
		}
		yard := networkYard(loaded.Context)
		yards = append(yards, yard)
		observed = append(observed, yardnetwork.ObservedYard{Yard: yard, ProjectFound: true, ProfileFound: true, InstanceFound: true,
			ProjectConfig:  map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": yard.Network, "name": "eth0"}},
			InstanceInfo:   ports.InstanceInfo{Status: "Stopped"}, ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(yard)}})
	}
	bridge := yards[0].Network
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables", Yards: observed,
		Networks: map[string]yardnetwork.Network{bridge: {Name: bridge, Type: "bridge", Managed: true,
			Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}})
	service := yardnetworktest.Service(host)
	on := true
	plan, err := service.Prepare(context.Background(), yards, yardnetwork.Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	host.Events = nil
	return fixture, host, Options{Incus: &testkit.Incus{}, NetworkPolicy: &service, Prompt: &testkit.Prompt{}}
}

// A yard that cannot be read is named once with its reason and next step, and
// the others are still checked: by yard network status, its JSON and yard
// security. What changes the network keeps refusing.
func TestNetworkReportsCheckTheOtherYardsBesideBrokenOnes(t *testing.T) {
	const (
		isolated  = "Isolation: desired=true applied=true; converged="
		revision  = " (revision 1/1)\n"
		twice     = "both yards/beta/config.env and yards/beta.env exist. Merge their settings into one file and remove the other"
		beta      = "yard beta could not be checked: " + twice + " (next: merge the named files into one, then run config validate)"
		gamma     = "yard gamma could not be checked: yards/gamma/config.env:1: SSH_PORT (local scalar settings): invalid port value; must be in range 1..65535 (next: correct the named configuration source, then run config validate)"
		binding   = "yard beta could not be checked: its registration differs from its saved network binding, instance yard-beta in project subyard-beta on bridge incusbr0; restore these settings"
		drift     = "the network settings of yard alpha are not converged; repair the yards that could not be checked, then run yard network reconcile"
		loadBeta  = `load power context "beta": ` + twice
		loadGamma = `load power context "gamma": $CONFIG/yards/gamma/config.env:1: SSH_PORT (scalar settings): invalid port value; must be in range 1..65535`
	)
	registerTwice := func(fixture *cliFixture) {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "beta.env"), "SSH_PORT=2232\n")
	}
	breakGamma := func(fixture *cliFixture) {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "gamma", "config.env"), "SSH_PORT=none\n")
	}
	for _, test := range []struct {
		name    string
		prepare func(*cliFixture)
		drifted bool
		// broken are the diagnostics of the yards left out; the drift of
		// alpha follows them.
		broken []string
		// refused is what a network change reports.
		refused string
	}{
		{name: "none", refused: ""},
		{name: "registered twice", prepare: registerTwice, broken: []string{beta}, refused: loadBeta},
		{name: "unloadable with a saved binding", prepare: breakGamma, broken: []string{gamma}, refused: loadGamma},
		{name: "registration differs from the binding", prepare: func(fixture *cliFixture) {
			fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "beta", "config.env"), "SSH_PORT=2232\nINCUS_BRIDGE=otherbr0\n")
		}, broken: []string{binding}, refused: "yard beta registration differs from its network binding"},
		{name: "two broken beside a drifted yard", prepare: func(fixture *cliFixture) { registerTwice(fixture); breakGamma(fixture) }, drifted: true,
			broken: []string{beta, gamma}, refused: loadBeta + "; " + loadGamma},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, host, options := brokenYardsFixture(t)
			if test.prepare != nil {
				test.prepare(fixture)
			}
			if test.drifted {
				host.Snapshot.Yards[1].ProjectConfig["restricted.networks.access"] = "foreign"
			}
			converged, code, stderr := "true", 0, ""
			findings := slices.Clone(test.broken)
			if len(test.broken) != 0 {
				converged, code, stderr = "unknown", 1, "yard: network: status is incomplete: repair the yards that could not be checked\n"
			}
			if test.drifted {
				converged = "false"
				findings = append(findings, drift)
			}
			stdout := isolated + converged + revision
			if len(findings) != 0 {
				stdout += "Diagnostic: " + strings.Join(findings, "; ") + "\n"
			}
			if run := fixture.Run(options, "network", "status"); run.Code != code || run.Stdout != stdout+"No explicit links.\n" || run.Stderr != stderr {
				t.Errorf("network status: exit=%d\n got %s%s\nwant %s%s", run.Code, run.Stdout, run.Stderr, stdout, stderr)
			}

			run := fixture.Run(options, "network", "status", "--json")
			want, err := json.Marshal(yardnetwork.Status{Policy: host.Stored.Policy, Converged: len(findings) == 0, Diagnostic: strings.Join(findings, "; ")})
			if err != nil {
				t.Fatal(err)
			}
			if run.Code != code || run.Stdout != string(want)+"\n" || run.Stderr != stderr {
				t.Errorf("network status --json: exit=%d\n got %s%s\nwant %s\n%s", run.Code, run.Stdout, run.Stderr, want, stderr)
			}

			run = fixture.Run(options, "security", "--quiet")
			stderr = ""
			for _, broken := range test.broken {
				stderr += "  [fail] yard network policy check is incomplete: " + broken + "\n"
			}
			if test.drifted {
				stderr += "  [fail] yard network policy is not converged: " + drift + "\n"
			}
			if run.Code != code || run.Stderr != stderr {
				t.Errorf("security: exit=%d\n got %s\nwant %s", run.Code, run.Stderr, stderr)
			}

			for _, change := range []string{"link default alpha", "isolation off", "reconcile"} {
				if test.refused == "" {
					continue
				}
				refusal{args: "network " + change + " --yes", want: "prepare network: " + test.refused}.expect(t, fixture, options)
			}
			if len(host.Events) != 0 {
				t.Errorf("the host changed: %v", host.Events)
			}
		})
	}
}

// A selected yard that does not load refuses as for every other command; the
// report runs from any yard that does.
func TestNetworkStatusOfABrokenSelectedYard(t *testing.T) {
	fixture, _, options := brokenYardsFixture(t)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "beta.env"), "SSH_PORT=2232\n")
	for _, command := range []string{"network status", "security"} {
		run := fixture.Run(options, append([]string{"-Y", "beta"}, strings.Fields(command)...)...)
		if run.Code != 2 || run.Stdout != "" || !strings.Contains(run.Stderr, "both yards/beta/config.env and yards/beta.env exist") {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q", command, run.Code, run.Stdout, run.Stderr)
		}
		run = fixture.Run(options, append([]string{"-Y", "alpha"}, strings.Fields(command)...)...)
		if run.Code != 1 || strings.Count(run.Stdout+run.Stderr, "yard beta could not be checked") != 1 {
			t.Errorf("%s of alpha: exit=%d stdout=%q stderr=%q", command, run.Code, run.Stdout, run.Stderr)
		}
	}
}

// Whatever plans or applies a change needs every registered yard: one that
// does not load can hold a port, an address or a link. The refusal names each.
func TestChangesRefuseBesideUnreadableYards(t *testing.T) {
	fixture, host, options := brokenYardsFixture(t)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "beta.env"), "SSH_PORT=2232\n")
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "gamma", "config.env"), "SSH_PORT=none\n")
	for _, args := range []string{"-Y fresh init --yes", "-Y alpha init --yes"} {
		if run := fixture.Run(options, strings.Fields(args)...); run.Code == 0 || !strings.Contains(run.Stderr, "both yards/beta/config.env and yards/beta.env exist") {
			t.Errorf("%s: exit=%d stderr=%q", args, run.Code, run.Stderr)
		}
	}
	program := fixture.New(options)
	loaded, err := program.loadContext("alpha")
	if err != nil {
		t.Fatal(err)
	}
	refused := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), `load power context "beta": both `) || !strings.Contains(err.Error(), `; load power context "gamma": `) {
			t.Errorf("%s = %v", name, err)
		}
	}
	for _, locked := range []bool{false, true} {
		contexts, err := program.powerYardContextsLocked(loaded, locked)
		if refused("registered yards", err); contexts != nil {
			t.Errorf("a partial set of yards was returned: %v", contexts)
		}
	}
	definitions := program.resources.Definitions()
	ingress := definitions[slices.IndexFunc(definitions, func(definition resource.Definition) bool { return resourceOwnsIngress(definition, definition.BringUp) })]
	loaded.Context.YardKind = domain.YardVM
	loaded.Environment["ENVIRONMENT_PROFILES"] = ingress.Profile
	_, err = program.prepareResourceIngress(context.Background(), loaded, ingress, ingress.BringUp)
	refused("public ingress", err)
	if len(host.Events) != 0 {
		t.Errorf("the host changed: %v", host.Events)
	}
}
