package cli

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

var connectFixture = []string{"setup", "fixture", "--field", "account_id=42", "--field", "installation_id=987"}

// newConnectionOwner is an input owner that ships a profile with a synchronized connection.
func newConnectionOwner(t *testing.T) (*inputOwner, string, string) {
	t.Helper()
	owner := newInputOwner(t)
	directory := filepath.Join(owner.fixture.Root, "config", "profiles", "fixture")
	writeProfileTestFile(t, filepath.Join(directory, "profile.json"), []byte(`{"schema_version":1,"owner_service":"owner.sh",
"consumers":[{"id":"fixture-key","zone":"global","path":"fixture/connection.json","legacy_path":"fixture/key.pem","format":"rsa-private-key-with-settings"}],
"setup":{"sync_fields":true,"title":"Connect fixture","instructions":["Configure a synthetic consumer."],"config_file":"fixture.json",
"fields":[{"name":"account_id","label":"Account ID","kind":"numeric-string"},{"name":"installation_id","label":"Installation ID","kind":"positive-integer"}],
"consumer":"fixture-key","zone":"global","label":"fixture","key_override_field":"credential_file"}}`), 0o600)
	writeProfileTestFile(t, filepath.Join(directory, "owner.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	source := filepath.Join(testkit.TempDir(t), "key.pem")
	writeProfileSetupPEM(t, source)
	return owner, filepath.Join(owner.fixture.ConfigHome, "generated", "fixture", "connection.json"), string(mustReadCLIFile(t, source))
}

// refusal plans a setup that the owner refuses.
func (owner *inputOwner) refusal(t *testing.T, arguments ...string) *rpc.Error {
	t.Helper()
	client := owner.serve(t)
	client.send(rpc.MethodOperationPlan, map[string]any{"command": "profile", "arguments": arguments, "exact": true, "stepSchema": 1})
	response := client.read()
	<-client.code
	if response.Error == nil {
		t.Fatalf("%v was planned", arguments)
	}
	return response.Error
}

func TestProfileSetupOverProtectedInput(t *testing.T) {
	owner, connection, key := newConnectionOwner(t)
	owner.fixture.Environment = slices.DeleteFunc(slices.Clone(owner.fixture.Environment), func(assignment string) bool {
		return strings.HasPrefix(assignment, "SUBYARD_NO_AUDIT=")
	})
	client := owner.serve(t)
	plan := client.planCommand("profile", connectFixture...)
	shown := strings.Join(plan.Plan.Consequences, "\n")
	for _, want := range []string{"Account ID: 42", "Installation ID: 987", " can read the value"} {
		if !strings.Contains(shown, want) {
			t.Fatalf("the plan does not show %q:\n%s", want, shown)
		}
	}
	client.ready(plan, len(key))
	client.bytes(key)
	if code := client.finish(); code != "" {
		t.Fatalf("setup ended with %q; stderr %s", code, client.stderr.String())
	}
	var stored struct {
		Settings   map[string]any `json:"settings"`
		PrivateKey string         `json:"private_key"`
	}
	if err := json.Unmarshal(mustReadCLIFile(t, connection), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.PrivateKey != key || stored.Settings["account_id"] != "42" || stored.Settings["installation_id"] != float64(987) {
		t.Fatal("the connection is not the one that was sent")
	}

	seen := client.stdout.String() + client.stderr.String() + string(mustReadCLIFile(t, owner.calls))
	if err := filepath.WalkDir(owner.fixture.Home, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() && path != connection {
			seen += string(mustReadCLIFile(t, path))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(seen, strings.Split(key, "\n")[5]) {
		t.Fatal("the key appeared outside the ledger and the connection")
	}

	// A client that lost the answer reads the result from a plan without changes.
	program := owner.fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	defer handler.closePlans()
	planned, err := handler.Handle(t.Context(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "settle",
		Params: json.RawMessage(`{"command":"profile","arguments":["setup","fixture"],"exact":true}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if consequences := planned.(appoperation.ExactPlan).Plan.Consequences; len(consequences) != 0 {
		t.Fatalf("a connected profile plans %q", consequences)
	}
	if fault := owner.refusal(t, connectFixture...); !strings.Contains(fault.Message, "keys rotate cred-") {
		t.Fatalf("a second setup: %v", fault)
	}
	// A complete connection with the same fields is accepted like the key alone.
	complete := string(mustReadCLIFile(t, connection))
	other, otherConnection, _ := newConnectionOwner(t)
	client = other.serve(t)
	client.ready(client.planCommand("profile", connectFixture...), len(complete))
	client.bytes(complete)
	if code := client.finish(); code != "" || string(mustReadCLIFile(t, otherConnection)) != complete {
		t.Fatalf("a complete connection ended with %q; stderr %s", code, client.stderr.String())
	}
	if err := os.Remove(connection); err != nil {
		t.Fatal(err)
	}
	if fault := owner.refusal(t, connectFixture...); !strings.Contains(fault.Message, "keys materialize global") {
		t.Fatalf("a stored credential without its connection: %v", fault)
	}
}

func TestProfileSetupOverProtectedInputRefuses(t *testing.T) {
	owner, connection, key := newConnectionOwner(t)
	fault := owner.refusal(t, "setup", "fixture", "--field", "installation_id=private-canary", "--field", "installation_id=private-canary", "--field", "other=private-canary")
	for _, want := range []string{"sets one field twice", "account_id=VALUE", "--field installation_id: enter", "does not declare"} {
		if fault.Code != rpc.CodeInvalidParams || !strings.Contains(fault.Message, want) || strings.Contains(fault.Message, "private-canary") {
			t.Fatalf("wrong fields: want %q in %v", want, fault)
		}
	}
	for _, value := range []string{"not a key", key[:len(key)/2], strings.Replace(key, "\n", "\nAAAA", 1)} {
		client := owner.serve(t)
		client.ready(client.planCommand("profile", connectFixture...), len(value))
		client.bytes(value)
		if code := client.finish(); code != rpc.CodeInvalidParams {
			t.Fatalf("a wrong key ended with %q; stderr %s", code, client.stderr.String())
		}
	}
	requireValues(t, owner)
	if _, err := os.Lstat(connection); !os.IsNotExist(err) {
		t.Fatalf("a refused key left a connection: %v", err)
	}
	var output strings.Builder
	terminal := owner.fixture.New(Options{Arguments: append([]string{"profile"}, connectFixture...), Stdout: &output, Stderr: &output})
	if code := terminal.Run(t.Context()); code == 0 || !strings.Contains(output.String(), "yard profile setup fixture in a terminal") {
		t.Fatalf("--field in a terminal: exit %d: %s", code, &output)
	}
	legacy := filepath.Join(filepath.Dir(connection), "key.pem")
	writeProfileTestFile(t, legacy, []byte(key), 0o600)
	if fault := owner.refusal(t, connectFixture...); !strings.Contains(fault.Message, "profile setup fixture in a terminal") {
		t.Fatalf("a legacy key: %v", fault)
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(owner.keys); err != nil {
		t.Fatal(err)
	}
	for _, arguments := range [][]string{connectFixture, connectFixture[:4]} {
		fault := owner.refusal(t, arguments...)
		if !strings.Contains(fault.Message, "yard -Y default init") || strings.Contains(fault.Message, "installation_id=VALUE") != (len(arguments) == 4) {
			t.Fatalf("an uninitialized ledger with %v: %v", arguments, fault)
		}
	}
}

// The step a setup without a ledger names: init plans the keys stage of a yard
// that needs nothing else, also over RPC.
func TestRPCInitInitializesTheLedgerOfAConvergedYard(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	platform := newInitPlatformFixture()
	platform.converged[ports.ReconcileStageProject] = true
	platform.converged[ports.ReconcileStageKeys] = false
	program := fixture.New(Options{InitPlatform: platform, Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: admitPreparedFixture(program), loaded: loaded}
	defer handler.closePlans()
	planned, err := handler.Handle(t.Context(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "ledger",
		Params: json.RawMessage(`{"command":"init","arguments":[],"exact":true}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": planned.(appoperation.ExactPlan).Digest})
	if _, err := handler.Handle(t.Context(), rpc.Call{Method: rpc.MethodOperationExecute, OperationID: "ledger", Params: params}, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(platform.applied, ports.ReconcileStageKeys) {
		t.Fatalf("applied %v", platform.applied)
	}
}
