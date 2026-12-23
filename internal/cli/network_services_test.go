package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestDeclaredServicesComeFromTheYardsProfiles(t *testing.T) {
	fixture := newFixture(t)
	program := fixture.New(Options{Incus: &testkit.Incus{}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(loaded.Context.Paths.ConfigDir, "profiles", "db-client")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(profile, "profile.conf"), []byte("YARD_EGRESS_SERVICES=\"tcp/5432@gateway udp/514@192.168.1.10\"\n"), 0o644)
	loaded.Environment["ENVIRONMENT_PROFILES"] = "db-client"
	services, err := program.declaredServices("default", loaded)
	want := []yardnetwork.HostService{
		{From: "default", Protocol: "tcp", Port: 5432, Destination: "gateway", Profile: "db-client"},
		{From: "default", Protocol: "udp", Port: 514, Destination: "192.168.1.10/32", Profile: "db-client"},
	}
	if err != nil || !reflect.DeepEqual(services, want) {
		t.Fatalf("services=%+v, %v", services, err)
	}
	loaded.Environment["ENVIRONMENT_PROFILES"] = ""
	if services, err = program.declaredServices("default", loaded); err != nil || services != nil {
		t.Fatalf("a yard without the profile declared %+v, %v", services, err)
	}
}

func TestInitNetworkPolicyStepNamesSavedServices(t *testing.T) {
	added := []yardnetwork.HostService{{From: "client", Protocol: "tcp", Port: 5432, Destination: "gateway", Profile: "db"}}
	removed := []yardnetwork.HostService{{From: "client", Protocol: "udp", Port: 514, Destination: "192.168.1.10/32", Profile: "syslog"}}
	text := networkServiceConsequence("", [2][]yardnetwork.HostService{added, removed})
	for _, want := range []string{
		"save network service client -> gateway tcp/5432 declared by profile db",
		"remove network service client -> 192.168.1.10/32 udp/514 declared by profile syslog",
		"without restarting yards",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("consequence %q lacks %q", text, want)
		}
	}
	if networkServiceConsequence("x", [2][]yardnetwork.HostService{}) != "x" {
		t.Fatal("no services added consequence text")
	}
}

// The network-policy step names pairs and services within the step limit.
func TestInitNetworkPolicyStepStaysWithinTheStepLimit(t *testing.T) {
	var services []yardnetwork.HostService
	var pairs []yardnetwork.Pair
	for port := 5100; port <= 5105; port++ {
		services = append(services, yardnetwork.HostService{From: "client", Protocol: "tcp", Port: port, Destination: "gateway", Profile: "db"})
	}
	// Distinct targets too many to name.
	for index := range 10 {
		pairs = append(pairs, yardnetwork.Pair{From: "client", To: fmt.Sprintf("destination-service-%02d", index), Protocol: "tcp", Port: 5100, Profile: "pool-client"})
	}
	for _, withPairs := range []bool{false, true} {
		var declared [2][]yardnetwork.Pair
		if withPairs {
			declared[0] = pairs
		}
		consequence := networkPolicyConsequence("Reconcile same-host yard network policy (may restart affected running yards when isolation is enabled)",
			declared, [2][]yardnetwork.HostService{services})
		step := domain.OperationStep{ID: "network-policy", Target: "yard client", Observed: "differs", Desired: "network policy",
			Decision: domain.StepApply, Verify: "converged", Consequence: consequence}
		if err := domain.ValidateOperationSteps([]domain.OperationStep{step}); err != nil || !strings.Contains(consequence, "as root") ||
			withPairs && !strings.Contains(consequence, "restarts ") {
			t.Fatalf("pairs=%t: %q: %v", withPairs, consequence, err)
		}
	}
}

func TestSecurityAuditsTheYardNetworkPolicy(t *testing.T) {
	fixture := newFixture(t)
	p, _ := yardnetwork.Decode(nil)
	host := &networkCLIHost{policy: p, ready: true}
	program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	failures, warnings := program.networkAudit(loaded).Findings(context.Background(), nil)
	if len(failures) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "isolation is off") {
		t.Fatalf("isolation off: failures=%q warnings=%q", failures, warnings)
	}
	// An interrupted disable is off but not converged.
	host.policy.AppliedIsolation = true
	failures, warnings = program.networkAudit(loaded).Findings(context.Background(), nil)
	if len(failures) != 1 || !strings.Contains(failures[0], "not converged") || len(warnings) != 0 {
		t.Fatalf("interrupted disable: failures=%q warnings=%q", failures, warnings)
	}
	host.policy.AppliedIsolation = false
	host.policy.Isolation = true
	host.policy.Services = []yardnetwork.HostService{{From: "default", Protocol: "tcp", Port: 5432, Destination: "gateway", Profile: "db"}}
	failures, warnings = program.networkAudit(loaded).Findings(context.Background(), nil)
	// The selected profiles no longer declare the saved service: as in yard
	// network status, the audit names the unsaved declaration.
	if len(failures) != 1 || !strings.Contains(failures[0], "not converged") || !strings.Contains(failures[0], yardnetwork.ErrServicesNotSaved.Error()) ||
		len(warnings) != 1 || !strings.Contains(warnings[0], "allows this yard to reach tcp/5432 at gateway (profile db)") {
		t.Fatalf("isolation on: failures=%q warnings=%q", failures, warnings)
	}
}

// bridgeHost reports the isolated bridge also when no yard is inspected, as
// the host firewall commands need.
type bridgeHost struct{ *networkCLIHost }

func (h bridgeHost) InspectNetwork(ctx context.Context, yards []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	snapshot, err := h.networkCLIHost.InspectNetwork(ctx, yards)
	snapshot.Networks = map[string]yardnetwork.Network{"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}}
	return snapshot, err
}

// The audit names only the UFW command of the audited yard's gateway service.
func TestSecurityNamesOnlyThisYardsHostFirewallCommand(t *testing.T) {
	fixture := newFixture(t)
	p, _ := yardnetwork.Decode(nil)
	p.Isolation, p.AppliedIsolation = true, true
	other := yardnetwork.Yard{Name: "other", Project: "subyard-other", Instance: "yard-other", Network: "incusbr0"}
	host := bridgeHost{&networkCLIHost{policy: p, ready: true}}
	program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{},
		HostFirewallActive: func() bool { return true }}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	yard := networkYard(loaded.Context)
	yard.Network = "incusbr0"
	host.policy.Bindings = []yardnetwork.Binding{{Yard: yard, IPv4: "10.80.0.10"}, {Yard: other, IPv4: "10.80.0.20"}}
	host.policy.Services = []yardnetwork.HostService{{From: "other", Protocol: "tcp", Port: 5432, Destination: "gateway", Profile: "db"}}
	_, warnings := program.networkAudit(loaded).Findings(context.Background(), nil)
	if slices.ContainsFunc(warnings, func(warning string) bool { return strings.Contains(warning, "ufw allow") }) {
		t.Fatalf("the audit named another yard's UFW command: %q", warnings)
	}
	host.policy.Services = append(host.policy.Services, yardnetwork.HostService{From: yard.Name, Protocol: "tcp", Port: 5433, Destination: "gateway", Profile: "db"})
	_, warnings = program.networkAudit(loaded).Findings(context.Background(), nil)
	rules := slices.DeleteFunc(slices.Clone(warnings), func(warning string) bool { return !strings.Contains(warning, "ufw allow") })
	if len(rules) != 1 || !strings.Contains(rules[0], "from 10.80.0.10 to 10.80.0.1 port 5433") {
		t.Fatalf("UFW commands = %q", rules)
	}
}

type unreadablePolicyHost struct{ *networkCLIHost }

func (unreadablePolicyHost) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return yardnetwork.StoredPolicy{}, errors.New("decode user.subyard.network_services")
}

func TestSecurityFailsOnAnUnreadableNetworkPolicy(t *testing.T) {
	fixture := newFixture(t)
	p, _ := yardnetwork.Decode(nil)
	host := unreadablePolicyHost{&networkCLIHost{policy: p, ready: true}}
	program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	failures, _ := program.networkAudit(loaded).Findings(context.Background(), nil)
	if len(failures) != 1 || !strings.Contains(failures[0], "could not be read") {
		t.Fatalf("failures = %q", failures)
	}
}

// yard security runs the network audit when Incus answers, even without the
// yard's project, and reports its failure in quiet mode.
func TestSecurityCommandReportsANetworkFailure(t *testing.T) {
	fixture := newFixture(t)
	p, _ := yardnetwork.Decode(nil)
	host := unreadablePolicyHost{&networkCLIHost{policy: p, ready: true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Incus: &testkit.Incus{},
		NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}, Stdout: &stdout, Stderr: &stderr})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	if code := program.runSecurity(context.Background(), loaded, []string{"--quiet"}); code != 1 || !strings.Contains(stderr.String(), "yard network policy could not be read") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

// changedHostEgress reports applied rules whose host networks changed since.
type changedHostEgress struct{ markerEgress }

func (changedHostEgress) ConnectedPrefixes(string) ([]netip.Prefix, error) {
	return []netip.Prefix{netip.MustParsePrefix("44.31.7.0/24")}, nil
}

// Host egress rules that miss the saved policy fail the audit; a change of
// the host's own networks only warns.
func TestSecurityGradesHostEgress(t *testing.T) {
	for _, test := range []struct {
		name    string
		marker  string
		changed bool
		fail    string
		warn    string
	}{
		{name: "missing", fail: "host egress rules: "},
		{name: "stale", marker: "stale", fail: "host egress rules: "},
		{name: "host networks changed", marker: "applied", changed: true, warn: yardnetwork.ErrEgressHostNetworksChanged.Error()},
		{name: "applied", marker: "applied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t)
			p, _ := yardnetwork.Decode(nil)
			p.Isolation, p.AppliedIsolation = true, true
			host := bridgeHost{&networkCLIHost{policy: p, ready: true}}
			marker := filepath.Join(fixture.ConfigHome, "egress")
			if test.marker != "" {
				fixture.Write(marker, test.marker+"\n")
			}
			var egress yardnetwork.EgressHost = markerEgress{marker: marker, bridge: "incusbr0"}
			if test.changed {
				egress = changedHostEgress{markerEgress{marker: marker, bridge: "incusbr0"}}
			}
			program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}, Egress: egress}})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			yard := networkYard(loaded.Context)
			yard.Network = "incusbr0"
			host.policy.Bindings = []yardnetwork.Binding{{Yard: yard, IPv4: "10.80.0.10"}}
			failures, warnings := program.networkAudit(loaded).Findings(context.Background(), nil)
			egressFailures := slices.DeleteFunc(slices.Clone(failures), func(failure string) bool { return !strings.HasPrefix(failure, "host egress rules: ") })
			if (test.fail == "") != (len(egressFailures) == 0) ||
				(test.warn != "") != slices.ContainsFunc(warnings, func(warning string) bool { return strings.Contains(warning, test.warn) && test.warn != "" }) {
				t.Fatalf("failures=%q warnings=%q", failures, warnings)
			}
		})
	}
}

// A failed live read is no contract failure: quiet output still names it.
func TestQuietSecurityNamesAFailedLiveRead(t *testing.T) {
	fixture := newFixture(t)
	p, _ := yardnetwork.Decode(nil)
	var stderr bytes.Buffer
	program := fixture.New(Options{Incus: &testkit.Incus{Err: errors.New(`Incus server is missing required API extension "projects"`)},
		NetworkPolicy: &yardnetwork.Service{Host: &networkCLIHost{policy: p, ready: true}, Lock: testNetworkPolicyLock{}}, Stderr: &stderr})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	if code := program.runSecurity(context.Background(), loaded, []string{"--quiet"}); code != 1 ||
		!strings.Contains(stderr.String(), "security: inspect live Incus policy") || !strings.Contains(stderr.String(), "missing required API extension") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
}

// The audit reads the saved policy once: the egress check and the status
// cannot see different revisions of a policy that a reconcile changes.
func TestSecurityReadsTheNetworkPolicyOnce(t *testing.T) {
	fixture := newFixture(t)
	p, _ := yardnetwork.Decode(nil)
	p.Isolation, p.AppliedIsolation = true, true
	host := bridgeHost{&networkCLIHost{policy: p, ready: true}}
	marker := filepath.Join(fixture.ConfigHome, "egress")
	fixture.Write(marker, "applied\n")
	program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{},
		Egress: markerEgress{marker: marker, bridge: "incusbr0"}}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	program.networkAudit(loaded).Findings(context.Background(), nil)
	if host.reads != 1 {
		t.Fatalf("the audit read the policy %d times", host.reads)
	}
}

// After an interrupted disable the saved services still apply: the audit
// names them and their UFW command beside the convergence failure.
func TestSecurityNamesServicesOfAnInterruptedDisable(t *testing.T) {
	fixture := newFixture(t)
	p, _ := yardnetwork.Decode(nil)
	p.Isolation, p.AppliedIsolation = false, true
	host := bridgeHost{&networkCLIHost{policy: p, ready: true}}
	program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{},
		HostFirewallActive: func() bool { return true }}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	yard := networkYard(loaded.Context)
	yard.Network = "incusbr0"
	host.policy.Bindings = []yardnetwork.Binding{{Yard: yard, IPv4: "10.80.0.10"}}
	host.policy.Services = []yardnetwork.HostService{{From: yard.Name, Protocol: "tcp", Port: 5432, Destination: "gateway", Profile: "db"}}
	failures, warnings := program.networkAudit(loaded).Findings(context.Background(), nil)
	if !slices.ContainsFunc(failures, func(failure string) bool { return strings.Contains(failure, "not converged") }) ||
		!slices.ContainsFunc(warnings, func(warning string) bool {
			return strings.Contains(warning, "allows this yard to reach tcp/5432 at gateway")
		}) ||
		!slices.ContainsFunc(warnings, func(warning string) bool { return strings.Contains(warning, "from 10.80.0.10 to 10.80.0.1 port 5432") }) ||
		slices.ContainsFunc(warnings, func(warning string) bool { return strings.Contains(warning, "isolation is off") }) {
		t.Fatalf("failures=%q warnings=%q", failures, warnings)
	}
}

// As yard network status, the audit fails on an unloadable registered yard and
// still reports what it can determine.
func TestSecurityFailsLikeNetworkStatusOnAnUnloadableYard(t *testing.T) {
	fixture := newFixture(t)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "broken", "config.env"), "not a setting\n")
	p, _ := yardnetwork.Decode(nil)
	host := &networkCLIHost{policy: p, ready: true}
	program := fixture.New(Options{Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	failures, warnings := program.networkAudit(loaded).Findings(context.Background(), nil)
	if len(failures) != 1 || !strings.Contains(failures[0], "yard broken could not be checked: yards/broken/config.env:1") ||
		len(warnings) != 1 || !strings.Contains(warnings[0], "isolation is off") || host.reads != 1 {
		t.Fatalf("failures=%q warnings=%q reads=%d", failures, warnings, host.reads)
	}
}
