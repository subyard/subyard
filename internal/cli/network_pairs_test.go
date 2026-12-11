package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestNetworkLinkPortSavesADirectedPair(t *testing.T) {
	for _, test := range []struct {
		args []string
		code int
	}{
		{[]string{"link", "default", "beta", "--port", "tcp/22"}, 0},
		{[]string{"link", "default", "beta", "--port", "22"}, 2},
		{[]string{"link", "default", "beta", "--port"}, 2},
		{[]string{"status", "--port", "tcp/22"}, 2},
		{[]string{"link", "default", "beta", "--port", "tcp/22", "--port", "udp/53"}, 2},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			fixture := newFixture(t)
			fixture.Write("state/yards/beta.env", "SSH_PORT=2233\n")
			const manifestPath = "config/commands.registry"
			fixture.Write(manifestPath, fixture.Read(manifestPath)+"network||@network||local|mutate|dynamic|public|lifecycle|simple|network <command>|network|--json --yes --port --help|status link unlink isolation reconcile\n")
			p, _ := yardnetwork.Decode(nil)
			host := &networkCLIHost{policy: p, allowWrites: true}
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{Arguments: append([]string{"network"}, test.args...), Stdout: &stdout, Stderr: &stderr,
				Incus: &testkit.Incus{}, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}})
			if code := program.Run(context.Background()); code != test.code {
				t.Fatalf("exit=%d, want %d; stderr=%s", code, test.code, stderr.String())
			}
			if test.code != 0 {
				if host.writes != 0 || !strings.Contains(stderr.String(), "port") {
					t.Fatalf("refused arguments wrote the policy or did not name the port: %s", stderr.String())
				}
				return
			}
			want := []yardnetwork.Pair{{From: "default", To: "beta", Protocol: "tcp", Port: 22}}
			if !reflect.DeepEqual(host.policy.Pairs, want) || len(host.policy.Links) != 0 {
				t.Fatalf("pair not saved: %+v", host.policy)
			}
		})
	}
}

func TestDeclaredPairsResolveTheServiceYardsOfThisOwner(t *testing.T) {
	fixture := newFixture(t)
	program := fixture.New(Options{Incus: &testkit.Incus{}})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(loaded.Context.Paths.ConfigDir, "profiles", "peer-client")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(profile, "profile.conf"), []byte("YARD_PEERS=\"tcp/22@service:pool udp/53@service:absent\"\n"), 0o644)
	home, _, owner, err := program.servicePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	registry := ownerservice.Registry{Root: filepath.Join(home, "services")}
	for pool, record := range map[string][2]string{"main": {owner, "broker"}, "self": {owner, "default"}, "foreign": {"other-owner", "elsewhere"}} {
		generation, err := ownerservice.NewGeneration()
		if err != nil {
			t.Fatal(err)
		}
		if err := registry.Save(ownerservice.Registration{Public: ownerservice.Public{SchemaVersion: ownerservice.SchemaVersion,
			Owner: record[0], Service: "pool", Pool: pool, Yard: record[1], Project: "subyard-" + record[1], Instance: "yard-" + record[1],
			UUID: "uuid-" + pool, Generation: generation}, Ownership: strings.Repeat("a", 64)}); err != nil {
			t.Fatal(err)
		}
	}
	loaded.Environment["ENVIRONMENT_PROFILES"] = "peer-client"
	pairs, err := program.declaredPairs("default", loaded)
	if err != nil {
		t.Fatal(err)
	}
	want := []yardnetwork.Pair{{From: "default", To: "broker", Protocol: "tcp", Port: 22, Profile: "peer-client"}}
	if !reflect.DeepEqual(pairs, want) {
		t.Fatalf("pairs=%+v, want %+v", pairs, want)
	}
	loaded.Environment["ENVIRONMENT_PROFILES"] = ""
	if pairs, err = program.declaredPairs("default", loaded); err != nil || pairs != nil {
		t.Fatalf("a yard without the profile declared %+v, %v", pairs, err)
	}
}

func TestInitNetworkPolicyStepNamesPairTargetsItRestarts(t *testing.T) {
	added := []yardnetwork.Pair{{From: "client", To: "broker", Protocol: "tcp", Port: 22, Profile: "pool-client"}}
	removed := []yardnetwork.Pair{{From: "client", To: "old", Protocol: "tcp", Port: 23, Profile: "gone"}}
	text := networkPairConsequence("", [2][]yardnetwork.Pair{added, removed}, 0)
	for _, want := range []string{
		"save network pair client -> broker tcp/22 declared by profile pool-client",
		"remove network pair client -> old tcp/23 declared by profile gone",
		"restarts target yards broker, old",
		"sessions other yards hold through them",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("consequence %q lacks %q", text, want)
		}
	}
	if networkPairConsequence("x", [2][]yardnetwork.Pair{}, 0) != "x" {
		t.Fatal("no pairs added consequence text")
	}
}
