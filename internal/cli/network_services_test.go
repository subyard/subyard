package cli

import (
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
