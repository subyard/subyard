package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
	text := networkServiceConsequence([2][]yardnetwork.HostService{added, removed})
	for _, want := range []string{
		"save network service client -> gateway tcp/5432 declared by profile db",
		"remove network service client -> 192.168.1.10/32 udp/514 declared by profile syslog",
		"without restarting yards",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("consequence %q lacks %q", text, want)
		}
	}
	if networkServiceConsequence([2][]yardnetwork.HostService{}) != "" {
		t.Fatal("no services added consequence text")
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
	failures, warnings := program.networkSecurityFindings(context.Background(), loaded)
	if len(failures) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "isolation is off") {
		t.Fatalf("isolation off: failures=%q warnings=%q", failures, warnings)
	}
	// An interrupted disable is off but not converged.
	host.policy.AppliedIsolation = true
	failures, warnings = program.networkSecurityFindings(context.Background(), loaded)
	if len(failures) != 1 || !strings.Contains(failures[0], "not converged") || len(warnings) != 0 {
		t.Fatalf("interrupted disable: failures=%q warnings=%q", failures, warnings)
	}
	host.policy.AppliedIsolation = false
	host.policy.Isolation = true
	host.policy.Services = []yardnetwork.HostService{{From: "default", Protocol: "tcp", Port: 5432, Destination: "gateway", Profile: "db"}}
	failures, warnings = program.networkSecurityFindings(context.Background(), loaded)
	if len(failures) != 1 || !strings.Contains(failures[0], "not converged") ||
		len(warnings) != 1 || !strings.Contains(warnings[0], "tcp/5432 at gateway is open to this yard (profile db)") {
		t.Fatalf("isolation on: failures=%q warnings=%q", failures, warnings)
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
	failures, _ := program.networkSecurityFindings(context.Background(), loaded)
	if len(failures) != 1 || !strings.Contains(failures[0], "could not be read") {
		t.Fatalf("failures = %q", failures)
	}
}
