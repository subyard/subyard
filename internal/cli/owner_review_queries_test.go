package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// rpcSessionResults runs one stdio session and returns the negotiated
// capabilities and each result, checked against its schema.
func rpcSessionResults(t *testing.T, fixture *cliFixture, methods map[string]string) (capabilities []string, results map[string][]byte) {
	t.Helper()
	var input, output, diagnostics bytes.Buffer
	codec := rpc.NewCodec(nil, &input)
	for _, method := range append([]string{rpc.MethodRpcNegotiate}, slices.Sorted(maps.Keys(methods))...) {
		if err := codec.Write(rpc.Request{Version: 1, Type: "request", ID: method, Method: method, Params: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	program := fixture.New(Options{Arguments: []string{"rpc", "--stdio"}, Stdin: &input, Stdout: &output, Stderr: &diagnostics})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("RPC exit=%d diagnostics=%s", code, &diagnostics)
	}
	reader := rpc.NewCodec(&output, nil)
	results = map[string][]byte{}
	for range len(methods) + 1 {
		response, err := reader.ReadResponse()
		if err != nil || response.Error != nil {
			t.Fatalf("response=%#v err=%v", response, err)
		}
		payload, err := json.Marshal(response.Result)
		if err != nil {
			t.Fatal(err)
		}
		results[response.ID] = payload
		if response.ID == rpc.MethodRpcNegotiate {
			var negotiated struct {
				Capabilities []string `json:"capabilities"`
			}
			if err := json.Unmarshal(payload, &negotiated); err != nil {
				t.Fatal(err)
			}
			capabilities = negotiated.Capabilities
			continue
		}
		requireRPCSchema(t, methods[response.ID], json.RawMessage(payload))
	}
	return capabilities, results
}

func requireRPCSchema(t *testing.T, name string, result any) {
	t.Helper()
	schema, err := rpcSchemaCompiler(t).Compile(filepath.Join(repositoryRoot(t), "api/yard-rpc/v1", name))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(document); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, payload)
	}
}

func TestSettingsValidateReportsBrokenYardsBesideHealthyOnes(t *testing.T) {
	for _, brokenSession := range []bool{false, true} {
		fixture := newFixture(t, withCheckoutConfig(), withYards("alias", "odd", "typed", "work"), withoutEnv("SSH_PORT"))
		yard := func(name, content string) {
			fixture.Write(filepath.Join(fixture.ConfigHome, "yards", name, "config.env"), content, 0o600)
		}
		yard("alias", "SSH_PORT=2303\nENVIRONMENT_PROFILES=first\nYARD_PROFILES=second\n")
		yard("odd", "SSH_PORT=not-a-port\n")
		yard("typed", "SSH_PORT=2301\nSRV_VOLUME_TYPE=block\n")
		yard("work", "SSH_PORT=2302\nDEV_SUDO=1\n")
		if brokenSession {
			yard("default", "SSH_PORT=also-not-a-port\n")
		}
		capabilities, results := rpcSessionResults(t, fixture, map[string]string{rpc.MethodSettingsValidate: "settings-validate.schema.json"})
		if slices.Contains(capabilities, rpc.CapabilitySettingsListV1) == brokenSession {
			t.Fatalf("broken session=%t offered %v", brokenSession, capabilities)
		}
		payload := results[rpc.MethodSettingsValidate]
		if bytes.Contains(payload, []byte("not-a-port")) || bytes.Contains(payload, []byte(fixture.Home)) {
			t.Fatalf("result leaks a value or path: %s", payload)
		}
		var result ownerapi.SettingsValidation
		if err := json.Unmarshal(payload, &result); err != nil {
			t.Fatal(err)
		}
		rows := map[string]ownerapi.YardValidation{}
		for _, row := range result.Yards {
			rows[row.Yard] = row
		}
		if !result.InventoryValid || len(rows) != 5 || rows["default"].Valid == brokenSession {
			t.Fatalf("result=%s", payload)
		}
		if row := rows["work"]; !row.Valid || row.Incomplete || !slices.Equal(row.Notes, []ownerapi.SettingsNote{
			{Kind: "deprecated", Setting: "DEV_SUDO", Scope: "yard", Source: "local", Replacement: "yes"}}) {
			t.Fatalf("work=%#v", row)
		}
		var codes []string
		for _, refusal := range rows["typed"].Refusals {
			codes = append(codes, refusal.Code)
		}
		if row := rows["typed"]; row.Valid || row.Incomplete || !slices.Equal(codes, []string{"vm-features-require-vm", "block-storage-requires-size"}) {
			t.Fatalf("typed=%#v", row)
		}
		// A source error has no typed refusal, so the row names the command that explains it.
		if row := rows["odd"]; row.Valid || !row.Incomplete || len(row.Refusals) != 0 ||
			row.Next != "check the setting SSH_PORT; run yard -Y odd config validate on the owner to see the full reason" {
			t.Fatalf("odd=%#v", row)
		}
		// Conflicting old and new names have an exact repair.
		if row := rows["alias"]; row.Valid || !strings.Contains(row.Next, "yard -Y alias config repair-alias ENVIRONMENT_PROFILES CHOSEN_VALUE --scope yard --local --check") {
			t.Fatalf("alias=%#v", row)
		}
	}
}

func TestHostListAnswersFromTheSessionEngineRegistry(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("away"))
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	hostAddSSHFixture(t, inventoryResult("owner-a", "default", "").Inventory)
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	defer handler.closePlans()
	value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "add",
		Params: json.RawMessage(`{"command":"host","arguments":["add","owner-alias"],"exact":true}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan := value.(appoperation.ExactPlan)
	params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": plan.Digest})
	if _, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationExecute, OperationID: "add", Params: params}, nil); err != nil {
		t.Fatal(err)
	}
	check := func(result ownerapi.HostList) {
		t.Helper()
		if result.HostID != "local-owner" || len(result.Hosts) != 1 {
			t.Fatalf("result=%#v", result)
		}
		host := result.Hosts[0]
		if host.HostID != "owner-a" || host.Endpoint != "owner-alias" || host.Key != "pinned" || host.YardCount != 1 ||
			host.CachedAt == nil || time.Since(*host.CachedAt) > time.Hour ||
			host.Fingerprint == "" || !strings.Contains(strings.Join(plan.Plan.Consequences, "\n"), host.Fingerprint) {
			t.Fatalf("host=%#v plan=%v", host, plan.Plan.Consequences)
		}
	}
	// A session bound to a remote yard still answers from its own registry.
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/away/config.env"), "ACCESS_KIND=remote\nOWNER_ENDPOINT=other.example\nOWNER_YARD_NAME=default\n", 0o600)
	remote, err := program.loadContext("away")
	if err != nil {
		t.Fatal(err)
	}
	value, err = (&rpcHandler{cli: program, loaded: remote}).Handle(context.Background(), rpc.Call{Method: rpc.MethodHostList, Params: json.RawMessage(`{}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	check(value.(ownerapi.HostList))
	// So does a session whose workspace configuration does not load.
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/default/config.env"), "SSH_PORT=broken\n", 0o600)
	capabilities, results := rpcSessionResults(t, fixture, map[string]string{rpc.MethodHostList: "host-list.schema.json"})
	if slices.Contains(capabilities, rpc.CapabilitySettingsListV1) {
		t.Fatalf("the broken workspace opened a full session: %v", capabilities)
	}
	var result ownerapi.HostList
	if err := json.Unmarshal(results[rpc.MethodHostList], &result); err != nil {
		t.Fatal(err)
	}
	check(result)
}
