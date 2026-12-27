package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestRPCConcurrentKeysPrepareKeepsSessionEnvironmentStable(t *testing.T) {
	program, loaded, _, _ := credentialCLIFixture(t, strings.NewReader(""), nil, false)
	handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
	const requests = 32
	ready := make(chan struct{}, requests)
	release := make(chan struct{})
	gated := rpc.HandlerFunc(func(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
		ready <- struct{}{}
		<-release
		return handler.Handle(ctx, call, emit)
	})
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- (rpc.Session{Capabilities: rpc.CapabilitiesForSession("workspace"), Handler: gated, Buffer: requests + 1, DrainOnEOF: true}).Serve(
			context.Background(), server, server,
		)
	}()
	codec := rpc.NewCodec(client, client)
	if err := codec.Write(rpc.Request{
		Version: rpc.ProtocolVersion, Type: "request", ID: "negotiate", Method: "rpc.negotiate",
	}); err != nil {
		t.Fatal(err)
	}
	if response, err := codec.ReadResponse(); err != nil || response.Error != nil {
		t.Fatalf("negotiate response=%#v err=%v", response, err)
	}
	for index := range requests {
		id := fmt.Sprintf("prepare-%d", index)
		if err := codec.Write(rpc.Request{
			Version: rpc.ProtocolVersion, Type: "request", ID: id, OperationID: id,
			Method: "keys.prepare", Params: json.RawMessage(`{"arguments":[]}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range requests {
		select {
		case <-ready:
		case <-time.After(10 * time.Second):
			t.Fatal("RPC preparations did not reach the concurrency barrier")
		}
	}
	close(release)
	seen := make(map[string]bool, requests)
	for range requests {
		response, err := codec.ReadResponse()
		if err != nil || response.Error != nil {
			t.Fatalf("prepare response=%#v err=%v", response, err)
		}
		seen[response.OperationID] = true
	}
	if len(seen) != requests || program.env["SUBYARD_OPERATION_ID"] != "credential-operation" {
		t.Fatalf("concurrent preparations changed session state: ids=%d operation=%q",
			len(seen), program.env["SUBYARD_OPERATION_ID"])
	}
	_ = client.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RPC session did not stop after EOF")
	}
}

func TestRPCOperationCopiesMutableMaps(t *testing.T) {
	cliFixture := newFixture(t)
	root, environment := cliFixture.Root, cliFixture.Environment
	program := cliFixture.New(Options{
		RepositoryRoot: root, Program: "yard", Environment: environment, WorkingDir: root,
	})
	program.ownerRoutes.Yards["existing-route"] = config.Loaded{}
	program.ownerRoutes.Discovered["existing-owner"] = ownerinventory.Connection{}

	operation := program.rpcOperation("operation-copy")
	delete(operation.ownerRoutes.Yards, "existing-route")
	delete(operation.ownerRoutes.Discovered, "existing-owner")
	operation.ownerRoutes.Yards["operation-route"] = config.Loaded{}
	operation.ownerRoutes.Discovered["operation-owner"] = ownerinventory.Connection{}

	if program.env["SUBYARD_OPERATION_ID"] != "" || operation.env["SUBYARD_OPERATION_ID"] != "operation-copy" {
		t.Fatalf("operation environment was not isolated: session=%q operation=%q",
			program.env["SUBYARD_OPERATION_ID"], operation.env["SUBYARD_OPERATION_ID"])
	}
	if _, ok := program.ownerRoutes.Yards["existing-route"]; !ok || len(program.ownerRoutes.Yards) != 1 {
		t.Fatalf("operation changed session inventory routes: %#v", program.ownerRoutes.Yards)
	}
	if _, ok := program.ownerRoutes.Discovered["existing-owner"]; !ok || len(program.ownerRoutes.Discovered) != 1 {
		t.Fatalf("operation changed session discovered owners: %#v", program.ownerRoutes.Discovered)
	}
}

// The code tells a failed step from a cancelled one and a missed deadline.
func TestRPCExecuteFailureHasItsOwnCode(t *testing.T) {
	for _, test := range []struct {
		cause error
		want  rpc.Error
	}{
		{errors.New("the step failed"), rpc.Error{Code: rpc.CodeOperationFailed, Message: "the step failed"}},
		{fmt.Errorf("step: %w", context.Canceled), rpc.Error{Code: rpc.CodeCancelled, Message: "operation cancelled"}},
		{fmt.Errorf("step: %w", context.DeadlineExceeded), rpc.Error{Code: rpc.CodeDeadlineExceeded, Message: "operation deadline exceeded"}},
	} {
		t.Run(string(test.want.Code), func(t *testing.T) {
			runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Err: test.cause}}}
			program := newFixture(t).New(Options{AdapterRunner: runner, Incus: powerScriptedIncus(runner, nil), NetworkPolicy: allowTestNetworkPolicy()})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
			client, server := net.Pipe()
			defer client.Close()
			go func() {
				_ = (rpc.Session{Capabilities: rpc.CapabilitiesForSession("workspace"), Handler: handler}).Serve(context.Background(), server, server)
			}()
			codec := rpc.NewCodec(client, client)
			var response rpc.Response
			for _, request := range []rpc.Request{
				{Method: rpc.MethodRpcNegotiate},
				{Method: rpc.MethodOperationPlan, OperationID: "op", Params: json.RawMessage(`{"command":"start","arguments":[]}`)},
				{Method: rpc.MethodOperationExecute, OperationID: "op", Params: json.RawMessage(`{"confirmed":true}`)},
			} {
				request.Version, request.Type, request.ID = rpc.ProtocolVersion, "request", request.Method
				if err := codec.Write(request); err != nil {
					t.Fatal(err)
				}
				for response = (rpc.Response{}); response.Type != "response"; {
					if response, err = codec.ReadResponse(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if response.Error == nil || response.Error.Code != test.want.Code || response.Error.Message != test.want.Message {
				t.Fatalf("error = %+v", response.Error)
			}
		})
	}
}

func TestRPCExecuteUsesEnvironmentCapturedDuringPlan(t *testing.T) {
	cliFixture := newFixture(t)
	root, environment := cliFixture.Root, cliFixture.Environment
	operationID := "operation-context"
	runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{
		Schema: 1, OperationID: operationID, Status: "ok",
	}}}}
	program := cliFixture.New(Options{
		RepositoryRoot: root, Program: "yard", Environment: environment, WorkingDir: root,
		AdapterRunner: runner, Incus: powerScriptedIncus(runner, nil), NetworkPolicy: allowTestNetworkPolicy(),
	})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
	if _, err := handler.Handle(context.Background(), rpc.Call{
		ID: "plan", OperationID: operationID, Method: "operation.plan",
		Params: json.RawMessage(`{"command":"start","arguments":[]}`),
	}, func(string, any) (uint64, error) { return 1, nil }); err != nil {
		t.Fatal(err)
	}

	program.env["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	if _, err := handler.Handle(context.Background(), rpc.Call{
		ID: "execute", OperationID: operationID, Method: "operation.execute",
		Params: json.RawMessage(`{"confirmed":true}`),
	}, func(string, any) (uint64, error) { return 1, nil }); err != nil {
		t.Fatal(err)
	}
	if len(runner.Requests) != 1 || runner.Requests[0].Context["SUBYARD_SUDO_PREAUTHORIZED"] != "" {
		t.Fatalf("execute observed environment changed after plan: %#v", runner.Requests)
	}
}
