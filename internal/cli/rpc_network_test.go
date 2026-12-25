package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func networkStatusHandler(t *testing.T, fixture *cliFixture, options Options) *rpcHandler {
	t.Helper()
	program := fixture.New(options)
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	return &rpcHandler{cli: program, loaded: loaded}
}

// networkStatusQuery returns an answer that fits the published schema.
func networkStatusQuery(t *testing.T, handler *rpcHandler) networkStatusResult {
	t.Helper()
	value, fault := rpcCall(handler, rpc.MethodNetworkStatus, "network", struct{}{})
	if fault != nil {
		t.Fatal(fault)
	}
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := jsonschema.UnmarshalJSON(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := rpcSchemaCompiler(t).Compile(filepath.Join(repositoryRoot(t), "api/yard-rpc/v1/network-status.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(wire); err != nil {
		t.Fatalf("%s: %v", payload, err)
	}
	return value.(networkStatusResult)
}

func TestNetworkStatusQueryShowsThePolicy(t *testing.T) {
	fixture, host, options := brokenYardsFixture(t)
	handler := networkStatusHandler(t, fixture, options)
	apply := func(change yardnetwork.Change) {
		t.Helper()
		var yards []yardnetwork.Yard
		for _, observed := range host.Snapshot.Yards {
			yards = append(yards, observed.Yard)
		}
		plan, err := options.NetworkPolicy.Prepare(context.Background(), yards, change)
		if err != nil {
			t.Fatal(err)
		}
		if err := options.NetworkPolicy.Apply(context.Background(), plan); err != nil {
			t.Fatal(err)
		}
	}
	apply(yardnetwork.Change{Link: &yardnetwork.Link{A: "alpha", B: "beta"}})
	apply(yardnetwork.Change{Pair: &yardnetwork.Pair{From: "default", To: "gamma", Protocol: "tcp", Port: 22}})
	const saved = `"links":[{"a":"alpha","b":"beta"}],"ports":[{"from":"default","to":"gamma","protocol":"tcp","port":22}],"unread":[]`
	expect := func(want string) {
		t.Helper()
		host.Events = nil
		if got, err := json.Marshal(networkStatusQuery(t, handler)); err != nil || string(got) != want {
			t.Errorf("answer = %s, %v\nwant %s", got, err, want)
		}
		if len(host.Events) != 0 {
			t.Errorf("the query changed the host: %v", host.Events)
		}
	}
	expect(`{"schemaVersion":1,"isolation":{"desired":true,"applied":true},"convergence":"converged",` + saved + `}`)
	off := false
	apply(yardnetwork.Change{Isolation: &off})
	expect(`{"schemaVersion":1,"isolation":{"desired":false,"applied":false},"convergence":"converged",` + saved + `}`)
	// Saved but not applied yet.
	host.Stored.Policy.Isolation = true
	if answer := networkStatusQuery(t, handler); answer.Convergence != "drifted" || answer.Isolation != (networkIsolation{Desired: true}) {
		t.Errorf("unapplied isolation = %+v", answer)
	}
}

type failingPolicyHost struct {
	yardnetwork.Host
	err error
}

func (host failingPolicyHost) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return yardnetwork.StoredPolicy{}, host.err
}

func TestNetworkStatusQueryRefusals(t *testing.T) {
	fixture, host, options := brokenYardsFixture(t)
	handler := networkStatusHandler(t, fixture, options)
	refuse := func(code rpc.ErrorCode, text string) {
		t.Helper()
		if _, fault := rpcCall(handler, rpc.MethodNetworkStatus, "network", struct{}{}); fault == nil || fault.Code != code || !strings.Contains(fault.Message, text) {
			t.Errorf("fault = %v, want %s with %q", fault, code, text)
		}
	}
	for index := range 1025 {
		host.Stored.Policy.Links = append(host.Stored.Policy.Links, yardnetwork.Link{A: "alpha", B: fmt.Sprintf("yard-%d", index)})
	}
	refuse(rpc.CodeQueryTooLarge, "")
	options.NetworkPolicy.Host = failingPolicyHost{host, errors.New("decode network policy")}
	refuse(rpc.CodeOperationFailed, "decode network policy")
	options.NetworkPolicy.Host = failingPolicyHost{host, fmt.Errorf("connect to Incus: %w", &net.OpError{Op: "dial", Net: "unix", Err: errors.New("connection refused")})}
	refuse(rpc.CodeIncusDisconnected, "connection refused")
	handler.loaded.Context.AccessKind = domain.AccessRemote
	refuse(rpc.CodeRemoteOwnerRequired, "")
}
