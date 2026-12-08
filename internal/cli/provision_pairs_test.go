package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Provision of a profile that declares a pair saves it under isolation, as
// init does, and its confirmed plan names the target yard and its service.
func TestProvisionSavesTheDeclaredPairsOfItsProfiles(t *testing.T) {
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=provision-pairs", "ENVIRONMENT_PROFILES=peer-client"))
	fixture.Write("state/yards/broker.env", "SSH_PORT=2233\n")
	writeProvisionProfile(t, fixture.Root, "peer-client")
	writeCLIFile(t, filepath.Join(fixture.Root, "config", "profiles", "peer-client", "profile.conf"),
		"PROFILE_NAME=peer-client\nYARD_PEERS=\"tcp/22@service:pool\"\n", 0o600)
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	converged := testkit.AdapterStep{Result: domain.AdapterResult{Schema: 1, OperationID: "provision-pairs", Status: "ok"}, Stderr: "converged\n"}
	runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{converged, converged, converged, converged}}
	policy, _ := yardnetwork.Decode(nil)
	policy.Isolation, policy.AppliedIsolation = true, true
	host := &networkCLIHost{policy: policy, ready: true, allowWrites: true,
		instances: map[string]ports.InstanceInfo{"default": {Status: "Running"}, "broker": {Status: "Stopped"}}}
	program := fixture.New(Options{Incus: incus, AdapterRunner: runner,
		NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}, Guard: func(context.Context) error { return nil }}})
	home, _, owner, err := program.servicePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	generation, err := ownerservice.NewGeneration()
	if err != nil {
		t.Fatal(err)
	}
	if err := (ownerservice.Registry{Root: filepath.Join(home, "services")}).Save(ownerservice.Registration{Public: ownerservice.Public{
		SchemaVersion: ownerservice.SchemaVersion, Owner: owner, Service: "pool", Pool: "main", Yard: "broker",
		Project: "subyard-broker", Instance: "yard-broker", UUID: "uuid-main", Generation: generation}, Ownership: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := program.manifest.Lookup("provision")
	if !ok {
		t.Fatal("provision definition is missing")
	}
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{Loaded: loaded, Definition: definition})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if prepared.Plan.Assessment == nil || !prepared.Plan.Assessment.Changed {
		t.Fatalf("an unsaved declared pair left provision converged: %+v", prepared.Plan.Assessment)
	}
	consequences := strings.Join(prepared.Plan.Assessment.Consequences, "\n")
	if !strings.Contains(consequences, "save network pair default -> broker tcp/22 declared by profile peer-client") {
		t.Fatalf("plan does not name the pair: %s", consequences)
	}
	if !slices.ContainsFunc(prepared.Plan.Steps, func(step domain.OperationStep) bool { return step.ID == "provision.network-pairs" }) {
		t.Fatalf("plan lacks the pair step: %+v", prepared.Plan.Steps)
	}
	if host.writes != 0 {
		t.Fatal("assessment wrote the policy")
	}
	orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, loaded, nil, &definition)
	if _, err = prepared.Confirm(context.Background(), orchestrator, true); err != nil {
		t.Fatal(err)
	}
	if _, err = prepared.Execute(context.Background(), orchestrator, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := []yardnetwork.Pair{{From: "default", To: "broker", Protocol: "tcp", Port: 22, Profile: "peer-client"}}
	if !slices.Equal(host.policy.Pairs, want) || len(host.policy.Bindings) != 0 {
		t.Fatalf("provision saved %+v bindings %+v", host.policy.Pairs, host.policy.Bindings)
	}
}

// The restart of a running pair target names its service and the sessions
// that end there.
func TestProvisionPairConsequenceNamesTheRestartedService(t *testing.T) {
	pairs := &provisionPairs{services: map[string][]string{"broker": {"test-vms"}}}
	text := pairs.consequence(yardnetwork.PairPlan{
		Added:    []yardnetwork.Pair{{From: "client", To: "broker", Protocol: "tcp", Port: 22, Profile: "test-vms-client"}},
		Restarts: []string{"broker"},
	})
	for _, want := range []string{
		"save network pair client -> broker tcp/22 declared by profile test-vms-client",
		"restarts running yards broker (service test-vms)",
		"other clients' test-vms sessions end",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("consequence %q lacks %q", text, want)
		}
	}
	if pairs.consequence(yardnetwork.PairPlan{}) != "" {
		t.Fatal("no pairs produced a consequence")
	}
}
