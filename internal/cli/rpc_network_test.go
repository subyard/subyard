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
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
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
	services := []yardnetwork.HostService{
		{From: "alpha", Protocol: "tcp", Port: 443, Destination: "192.168.7.0/24", Profile: "demo"},
		{From: "alpha", Protocol: "tcp", Port: 5432, Destination: yardnetwork.ServiceGateway, Profile: "demo"},
	}
	options.NetworkPolicy.ServiceSource = func(yard yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
		if yard.Name == "alpha" {
			return services, true, nil
		}
		return nil, true, nil
	}
	apply(yardnetwork.Change{})
	const saved = `"links":[{"a":"alpha","b":"beta"}],"ports":[{"from":"default","to":"gamma","protocol":"tcp","port":22}],` +
		`"services":[{"from":"alpha","protocol":"tcp","port":443,"destination":"lan","profile":"demo"},` +
		`{"from":"alpha","protocol":"tcp","port":5432,"destination":"gateway","profile":"demo"}],"unread":[]`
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

// A host that cannot be compared with the policy is no drift: reconcile would
// not help. The CLI keeps its converged=false.
func TestNetworkStatusQueryOfAFailedInspection(t *testing.T) {
	for _, egressOnly := range []bool{false, true} {
		fixture, host, options := brokenYardsFixture(t)
		handler := networkStatusHandler(t, fixture, options)
		fail := func(err error) { host.FailInspect = err }
		if egressOnly {
			options.NetworkPolicy.Egress = &yardnetworktest.Egress{}
			fail = func(err error) {
				options.NetworkPolicy.Host = failingEgressReadHost{host, err}
			}
		}
		fail(errors.New("lease read failed"))
		if answer := networkStatusQuery(t, handler); answer.Convergence != "unknown" || !strings.Contains(answer.Diagnostic, "lease read failed") {
			t.Errorf("egress only %t: failed inspection = %+v", egressOnly, answer)
		}
		if run := fixture.Run(options, "network", "status"); run.Code != 0 || !strings.Contains(run.Stdout, "converged=false") {
			t.Errorf("egress only %t: network status: exit=%d %s%s", egressOnly, run.Code, run.Stdout, run.Stderr)
		}
		fail(errIncusRefused)
		if _, fault := rpcCall(handler, rpc.MethodNetworkStatus, "network", struct{}{}); fault == nil || fault.Code != rpc.CodeIncusDisconnected {
			t.Errorf("egress only %t: unreachable Incus = %v", egressOnly, fault)
		}
	}
}

var errIncusRefused = fmt.Errorf("connect to Incus: %w", &net.OpError{Op: "dial", Net: "unix", Err: errors.New("connection refused")})

// failingEgressReadHost fails only the inspection without yards, which the
// check of the host egress rules makes.
type failingEgressReadHost struct {
	yardnetwork.Host
	err error
}

func (host failingEgressReadHost) InspectNetwork(ctx context.Context, yards []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	if len(yards) == 0 {
		return yardnetwork.Snapshot{}, host.err
	}
	return host.Host.InspectNetwork(ctx, yards)
}

type failingPolicyHost struct {
	yardnetwork.Host
	err error
}

func (host failingPolicyHost) ReadPolicy(ctx context.Context) (yardnetwork.StoredPolicy, error) {
	return yardnetwork.StoredPolicy{}, errors.Join(ctx.Err(), host.err)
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
	options.NetworkPolicy.Host = failingPolicyHost{host, errIncusRefused}
	refuse(rpc.CodeIncusDisconnected, "connection refused")
	expired, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	_, err := handler.Handle(expired, rpc.Call{Method: rpc.MethodNetworkStatus, Params: json.RawMessage(`{}`)}, nil)
	if fault := rpc.FaultOf(expired, err); fault.Code != rpc.CodeDeadlineExceeded {
		t.Errorf("expired deadline = %v", fault)
	}
	handler.loaded.Context.AccessKind = domain.AccessRemote
	refuse(rpc.CodeRemoteOwnerRequired, "")
}
