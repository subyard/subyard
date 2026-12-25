package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// rpcStdioClient runs `yard rpc --stdio` and returns a function that sends one request of
// operation "stream" and reads its response, skipping events. Any byte outside a frame fails.
func rpcStdioClient(t *testing.T, fixture *cliFixture, options Options) func(method, params string) rpc.Response {
	t.Helper()
	client, server := net.Pipe()
	if err := client.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	options.Program, options.Arguments, options.Stdin, options.Stdout = "yard", []string{"rpc", "--stdio"}, server, server
	program := fixture.New(options)
	done := make(chan struct{})
	go func() {
		defer close(done)
		program.Run(context.Background())
		_ = server.Close()
	}()
	t.Cleanup(func() {
		_ = client.Close()
		<-done
	})
	codec := rpc.NewCodec(client, client)
	return func(method, params string) rpc.Response {
		t.Helper()
		if err := codec.Write(rpc.Request{Version: 1, Type: "request", ID: method, OperationID: "stream", Method: method, Params: json.RawMessage(params)}); err != nil {
			t.Fatal(err)
		}
		for {
			response, err := codec.ReadResponse()
			if err != nil {
				t.Fatalf("%s: the stream carries more than frames: %v", method, err)
			}
			if response.Type == "response" {
				return response
			}
		}
	}
}

// A planned operation whose command prints its result keeps the stream framed: the output goes to
// the owner's diagnostics.
func TestRPCOperationOutputStaysOutOfTheFrameStream(t *testing.T) {
	fixture, root, environment, _ := newMigrateCLIFixture(t, true)
	var diagnostics bytes.Buffer
	send := rpcStdioClient(t, fixture, Options{RepositoryRoot: root, Environment: environment, Prompt: &testkit.Prompt{}, Stderr: &diagnostics})
	for _, request := range [][2]string{
		{rpc.MethodRpcNegotiate, `{}`},
		{rpc.MethodOperationPlan, `{"command":"migrate","arguments":[]}`},
		{rpc.MethodOperationExecute, `{"confirmed":true}`},
		{rpc.MethodSystemPing, `{}`},
	} {
		if response := send(request[0], request[1]); response.Error != nil || response.ID != request[0] {
			t.Fatalf("%s: %+v", request[0], response)
		}
	}
	if !strings.Contains(diagnostics.String(), "ready") {
		t.Fatalf("the operation's output is lost: %q", diagnostics.String())
	}
}

// A release check is read-only and has no steps: every request form is refused with the query to use.
func TestRPCReleaseCheckIsRefusedInsideAFrame(t *testing.T) {
	updates, updateRoot, updateEnvironment, runtimeRoot := newUpdateReleaseFixture(t)
	migrations, migrateRoot, migrateEnvironment, _ := newMigrateCLIFixture(t, false)
	for _, test := range []struct {
		arguments   string
		fixture     *cliFixture
		root        string
		environment []string
	}{
		{`"command":"update","arguments":["--check","--version","1.2.3"]`, updates, updateRoot, append(updateEnvironment, "YARD_RUNTIME_ROOT="+runtimeRoot)},
		{`"command":"migrate","arguments":["--check"]`, migrations, migrateRoot, migrateEnvironment},
	} {
		for _, form := range []string{"", `,"exact":true,"stepSchema":1`} {
			t.Run(test.arguments+form, func(t *testing.T) {
				send := rpcStdioClient(t, test.fixture, Options{RepositoryRoot: test.root, Environment: test.environment,
					WorkingDir: test.root, Prompt: &testkit.Prompt{}, Stderr: &bytes.Buffer{}})
				send(rpc.MethodRpcNegotiate, `{}`)
				response := send(rpc.MethodOperationPlan, `{`+test.arguments+form+`}`)
				if response.Error == nil {
					send(rpc.MethodOperationExecute, `{"confirmed":true}`)
				}
				if response.Error == nil || response.Error.Code != rpc.CodeCommandNotMutating || !strings.Contains(response.Error.Message, rpc.MethodReleaseReadiness) {
					t.Fatalf("check: %+v", response)
				}
			})
		}
	}
}
