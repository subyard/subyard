package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/config"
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
		binding   = "yard beta could not be checked: its registration differs from its saved network binding, instance yard-beta in project subyard-beta on bridge incusbr0 (next: restore these settings)"
		drift     = "the network settings of yard alpha are not converged; repair the yards that could not be checked, then run yard network reconcile"
		loadBeta  = `load power context "beta": ` + twice
		loadGamma = `load power context "gamma": yards/gamma/config.env:1: SSH_PORT (local scalar settings): invalid port value; must be in range 1..65535`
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

			answer := networkStatusQuery(t, networkStatusHandler(t, fixture, options))
			var unread []string
			for _, yard := range answer.Unread {
				unread = append(unread, "yard "+yard.Yard+" could not be checked: "+yard.Reason)
			}
			convergence := map[string]string{"true": "converged", "false": "drifted", "unknown": "unknown"}[converged]
			if answer.Convergence != convergence || !slices.Equal(unread, test.broken) || test.drifted != (answer.Diagnostic == drift) || !test.drifted && answer.Diagnostic != "" {
				t.Errorf("network.status = %+v, want %s without %q", answer, convergence, test.broken)
			}

			run = fixture.Run(options, "security", "--quiet")
			stderr = ""
			for _, broken := range test.broken {
				stderr += "  [fail] network policy: " + broken + "\n"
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
	ingress := definitions[slices.IndexFunc(definitions, func(definition resource.Definition) bool {
		return resources.OwnsIngress(definition, definition.BringUp)
	})]
	loaded.Context.YardKind = domain.YardVM
	loaded.Environment["ENVIRONMENT_PROFILES"] = ingress.Profile
	_, err = program.resourceService().PrepareIngress(context.Background(), loaded, ingress, ingress.BringUp)
	refused("public ingress", err)
	if len(host.Events) != 0 {
		t.Errorf("the host changed: %v", host.Events)
	}
}

// A yard whose registration is a link or no regular file is registered but not
// read: reports name it, and a change that could close its ingress or take its
// port refuses. A directory without settings registers nothing.
func TestUnreadRegistrationsAreNotAbsent(t *testing.T) {
	const file, directory = "yards/beta/config.env (local yard settings): must be a regular file", "yards/beta (local yard directory): must be a real directory"
	link := func(target, path string) error { return errors.Join(os.Rename(path, target), os.Symlink(target, path)) }
	for _, test := range []struct {
		name string
		// replace changes beta's settings file, or its directory.
		replace func(settings, moved string) error
		reason  string
	}{
		{"linked file", func(settings, moved string) error { return link(moved, settings) }, file},
		{"dangling link", func(settings, moved string) error { return errors.Join(link(moved, settings), os.Remove(moved)) }, file},
		{"directory in place of the file", func(settings, moved string) error {
			return errors.Join(os.Rename(settings, moved), os.Mkdir(settings, 0o700))
		}, file},
		{"linked directory", func(settings, moved string) error { return link(moved, filepath.Dir(settings)) }, directory},
		{"directory linked to a file", func(settings, moved string) error {
			return errors.Join(os.Rename(filepath.Dir(settings), moved), os.Symlink(filepath.Join(moved, "config.env"), filepath.Dir(settings)))
		}, directory},
		{"directory without settings", func(settings, moved string) error { return os.Rename(settings, moved) }, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, host, options := brokenYardsFixture(t)
			settings := filepath.Join(fixture.ConfigHome, "yards", "beta", "config.env")
			if err := test.replace(settings, filepath.Join(fixture.ConfigHome, "moved")); err != nil {
				t.Fatal(err)
			}
			selected, status := fixture.Run(options, "-Y", "beta", "network", "status"), fixture.Run(options, "network", "status")
			if test.reason == "" {
				if !strings.Contains(selected.Stderr, "unknown yard") || status.Code != 0 || !strings.Contains(status.Stdout, "converged=true") {
					t.Errorf("selected: %s\nstatus: exit=%d %s", selected.Stderr, status.Code, status.Stdout)
				}
				return
			}
			if selected.Code != 2 || !strings.Contains(selected.Stderr, test.reason) {
				t.Errorf("selected: exit=%d %s", selected.Code, selected.Stderr)
			}
			if status.Code != 1 || !strings.Contains(status.Stdout, "converged=unknown") || !strings.Contains(status.Stdout, "yard beta could not be checked: "+test.reason) ||
				!strings.Contains(status.Stdout, "(next: correct the named configuration source, then run config validate)") {
				t.Errorf("status: exit=%d %s", status.Code, status.Stdout)
			}
			for _, args := range []string{"network link default alpha --yes", "network reconcile --yes", "-Y beta init --yes", "-Y fresh init --yes", "teardown --full --yes"} {
				if run := fixture.Run(options, strings.Fields(args)...); run.Code == 0 || !strings.Contains(run.Stderr, ": must be a re") {
					t.Errorf("%s: exit=%d stderr=%q", args, run.Code, run.Stderr)
				}
			}
			program := fixture.New(options)
			loaded, err := program.loadContext("alpha")
			if err != nil {
				t.Fatal(err)
			}
			if ports, err := program.setup().ResourceReservedPorts(loaded, resource.Definition{Proxy: &resource.ProxyContract{}}); err == nil {
				t.Errorf("the ports of beta are missing from %v", ports)
			}
			if len(host.Events) != 0 {
				t.Errorf("the host changed: %v", host.Events)
			}
		})
	}
}

// A bad identity record leaves out only the yards it concerns, whether the
// policy names yards by stable ID or by name; a change still needs every record.
func TestNetworkReportsLeaveOutYardsWithoutAUsableStableID(t *testing.T) {
	ids := map[string]string{"default": "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a01", "alpha": "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a02",
		"beta": "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a03", "gamma": "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a04"}
	record := func(fixture *cliFixture, name, id string) {
		fixture.Write(config.YardIdentityPath(fixture.ConfigHome, name), `{"schema":1,"id":"`+id+`"}`+"\n")
	}
	const (
		garbage = "could not be checked: yards/beta/identity.json (local yard identity record): invalid record (next: "
		shared  = "yards beta, gamma could not be checked: another yard records the same stable yard ID (next: run yard migrate to give each its own)"
	)
	for _, test := range []struct {
		name    string
		prepare func(*cliFixture)
		drifted bool
		broken  []string
		refused string
	}{
		{name: "none"},
		{name: "garbage", prepare: func(fixture *cliFixture) { record(fixture, "beta", "beta") }, broken: []string{"yard beta " + garbage}, refused: "invalid record"},
		{name: "shared beside a drifted yard", prepare: func(fixture *cliFixture) { record(fixture, "gamma", ids["beta"]) }, drifted: true,
			broken: []string{shared}, refused: "yards beta and gamma share one stable yard ID"},
		{name: "two shared IDs", prepare: func(fixture *cliFixture) {
			record(fixture, "gamma", ids["beta"])
			record(fixture, "alpha", ids["default"])
		}, broken: []string{strings.Replace(shared, "beta, gamma", "default, alpha", 1), shared}, refused: "share one stable yard ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, host, options := brokenYardsFixture(t)
			for name, id := range ids {
				record(fixture, name, id)
			}
			if run := fixture.Run(options, "network", "link", "alpha", "beta", "--yes"); run.Code != 0 {
				t.Fatalf("link: %s", run.Stderr)
			}
			host.Events = nil
			if test.prepare != nil {
				test.prepare(fixture)
			}
			if test.drifted {
				host.Snapshot.Yards[1].ProjectConfig["restricted.networks.access"] = "foreign"
			}
			converged, code, drift := "converged=true", 0, 0
			if len(test.broken) != 0 {
				converged, code = "converged=unknown", 1
			}
			if test.drifted {
				converged, drift = "converged=false", 1
			}
			for _, keyed := range []string{"name", "ID"} {
				if keyed == "ID" {
					policy := host.Stored.Policy
					policy.Schema, policy.Links = yardnetwork.SchemaIDKeyed, []yardnetwork.Link{{A: ids["alpha"], B: ids["beta"]}}
					policy.Bindings = slices.Clone(policy.Bindings)
					for index := range policy.Bindings {
						policy.Bindings[index].Yard.Name = ids[policy.Bindings[index].Yard.Name]
					}
					host.Stored.Policy = policy
				}
				status, audit := fixture.Run(options, "network", "status"), fixture.Run(options, "security", "--quiet")
				if status.Code != code || audit.Code != code || !strings.Contains(status.Stdout, converged) {
					t.Errorf("policy keyed by %s: status exit=%d %s, security exit=%d", keyed, status.Code, status.Stdout, audit.Code)
				}
				for _, output := range []string{status.Stdout, audit.Stderr} {
					if strings.Count(output, "could not be checked:") != len(test.broken) ||
						slices.ContainsFunc(test.broken, func(broken string) bool { return strings.Count(output, broken) != 1 }) ||
						strings.Count(output, "the network settings of yard alpha are not converged") != drift {
						t.Errorf("policy keyed by %s: report = %s", keyed, output)
					}
				}
			}
			if test.refused == "" {
				return
			}
			for _, change := range []string{"link default alpha", "isolation off", "reconcile"} {
				run := fixture.Run(options, append([]string{"network"}, strings.Fields(change+" --yes")...)...)
				if run.Code == 0 || !strings.Contains(run.Stderr, test.refused) {
					t.Errorf("%s: exit=%d stderr=%q", change, run.Code, run.Stderr)
				}
			}
			if len(host.Events) != 0 {
				t.Errorf("the host changed: %v", host.Events)
			}
		})
	}
}

// Causes that read alike without their details stay apart, and a fixed reason
// is shown.
func TestNetworkReportsKeepDifferentCausesApart(t *testing.T) {
	fixture, _, options := brokenYardsFixture(t)
	fixture.Write(config.YardResetMarkerPath(fixture.ConfigHome, "beta"), "foreign\n")
	run := fixture.Run(options, "network", "status")
	if run.Code != 1 || !strings.Contains(run.Stdout, "yard beta could not be checked: yard reset ownership marker is malformed or has unsafe permissions") {
		t.Errorf("exit=%d stdout=%q", run.Code, run.Stdout)
	}
	first, second := unreadYard(fixture.ConfigHome, "beta", errors.New("secret one")), unreadYard(fixture.ConfigHome, "gamma", errors.New("secret two"))
	refusals := yardnetwork.UnreadRefusals([]yardnetwork.UnreadYard{first, second}, yardnetwork.NotChecked)
	if len(refusals) != 2 || strings.Contains(errors.Join(refusals...).Error(), "secret") {
		t.Errorf("refusals = %v", refusals)
	}
}

// An unreadable list of registrations is refused beside the yards that do not load.
func TestUnlistedRegistrationsAreRefusedBesideUnreadableYards(t *testing.T) {
	fixture, _, options := brokenYardsFixture(t)
	program := fixture.New(options)
	loaded, err := program.loadContext("alpha")
	if err != nil {
		t.Fatal(err)
	}
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "gamma", "config.env"), "SSH_PORT=none\n")
	fixture.Write(filepath.Join(fixture.ConfigHome, config.GitSettingsRelativePath, "yards"), "")
	_, listErr := config.LocalBatchYardNames(fixture.ConfigHome)
	_, changeErr := program.powerYardContextsLocked(loaded, false)
	_, _, reportErr := program.reportYardContexts(loaded)
	for _, err := range []error{changeErr, reportErr} {
		if listErr == nil || err == nil || !strings.Contains(err.Error(), listErr.Error()) || !strings.Contains(err.Error(), "yards/gamma/config.env:1") {
			t.Errorf("refusal = %v, want %v too", err, listErr)
		}
	}
}
