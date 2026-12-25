package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/crypto/ssh"
)

func hostAddSSHFixture(t *testing.T, inventory any, capabilities ...string) (string, ownerinventory.SSHHostTrust) {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := ownerinventory.NewSSHHostTrust(
		"owner-alias " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))),
	)
	if err != nil {
		t.Fatal(err)
	}
	var framed bytes.Buffer
	codec := rpc.NewCodec(bytes.NewReader(nil), &framed)
	for _, response := range []rpc.Response{
		{Version: rpc.ProtocolVersion, Type: "response", ID: "negotiate",
			Result: map[string]any{"capabilities": append([]string{ownerinventory.Capability}, capabilities...)}},
		{Version: rpc.ProtocolVersion, Type: "response", ID: "inventory", Result: inventory},
	} {
		if err := codec.Write(response); err != nil {
			t.Fatal(err)
		}
	}
	bin := testkit.TempDir(t)
	responsePath := filepath.Join(bin, "response")
	testkit.WriteFile(t, responsePath, framed.Bytes(), 0o600)
	program := filepath.Join(bin, "ssh")
	script := strings.ReplaceAll(`#!/bin/sh
if [ "${1-}" = -G ]; then
  printf 'hostname owner-alias\nport 22\nuserknownhostsfile %s\n' '__KNOWN_HOSTS__'
  exit 0
fi
assessment=0
known_hosts=
previous=
for argument do
  if [ "$previous" = -o ]; then
    case "$argument" in
      PreferredAuthentications=none) assessment=1 ;;
      UserKnownHostsFile=*) known_hosts=${argument#*=} ;;
    esac
  fi
  previous=$argument
done
if [ "$assessment" = 1 ]; then
  printf '%s\n' "$SSH_ASSESS_LINE" > "$known_hosts"
  chmod 600 "$known_hosts"
  exit 255
fi
cat "$SSH_RPC_RESPONSE"
`, "__KNOWN_HOSTS__", filepath.Join(bin, "known_hosts"))
	testkit.WriteFile(t, program, []byte(script), 0o700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("SSH_ASSESS_LINE", trust.KnownHostsLine)
	t.Setenv("SSH_RPC_RESPONSE", responsePath)
	return bin, trust
}

func writeHostRPCFixture(t *testing.T, path string, inventory any, capabilities ...string) {
	t.Helper()
	var framed bytes.Buffer
	codec := rpc.NewCodec(bytes.NewReader(nil), &framed)
	for _, response := range []rpc.Response{
		{Version: rpc.ProtocolVersion, Type: "response", ID: "negotiate", Result: map[string]any{"capabilities": append([]string{ownerinventory.Capability}, capabilities...)}},
		{Version: rpc.ProtocolVersion, Type: "response", ID: "inventory", Result: inventory},
	} {
		if err := codec.Write(response); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, path, framed.Bytes(), 0o600)
}

func TestHostAddPinsFingerprintAndRegistersInitialSnapshotTogether(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	inventory := inventoryResult("remote-owner", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, inventory)
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "add", "owner-alias"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("host add failed: code=%d stderr=%s", code, stderr.String())
	}
	if len(prompt.Requests) != 1 || !strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"), trust.Fingerprint) ||
		!strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"), "remote-owner") ||
		!strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"), "leave the owner host and all runtime resources unchanged") {
		t.Fatalf("host add omitted exact trust/identity plan: %#v", prompt.Requests)
	}
	dataRoot := filepath.Join(home, ".subyard", "owner-inventory")
	records, err := (ownerinventory.Connections{Root: dataRoot}).List()
	if err != nil || len(records) != 1 || records[0].Trust == nil ||
		records[0].Trust.Fingerprint != trust.Fingerprint {
		t.Fatalf("registered connection = %#v, %v", records, err)
	}
	snapshot, err := (ownerinventory.Cache{Root: dataRoot}).Read("remote-owner")
	if err != nil || snapshot.FetchedAt.IsZero() ||
		time.Since(snapshot.FetchedAt) > time.Minute {
		t.Fatalf("initial snapshot = %#v, %v", snapshot, err)
	}
}

// An owner that serves readiness registers: readiness stays out of the
// recorded snapshot, and verification compares what was stored.
func TestHostAddFromAnOwnerServingReadinessVerifies(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	inventory := inventoryResult("remote-owner", "default", "").Inventory
	inventory.Yards[0].Readiness = &domain.OwnerYardReadiness{Freshness: domain.ReadinessAbsent}
	hostAddSSHFixture(t, inventory, rpc.CapabilityYardReadinessV1)
	var stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "add", "owner-alias"}, Stderr: &stderr, Prompt: &testkit.Prompt{Answers: []bool{true}}})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("host add failed: code=%d stderr=%s", code, stderr.String())
	}
	snapshot, err := (ownerinventory.Cache{Root: filepath.Join(fixture.Home, ".subyard", "owner-inventory")}).Read("remote-owner")
	if err != nil || len(snapshot.Inventory.Yards) != 1 || snapshot.Inventory.Yards[0].Readiness != nil {
		t.Fatalf("recorded snapshot = %#v, %v", snapshot, err)
	}
}

func TestHostAddUpgradesLegacyDiscoveryToManagedTrust(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	inventory := inventoryResult("remote-owner", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, inventory)
	dataRoot := filepath.Join(home, ".subyard", "owner-inventory")
	store := ownerinventory.Connections{Root: dataRoot}
	if err := store.RegisterLegacy(ownerinventory.Connection{
		HostID: "remote-owner", Destination: "owner-alias",
	}, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: inventory}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "add", "owner-alias", "--yes"}, Stdout: &stdout, Stderr: &stderr})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("legacy upgrade failed: code=%d stderr=%s", code, stderr.String())
	}
	records, err := store.List()
	if err != nil || len(records) != 1 || records[0].Trust == nil ||
		records[0].Trust.Fingerprint != trust.Fingerprint {
		t.Fatalf("legacy upgrade = %#v, %v", records, err)
	}
}

func TestHostAddEOFDoesNotMutateState(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	hostAddSSHFixture(t, inventoryResult("remote-owner", "default", "").Inventory)
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "add", "owner-alias"}, Stdin: bytes.NewReader(nil), Stdout: &stdout, Stderr: &stderr})
	if code := program.Run(context.Background()); code != 1 {
		t.Fatalf("EOF registration returned %d: %s", code, stderr.String())
	}
	records, err := (ownerinventory.Connections{Root: filepath.Join(home, ".subyard", "owner-inventory")}).List()
	if err != nil || len(records) != 0 {
		t.Fatalf("EOF registration mutated state: %#v, %v", records, err)
	}
}

func TestHostAddCollisionIsRejectedBeforePrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	inventory := inventoryResult("remote-owner", "default", "").Inventory
	hostAddSSHFixture(t, inventory)
	dataRoot := filepath.Join(home, ".subyard", "owner-inventory")
	if err := os.MkdirAll(filepath.Join(dataRoot, "routing", "remote-owner"), 0o700); err != nil {
		t.Fatal(err)
	}
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "add", "owner-alias"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 1 || len(prompt.Seen) != 0 {
		t.Fatalf("collision reached prompt: code=%d prompts=%#v stderr=%s", code, prompt.Seen, stderr.String())
	}
}

func TestHostRepairShowsKeyAndHostIDChangeBeforeApplying(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	dataRoot := filepath.Join(home, ".subyard", "owner-inventory")
	oldInventory := inventoryResult("owner-a", "default", "").Inventory
	_, oldTrust := hostAddSSHFixture(t, oldInventory)
	store := ownerinventory.Connections{Root: dataRoot}
	if err := store.Register(ownerinventory.Connection{
		HostID: "owner-a", Destination: "owner-alias", Trust: &oldTrust,
	}, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: oldInventory}); err != nil {
		t.Fatal(err)
	}
	newInventory := inventoryResult("owner-b", "default", "").Inventory
	_, newTrust := hostAddSSHFixture(t, newInventory)
	prompt := &testkit.Prompt{Answers: []bool{false}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "repair", "owner-a"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 1 {
		t.Fatalf("cancelled repair returned %d: %s", code, stderr.String())
	}
	if len(prompt.Requests) != 1 {
		t.Fatalf("repair confirmation requests: %#v", prompt.Requests)
	}
	consequences := strings.Join(prompt.Requests[0].Consequences, "\n")
	if !strings.Contains(consequences, "owner-a") || !strings.Contains(consequences, "owner-b") ||
		!strings.Contains(consequences, oldTrust.Fingerprint) || !strings.Contains(consequences, newTrust.Fingerprint) {
		t.Fatalf("repair omitted exact identity/key transition: %#v", prompt.Requests)
	}
	records, err := store.List()
	if err != nil || len(records) != 1 || records[0].HostID != "owner-a" ||
		records[0].Trust.Fingerprint != oldTrust.Fingerprint {
		t.Fatalf("cancelled repair mutated connection: %#v, %v", records, err)
	}

	prompt = &testkit.Prompt{Answers: []bool{true}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{Arguments: []string{"host", "repair", "owner-a"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("confirmed repair failed: code=%d stderr=%s", code, stderr.String())
	}
	records, err = store.List()
	if err != nil || len(records) != 1 || records[0].HostID != "owner-b" ||
		records[0].Trust.Fingerprint != newTrust.Fingerprint {
		t.Fatalf("confirmed repair did not migrate identity/trust: %#v, %v", records, err)
	}
}

func TestHostRemoveUsesAuthoritativeInventoryBeforePrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	empty := inventoryResult("owner-a", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, empty)
	dataRoot := filepath.Join(home, ".subyard", "owner-inventory")
	store := ownerinventory.Connections{Root: dataRoot}
	if err := store.Register(ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: empty}); err != nil {
		t.Fatal(err)
	}
	withProject := inventoryResult("owner-a", "default", "Demo").Inventory
	writeHostRPCFixture(t, os.Getenv("SSH_RPC_RESPONSE"), withProject)
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "remove", "owner-a"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 1 || len(prompt.Seen) != 0 {
		t.Fatalf("authoritative project reached removal prompt: code=%d prompts=%#v stderr=%s", code, prompt.Seen, stderr.String())
	}
	records, err := store.List()
	if err != nil || len(records) != 1 {
		t.Fatalf("rejected removal mutated registration: %#v, %v", records, err)
	}
}

func TestHostRemoveAllowsMissingCacheAfterAuthoritativeEmptyInventory(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	empty := inventoryResult("owner-a", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, empty)
	dataRoot := filepath.Join(home, ".subyard", "owner-inventory")
	store := ownerinventory.Connections{Root: dataRoot}
	if err := store.Register(ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: empty}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dataRoot, "owners", "owner-a.json")); err != nil {
		t.Fatal(err)
	}
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "remove", "owner-a"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("removal failed: code=%d stderr=%s", code, stderr.String())
	}
	if records, err := store.List(); err != nil || len(records) != 0 {
		t.Fatalf("registration remains: %#v, %v", records, err)
	}
}

func TestHostRemoveFindsUnmergedLegacyRouteByEndpointBeforePrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := fixture.Home
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	empty := inventoryResult("owner-a", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, empty)
	store := ownerinventory.Connections{Root: filepath.Join(home, ".subyard", "owner-inventory")}
	if err := store.Register(ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: empty}); err != nil {
		t.Fatal(err)
	}
	control := &remoteControlStub{records: []domain.RemoteRecord{{Spec: domain.RemoteSpec{LegacyAlias: "old-yard", OwnerEndpoint: "owner-alias"}}}}
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "remove", "owner-a"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt, RemoteControl: control})
	if code := program.Run(context.Background()); code != 1 || len(prompt.Seen) != 0 || !strings.Contains(stderr.String(), "yard remote remove old-yard") {
		t.Fatalf("unmerged legacy route was not rejected: code=%d prompts=%#v stderr=%s", code, prompt.Seen, stderr.String())
	}
}

func TestHostRenamePrintsExactPlanAndAppliesAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	configHome := fixture.ConfigHome
	fixture.Write(configsync.HostIDPath(configHome), "owner-a\n", 0o600)
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "rename", "owner-b"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("host rename failed: code=%d stderr=%s", code, stderr.String())
	}
	content, err := os.ReadFile(filepath.Join(configHome, "host-id"))
	if err != nil || string(content) != "owner-b\n" {
		t.Fatalf("renamed identity = %q err=%v", content, err)
	}
	if len(prompt.Requests) != 1 || !strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"), "owner-a") ||
		!strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"), "owner-b") {
		t.Fatalf("rename did not present exact identity transition: %#v", prompt.Requests)
	}
	if !strings.Contains(stdout.String(), "owner-a -> owner-b") {
		t.Fatalf("rename output omitted transition: %s", stdout.String())
	}
}

func TestHostRenameRefusalLeavesIdentityUntouched(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	configHome := fixture.ConfigHome
	fixture.Write(configsync.HostIDPath(configHome), "owner-a\n", 0o600)
	prompt := &testkit.Prompt{Answers: []bool{false}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"host", "rename", "owner-b"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 1 {
		t.Fatalf("refused host rename returned %d, stderr=%s", code, stderr.String())
	}
	content, err := os.ReadFile(filepath.Join(configHome, "host-id"))
	if err != nil || string(content) != "owner-a\n" {
		t.Fatalf("refused rename mutated identity = %q err=%v", content, err)
	}
}

func TestHostExactRPCPlanUsesNativeTransactionAndRejectsReplay(t *testing.T) {
	for _, verb := range []string{"add", "repair", "remove", "rename"} {
		t.Run(verb, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			home, configHome := fixture.Home, fixture.ConfigHome
			fixture.Write(configsync.HostIDPath(configHome), "local-owner\n", 0o600)
			store := ownerinventory.Connections{Root: filepath.Join(home, ".subyard", "owner-inventory")}
			inventory := inventoryResult("owner-a", "default", "").Inventory
			_, trust := hostAddSSHFixture(t, inventory)
			if verb == "repair" || verb == "remove" {
				if err := store.Register(ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: inventory}); err != nil {
					t.Fatal(err)
				}
			}
			target := "owner-a"
			if verb == "add" {
				target = "owner-alias"
			}
			if verb == "repair" {
				hostAddSSHFixture(t, inventoryResult("owner-b", "default", "").Inventory)
			}
			if verb == "rename" {
				target = "local-renamed"
			}
			var stdout bytes.Buffer
			program := fixture.New(Options{Stdout: &stdout, Stderr: io.Discard})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			handler := &rpcHandler{cli: program, loaded: loaded}
			defer handler.closePlans()
			params, _ := json.Marshal(map[string]any{"command": "host", "arguments": []string{verb, target}, "exact": true})
			value, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: "host-exact", Params: params}, nil)
			if err != nil {
				t.Fatal(err)
			}
			plan := value.(appoperation.ExactPlan)
			if plan.Plan.Assessment.Action != domain.ActionID("host."+verb) || len(plan.Plan.Steps) != 1 ||
				plan.Plan.Steps[0].Decision != domain.StepApply || plan.Plan.ConfirmationRequest.Default != domain.ConfirmationDefaultYes ||
				len(handler.plans["host-exact"].exactState) != 64 || plan.Plan.Confirmed {
				t.Fatalf("host plan omitted exact native state or concrete policy: %#v", plan)
			}
			if len(stdout.String()) != 0 {
				t.Fatalf("RPC preparation printed human output: %q", stdout.String())
			}
			before, err := store.ListReadOnly()
			if err != nil {
				t.Fatal(err)
			}
			if (verb == "add" || verb == "rename") && len(before) != 0 ||
				(verb == "repair" || verb == "remove") && (len(before) != 1 || before[0].HostID != "owner-a") {
				t.Fatalf("planning mutated registrations: %#v", before)
			}
			identity, err := os.ReadFile(configsync.HostIDPath(configHome))
			if err != nil || string(identity) != "local-owner\n" {
				t.Fatalf("planning mutated identity: %q, %v", identity, err)
			}
			params, _ = json.Marshal(map[string]any{"confirmed": true, "digest": plan.Digest})
			if _, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "host-exact", Params: params}, nil); err != nil {
				t.Fatal(err)
			}
			connections, err := store.List()
			if err != nil {
				t.Fatal(err)
			}
			switch verb {
			case "add":
				if len(connections) != 1 || connections[0].HostID != "owner-a" || connections[0].Trust.Fingerprint != trust.Fingerprint {
					t.Fatalf("add did not publish planned trust: %#v", connections)
				}
			case "repair":
				if len(connections) != 1 || connections[0].HostID != "owner-b" {
					t.Fatalf("repair did not migrate captured HostID: %#v", connections)
				}
			case "remove":
				if len(connections) != 0 {
					t.Fatalf("remove retained connection: %#v", connections)
				}
			case "rename":
				identity, err := os.ReadFile(configsync.HostIDPath(configHome))
				if err != nil || string(identity) != "local-renamed\n" {
					t.Fatalf("rename result: %q, %v", identity, err)
				}
			}
			_, err = handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "host-exact", Params: params}, nil)
			var fault *rpc.Error
			if !errors.As(err, &fault) || fault.Code != "plan_not_found" {
				t.Fatalf("host plan replay succeeded: %v", err)
			}
		})
	}
}

func TestHostExactRPCRejectsChangedManifest(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	configHome := fixture.ConfigHome
	fixture.Write(configsync.HostIDPath(configHome), "owner-a\n", 0o600)
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	defer handler.closePlans()
	value, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: "host-stale", Params: json.RawMessage(`{"command":"host","arguments":["rename","owner-b"],"exact":true}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan := value.(appoperation.ExactPlan)
	// A manifest published after assessment requires new consent, even with an
	// unchanged owner HostID and the same visible identity transition.
	manifest, err := json.Marshal(configsync.Manifest{SchemaVersion: 2, Generation: 1, HostID: "owner-a",
		SourceCommit: strings.Repeat("1", 40), SourceID: strings.Repeat("2", 64), SourceDigest: strings.Repeat("3", 64)})
	if err != nil {
		t.Fatal(err)
	}
	fixture.Write(configsync.ManifestPath(configHome), string(manifest), 0o600)
	params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": plan.Digest})
	_, err = handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "host-stale", Params: params}, nil)
	var fault *rpc.Error
	if !errors.As(err, &fault) || fault.Code != domain.PlanStaleCode {
		t.Fatalf("rename did not reject its changed machine-local baseline as stale: %v", err)
	}
	identity, err := os.ReadFile(configsync.HostIDPath(configHome))
	if err != nil || string(identity) != "owner-a\n" {
		t.Fatalf("stale plan mutated owner identity: %q, %v", identity, err)
	}
	current, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil || !bytes.Equal(current, manifest) {
		t.Fatalf("stale plan mutated manifest: %q, %v", current, err)
	}
}

func TestRegisteredHostRenameNoninteractiveConsent(t *testing.T) {
	testkit.UseHostTempDir(t)

	for _, explicit := range []bool{false, true} {
		for _, flag := range []string{"", "--yes", "-y"} {
			t.Run(fmt.Sprintf("recovery=%t/flag=%s", explicit, flag), func(t *testing.T) {
				fixture := newFixture(t, withCheckoutConfig())
				root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
				origin, source := configBareSourceRepository(t, "owner-a", "YARD_IMAGE=images:debian/13\n")
				runConfigSyncGit(t, source, "config", "user.name", "Subyard Test")
				runConfigSyncGit(t, source, "config", "user.email", "test@invalid")
				fixture.Write(configsync.HostIDPath(configHome), "owner-a\n")
				loaded := loadConfigCommandContext(t, root, environment, "default")
				plan, err := configsync.BuildPlan(configsync.Options{SourceRoot: source, ConfigHome: configHome, RepositoryRoot: root, OperatorHome: home, Environment: environmentMap(environment), FileSettings: config.SyncableFileMappings(loaded)})
				if err != nil {
					t.Fatal(err)
				}
				if err := configsync.Apply(plan); err != nil {
					t.Fatal(err)
				}
				if err := configsync.RegisterSourceOrigin(configHome, source, origin); err != nil {
					t.Fatal(err)
				}
				arguments := []string{"host", "rename", "owner-b"}
				if explicit {
					fixture.Write(configsync.HostIDPath(configHome), "owner-b\n")
					payload, err := os.ReadFile(configsync.ManifestPath(configHome))
					if err != nil {
						t.Fatal(err)
					}
					fixture.Write(configsync.ManifestPath(configHome), string(bytes.ReplaceAll(payload, []byte("owner-a"), []byte("owner-b"))))
					if err := os.Remove(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env")); err != nil {
						t.Fatal(err)
					}
					arguments = append(arguments, "--source-host-id", "owner-a")
				}
				if flag != "" {
					arguments = append(arguments, flag)
				}
				before := strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD"))
				oldTree := strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD:hosts/owner-a"))
				identity, err := os.ReadFile(configsync.HostIDPath(configHome))
				if err != nil {
					t.Fatal(err)
				}
				manifest, err := os.ReadFile(configsync.ManifestPath(configHome))
				if err != nil {
					t.Fatal(err)
				}
				var stdout, stderr bytes.Buffer
				program := fixture.New(Options{Arguments: arguments, Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr})
				code := program.Run(context.Background())
				if flag == "" {
					if code != 1 || !strings.Contains(stderr.String(), "confirmation required") || strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD")) != before {
						t.Fatalf("unconfirmed rename code=%d stderr=%s", code, stderr.String())
					}
					current, err := os.ReadFile(configsync.HostIDPath(configHome))
					if err != nil || !bytes.Equal(current, identity) {
						t.Fatal("unconfirmed rename changed identity")
					}
					current, err = os.ReadFile(configsync.ManifestPath(configHome))
					if err != nil || !bytes.Equal(current, manifest) || strings.TrimSpace(configSourceGitOutput(t, source, "status", "--porcelain")) != "" {
						t.Fatal("unconfirmed rename changed source worktree or manifest")
					}
					return
				}
				if code != 0 {
					t.Fatalf("confirmed rename code=%d stderr=%s", code, stderr.String())
				}
				if _, err := os.Stat(filepath.Join(source, "hosts", "owner-a")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("confirmed rename retained old subtree")
				}
				if strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD:hosts/owner-b")) != oldTree || strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD^")) != before || strings.TrimSpace(configSourceGitOutput(t, origin, "rev-parse", "HEAD")) != before {
					t.Fatal("confirmed rename changed content, produced extra commits or pushed")
				}
			})
		}
	}
}

func TestRegisteredHostRenameRecoveryBeforeBrokenSettingsLoad(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	source := filepath.Join(testkit.TempDir(t), "source")
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"), "{\"schemaVersion\":1}\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts/owner-a/config.env"), "SSH_PORT=2233\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts/owner-a/yards/demo/config.env"), "SSH_PORT=2234\nYARD_KIND=vm\n")
	runConfigSyncGit(t, source, "init", "-q")
	runConfigSyncGit(t, source, "config", "user.name", "Subyard Test")
	runConfigSyncGit(t, source, "config", "user.email", "test@invalid")
	commitConfigSource(t, source, "initial")
	fixture.Write(configsync.HostIDPath(configHome), "owner-a\n")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	native, err := configsync.BuildPlan(configsync.Options{SourceRoot: source, ConfigHome: configHome, RepositoryRoot: root, OperatorHome: home, Environment: environmentMap(environment), FileSettings: config.SyncableFileMappings(loaded)})
	if err != nil {
		t.Fatal(err)
	}
	if err := configsync.Apply(native); err != nil {
		t.Fatal(err)
	}
	if err := configsync.RegisterSourceOrigin(configHome, source, ""); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil {
		t.Fatal(err)
	}
	payload = bytes.ReplaceAll(payload, []byte("owner-a"), []byte("owner-b"))
	fixture.Write(configsync.ManifestPath(configHome), string(payload))
	fixture.Write(configsync.HostIDPath(configHome), "owner-b\n")
	if err := os.Remove(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(configHome, config.GitSettingsRelativePath, "yards/demo/config.env")); err != nil {
		t.Fatal(err)
	}
	// Preserve the upstream migration's local port pin. The deleted Git kind
	// leaves a recoverable VM-only local setting invalid before early ingress.
	fixture.Write(filepath.Join(configHome, "yards/demo/config.env"), "SSH_PORT=2234\nVM_CPU_WEIGHT=1000\nYARD_IMAGE=images:ubuntu/24.04\n")
	if _, err := config.Load(config.LoadOptions{RepositoryRoot: root, OperatorHome: home, Environment: environmentMap(environment), YardName: "demo"}); err == nil || !strings.Contains(err.Error(), "require YARD_KIND=vm") {
		t.Fatalf("deleted Git cache did not break effective VM settings: %v", err)
	}
	var stdout, stderr bytes.Buffer
	prompt := &testkit.Prompt{Answers: []bool{true}}
	program := fixture.New(Options{Arguments: []string{"host", "rename", "owner-b", "--source-host-id", "owner-a"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("recovery code=%d stderr=%s", code, stderr.String())
	}
	if len(prompt.Requests) != 1 {
		t.Fatalf("confirmation count=%d", len(prompt.Requests))
	}
	if _, err := config.Load(config.LoadOptions{RepositoryRoot: root, OperatorHome: home, Environment: environmentMap(environment), YardName: "default"}); err != nil {
		t.Fatal(err)
	}
}

func TestLocalHostRenameRejectsRegisteredRemoteIdentity(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home, configHome := fixture.Home, fixture.ConfigHome
	fixture.Write(configsync.HostIDPath(configHome), "owner-a\n")
	store := ownerinventory.Connections{Root: filepath.Join(home, ".subyard", "owner-inventory")}
	if err := store.Write(ownerinventory.Connection{HostID: "owner-b", Destination: "remote.example"}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	prompt := &testkit.Prompt{Answers: []bool{true}}
	program := fixture.New(Options{Arguments: []string{"host", "rename", "owner-b"}, Stdout: &stdout, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 1 || len(prompt.Requests) != 0 || !strings.Contains(stderr.String(), "remote owner") {
		t.Fatalf("collision code=%d stderr=%s prompts=%d", code, stderr.String(), len(prompt.Requests))
	}
	identity, _ := os.ReadFile(configsync.HostIDPath(configHome))
	if string(identity) != "owner-a\n" {
		t.Fatal("collision changed identity")
	}
}
