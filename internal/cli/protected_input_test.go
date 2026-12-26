package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"golang.org/x/sys/unix"
)

// inputOwner is an owner host with a real Git ledger and synthetic crypto.
type inputOwner struct {
	fixture *cliFixture
	keys    string // the credential store
	calls   string // arguments and environment of every sops and git call
	hold    string // while this file exists, a ledger commit waits
	held    string // appears when a commit waits
	broken  string // while this file exists, sops fails
}

func newInputOwner(t *testing.T) *inputOwner {
	t.Helper()
	// An owner served in this process protects the whole test binary.
	t.Cleanup(func() { _ = unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0) })
	fixture := newFixture(t, withCheckoutConfig())
	directory := testkit.TempDir(t)
	owner := &inputOwner{fixture: fixture, keys: filepath.Join(directory, "keys"), calls: filepath.Join(directory, "calls"),
		hold: filepath.Join(directory, "hold"), held: filepath.Join(directory, "held"), broken: filepath.Join(directory, "broken")}
	tools := filepath.Join(directory, "tools", "bin")
	testkit.FakeSOPS(t, filepath.Join(tools, "sops-fixture"))
	record := "{ echo \"$@\"; tr '\\0' ' ' < /proc/$$/environ; echo; } >> '" + owner.calls + "'\n"
	testkit.WriteFile(t, filepath.Join(tools, "sops"), []byte("#!/bin/sh\n"+record+
		"[ ! -e '"+owner.broken+"' ] || { echo 'sops fixture failed' >&2; exit 1; }\nexec '"+filepath.Join(tools, "sops-fixture")+"' \"$@\"\n"), 0o700)
	recipient := testkit.SyntheticPQRecipient(t.Name())
	testkit.WriteFile(t, filepath.Join(tools, "age-keygen"), []byte("#!/bin/sh\n[ \"$1\" != -pq ] || shift\ncase \"$1\" in\n"+
		"-o) echo 'FAKE:"+recipient+"' > \"$2\" ;;\n-y) sed -n 's/^FAKE://p' \"$2\" ;;\n*) exit 2 ;;\nesac\n"), 0o700)
	git := filepath.Join(directory, "git")
	testkit.WriteFile(t, git, []byte("#!/bin/sh\n"+record+
		"case \" $* \" in *' commit '*) while [ -e '"+owner.hold+"' ]; do : > '"+owner.held+"'; sleep 0.02; done ;; esac\nexec git \"$@\"\n"), 0o700)
	fixture.Environment = append(slices.Clip(fixture.Environment), "PATH="+os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "SUBYARD_GIT_BIN="+git,
		"SUBYARD_KEYS_ROOT="+owner.keys, "SUBYARD_KEYS_TOOLS_DIR="+filepath.Join(directory, "tools"))
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := program.credentialRuntime(loaded)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return owner
}

// values are the committed values of both ledgers, in revision order.
func (owner *inputOwner) values(t *testing.T) []string {
	t.Helper()
	var values []string
	for _, scope := range []string{"shared", "local"} {
		repository := filepath.Join(owner.keys, scope)
		listed, err := exec.Command("git", "-C", repository, "ls-tree", "-r", "--name-only", "HEAD", "records").Output()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range strings.Fields(string(listed)) {
			if !strings.HasSuffix(name, ".json") {
				continue
			}
			var record struct{ Payload string }
			if err := json.Unmarshal(mustReadCLIFile(t, filepath.Join(repository, name)), &record); err != nil {
				t.Fatal(err)
			}
			value := []byte(strings.TrimSuffix(strings.TrimPrefix(record.Payload, "ENC["), "]"))
			for range 2 { // the fixture cipher, then the record's own encoding
				if value, err = base64.StdEncoding.DecodeString(string(value)); err != nil {
					t.Fatal(err)
				}
			}
			values = append(values, string(value))
		}
	}
	return values
}

// inputClient drives one rpc --protected-input process.
type inputClient struct {
	t              *testing.T
	codec          *rpc.Codec
	stdin          *os.File // the owner's end of an in-process stream
	input, output  *os.File
	stdout, stderr bytes.Buffer
	cancel         context.CancelFunc
	code           chan int
}

func (owner *inputOwner) serve(t *testing.T) *inputClient {
	t.Helper()
	return owner.serveWith(t, func(ctx context.Context, program *CLI) int { return program.Run(ctx) })
}

// serveWith runs a program on the stream of its client.
func (owner *inputOwner) serveWith(t *testing.T, run func(context.Context, *CLI) int) *inputClient {
	t.Helper()
	client := &inputClient{t: t, code: make(chan int, 1)}
	stdin, input, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	client.stdin, client.input = stdin, input
	client.codec = rpc.NewCodec(io.TeeReader(output, &client.stdout), input)
	ctx, cancel := context.WithCancel(context.Background())
	client.cancel = cancel
	program := owner.fixture.New(Options{Arguments: []string{"rpc", "--protected-input"}, Stdin: stdin, Stdout: stdout, Stderr: &client.stderr})
	go func() {
		client.code <- run(ctx, program)
		_ = stdout.Close()
	}()
	t.Cleanup(func() {
		cancel()
		_ = input.Close()
		_ = stdin.Close()
		_ = output.Close()
	})
	return client
}

// inputProcessRoot makes TestProtectedInputSurvivesALostClient serve one stream
// for the repository it names, in a process of its own.
const inputProcessRoot = "SUBYARD_TEST_PROTECTED_INPUT_ROOT"

// process is serve in a process of its own, whose memory limits are its own,
// started in the process group, or in a new one for 0.
func (owner *inputOwner) process(t *testing.T, group int) (*inputClient, *exec.Cmd) {
	t.Helper()
	return owner.start(t, func(process *exec.Cmd) {
		process.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group}
	})
}

// start is process with its attributes and standard error set by prepare.
func (owner *inputOwner) start(t *testing.T, prepare func(*exec.Cmd)) (*inputClient, *exec.Cmd) {
	t.Helper()
	client := &inputClient{t: t, code: make(chan int, 1)}
	process := exec.Command(os.Args[0], "-test.run=^TestProtectedInputSurvivesALostClient$")
	process.Env = append(slices.Clone(owner.fixture.Environment), inputProcessRoot+"="+owner.fixture.Root)
	stdin, input, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	client.input, client.output, client.codec = input, output, rpc.NewCodec(output, input)
	process.Stdin, process.Stdout, process.Stderr = stdin, stdout, &client.stderr
	prepare(process)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	_, _ = stdin.Close(), stdout.Close()
	go func() {
		_ = process.Wait()
		client.code <- process.ProcessState.ExitCode()
	}()
	t.Cleanup(func() { _, _, _ = input.Close(), output.Close(), process.Process.Kill() })
	return client, process
}

// installedRelease gives the owner a completed release whose engine reads its
// repository root as an installed engine does. It returns the log of the roots
// read, the journal and the payload of that journal before it completed.
func (owner *inputOwner) installedRelease(t *testing.T) (calls, journal string, unfinished []byte) {
	t.Helper()
	runtimeRoot := filepath.Join(testkit.TempDir(t), "runtime")
	calls = filepath.Join(testkit.TempDir(t), "calls")
	journal, _ = installUnfinishedV2MutationGateFixture(t, owner.fixture.Root, owner.fixture.Environment, runtimeRoot, func(engine string) string {
		return strings.Replace(engine, "request=$(cat)\n", "request=$(cat)\n[ -r \"$SUBYARD_REPOSITORY_ROOT/runtime-files.sha256\" ] || exit 2\n"+
			"echo \"$SUBYARD_REPOSITORY_ROOT\" >> '"+calls+"'\n", 1)
	})
	owner.fixture.Environment = append(slices.Clip(owner.fixture.Environment), "YARD_RUNTIME_ROOT="+runtimeRoot)
	unfinished = mustReadCLIFile(t, journal)
	record, err := releasetransition.ParseJournal(unfinished)
	if err != nil {
		t.Fatal(err)
	}
	record.Checkpoint = releasetransition.JournalComplete
	completed, err := releasetransition.MarshalJournal(record)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, journal, completed, 0o600)
	links, err := releasetransition.NewRuntimeLinkStore(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := links.Activate(record.Releases); err != nil {
		t.Fatal(err)
	}
	return calls, journal, unfinished
}

func (client *inputClient) send(method string, params any) {
	client.t.Helper()
	encoded, err := json.Marshal(params)
	if err != nil {
		client.t.Fatal(err)
	}
	if err := client.codec.Write(rpc.Request{Version: 1, Type: "request", ID: method, OperationID: "input-1", Method: method, Params: encoded}); err != nil {
		client.t.Fatal(err)
	}
}

func (client *inputClient) read() rpc.Response {
	client.t.Helper()
	response, err := client.codec.ReadResponse()
	if err != nil {
		client.t.Fatalf("read a response: %v; stderr %s", err, client.stderr.String())
	}
	if response.OperationID != "input-1" {
		client.t.Fatalf("response names operation %q", response.OperationID)
	}
	return response
}

// finish returns the final response's error code, empty for a stored value.
func (client *inputClient) finish() rpc.ErrorCode {
	client.t.Helper()
	response := client.read()
	code := <-client.code
	if response.Type != "response" || (response.Error == nil) != (code == 0) {
		client.t.Fatalf("exit %d with final frame %+v", code, response)
	}
	if response.Error != nil {
		return response.Error.Code
	}
	return ""
}

type inputPlan struct {
	appoperation.ExactPlan
	Input, Output struct {
		Kind     string
		MaxBytes int
	}
}

func (client *inputClient) plan(arguments ...string) inputPlan {
	client.t.Helper()
	return client.planCommand("keys", arguments...)
}

func (client *inputClient) planCommand(command string, arguments ...string) inputPlan {
	client.t.Helper()
	return client.planRequest(map[string]any{"command": command, "arguments": arguments, "exact": true, "stepSchema": 1})
}

func (client *inputClient) planRequest(params map[string]any) inputPlan {
	client.t.Helper()
	client.send(rpc.MethodOperationPlan, params)
	response := client.read()
	if response.Error != nil {
		client.t.Fatalf("plan %v: %v; stderr %s", params, response.Error, client.stderr.String())
	}
	encoded, err := json.Marshal(response.Result)
	if err != nil {
		client.t.Fatal(err)
	}
	var plan inputPlan
	if err := json.Unmarshal(encoded, &plan); err != nil {
		client.t.Fatal(err)
	}
	return plan
}

func (client *inputClient) confirm(plan inputPlan, size int) {
	client.t.Helper()
	client.send(rpc.MethodOperationExecute, map[string]any{"confirmed": true, "digest": plan.Digest, "inputBytes": size})
}

// ready confirms the plan and waits until the owner asks for the bytes.
func (client *inputClient) ready(plan inputPlan, size int) {
	client.t.Helper()
	client.confirm(plan, size)
	if event := client.read(); event.Type != "event" || event.Event != rpc.EventInputReady {
		client.t.Fatalf("want input.ready, got %+v", event)
	}
}

func (client *inputClient) bytes(value string) {
	client.t.Helper()
	if _, err := io.WriteString(client.input, value); err != nil {
		client.t.Fatal(err)
	}
}

func (owner *inputOwner) store(t *testing.T, value string, arguments ...string) rpc.ErrorCode {
	t.Helper()
	client := owner.serve(t)
	client.ready(client.plan(arguments...), len(value))
	client.bytes(value)
	return client.finish()
}

func requireValues(t *testing.T, owner *inputOwner, want ...string) {
	t.Helper()
	got := owner.values(t)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("stored %d value(s) of %v bytes, want %d", len(got), lengths(got), len(want))
	}
}

func lengths(values []string) []int {
	var result []int
	for _, value := range values {
		result = append(result, len(value))
	}
	return result
}

func TestProtectedInputStoresExactBytes(t *testing.T) {
	owner := newInputOwner(t)
	large := strings.Repeat("\x00\xff\r\n", protectedInputLimit/4)
	values := []string{"x", "line\n", "\x00\x01\xfe\xff", large}
	for index, value := range values {
		if code := owner.store(t, value, "add", fmt.Sprintf("value-%d", index)); code != "" {
			t.Fatalf("value %d: %s", index, code)
		}
	}
	requireValues(t, owner, values...)

	var core unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &core); err != nil || core.Max != 0 {
		t.Fatalf("core files stay possible: %+v, %v", core, err)
	}
	if dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || dumpable != 0 {
		t.Fatalf("the process stays dumpable: %d, %v", dumpable, err)
	}

	client := owner.serve(t)
	plan := client.plan("add", "shown", "--local-only")
	if plan.Input.MaxBytes != protectedInputLimit || plan.StepSchema != 1 || !slices.ContainsFunc(plan.Plan.Consequences, func(line string) bool {
		return strings.HasPrefix(line, "host ") && strings.HasSuffix(line, " can read the value")
	}) {
		t.Fatalf("plan lacks the bound or the readers: %+v", plan)
	}
	encoded, _ := json.Marshal(plan)
	schema, err := rpcSchemaCompiler(t).Compile(filepath.Join(repositoryRoot(t), "api/yard-rpc/v1/operation-exact.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document any
	_ = json.Unmarshal(client.stdout.Bytes()[4:], &document)
	if err := schema.Validate(document.(map[string]any)["result"]); err != nil {
		t.Fatalf("%v: %s", err, encoded)
	}
}

func TestProtectedInputRotates(t *testing.T) {
	owner := newInputOwner(t)
	if code := owner.store(t, "first", "add", "rotated"); code != "" {
		t.Fatal(code)
	}
	entries, err := os.ReadDir(filepath.Join(owner.keys, "shared", "records"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("records %v: %v", entries, err)
	}
	if code := owner.store(t, "second\n", "rotate", entries[0].Name()); code != "" {
		t.Fatal(code)
	}
	requireValues(t, owner, "first", "second\n")
}

func TestProtectedInputRefusesWrongBytesAndConfirmations(t *testing.T) {
	owner := newInputOwner(t)
	confirm := func(size int, change func(params map[string]any)) func(*inputClient, inputPlan) {
		return func(client *inputClient, plan inputPlan) {
			params := map[string]any{"confirmed": true, "digest": plan.Digest, "inputBytes": size}
			if change != nil {
				change(params)
			}
			client.send(rpc.MethodOperationExecute, params)
		}
	}
	for _, test := range []struct {
		name string
		want rpc.ErrorCode
		act  func(*inputClient, inputPlan)
	}{
		{"zero", rpc.CodeInvalidParams, confirm(0, nil)},
		{"oversize", rpc.CodeInvalidParams, confirm(protectedInputLimit+1, nil)},
		{"wrong digest", rpc.CodePlanBindingInvalid, confirm(5, func(params map[string]any) { params["digest"] = strings.Repeat("0", 64) })},
		{"unconfirmed", rpc.CodeConfirmationRequired, confirm(5, func(params map[string]any) { params["confirmed"] = false })},
		{"unknown parameter", rpc.CodeInvalidParams, confirm(5, func(params map[string]any) { params["value"] = "x" })},
		{"short", rpc.CodeCancelled, func(client *inputClient, plan inputPlan) {
			client.ready(plan, 5)
			client.bytes("four")
			_ = client.input.Close()
		}},
		{"extra", rpc.CodeInvalidParams, func(client *inputClient, plan inputPlan) {
			client.ready(plan, 5)
			client.bytes("value\n")
		}},
		{"end before confirmation", rpc.CodeCancelled, func(client *inputClient, _ inputPlan) { _ = client.input.Close() }},
		{"signal before confirmation", rpc.CodeCancelled, func(client *inputClient, _ inputPlan) { client.cancel() }},
		{"bytes instead of a frame", rpc.CodeInvalidRequest, func(client *inputClient, _ inputPlan) { client.bytes("marker-value") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := owner.serve(t)
			test.act(client, client.plan("add", "refused"))
			// An error for a frame that never arrived names no operation.
			response, err := client.codec.ReadResponse()
			if err != nil || response.Error == nil || response.Error.Code != test.want || strings.Contains(client.stdout.String(), "marker-value") {
				t.Fatalf("response %+v, %v; want %s", response, err, test.want)
			}
			if code := <-client.code; code != 1 {
				t.Fatalf("exit %d", code)
			}
		})
	}
	requireValues(t, owner)
}

// Only the credential operation gets the value, never a prompt of its command.
func TestProtectedInputIsNotStandardInput(t *testing.T) {
	owner := newInputOwner(t)
	program := owner.fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded, input: newProtectedInput(t.Context())}
	defer handler.closePlans()
	handler.input.value = bytes.NewReader([]byte("value"))
	if _, err := handler.Handle(t.Context(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "input-1",
		Params: json.RawMessage(`{"command":"keys","arguments":["add","x"],"exact":true}`)}, nil); err != nil {
		t.Fatal(err)
	}
	if read, err := io.ReadAll(handler.plans["input-1"].CLI.options.Stdin); err != nil || len(read) != 0 || handler.input.taken {
		t.Fatalf("the command reads %d bytes of the value from its standard input: %v", len(read), err)
	}
}

func TestProtectedInputPlanExpires(t *testing.T) {
	owner := newInputOwner(t)
	for _, late := range []time.Duration{appoperation.ExactPlanLifetime, appoperation.ExactPlanLifetime - 300*time.Millisecond} {
		stdin, input, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		defer input.Close()
		output, stdout, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer output.Close()
		program := owner.fixture.New(Options{Stdin: stdin, Stdout: stdout, Stderr: io.Discard})
		loaded, err := program.loadContext("default")
		if err != nil {
			t.Fatal(err)
		}
		// The plan is bound at the first reading; every later one is late.
		start, readings := time.Now(), 0
		handler := &rpcHandler{cli: program, loaded: loaded, clock: func() time.Time {
			if readings++; readings == 1 {
				return start
			}
			return start.Add(late)
		}}
		code := make(chan int, 1)
		go func() { code <- program.serveProtectedInput(context.Background(), handler, handler, false) }()
		client := &inputClient{t: t, codec: rpc.NewCodec(output, input), input: input, code: code}
		client.plan("add", "expired")
		response, err := client.codec.ReadResponse()
		if err != nil || response.Error == nil || response.Error.Code != rpc.CodePlanStale || <-code != 1 {
			t.Fatalf("expired plan: %+v, %v", response, err)
		}
	}
	requireValues(t, owner)
}

func TestProtectedInputStoresOneOfTwoSimultaneousValues(t *testing.T) {
	owner := newInputOwner(t)
	clients := []*inputClient{owner.serve(t), owner.serve(t)}
	for _, client := range clients {
		client.ready(client.plan("add", "same"), 5)
	}
	for _, client := range clients {
		client.bytes("value")
	}
	codes := []string{string(clients[0].finish()), string(clients[1].finish())}
	slices.Sort(codes)
	if !slices.Equal(codes, []string{"", string(rpc.CodePlanStale)}) {
		t.Fatalf("results %q", codes)
	}
	requireValues(t, owner, "value")
}

// Until the operation reads the value under the ledger lock, a lost client, a
// signal, extra input and the bounded wait drop it.
func TestProtectedInputDropsAValueThatWaitsForTheLedger(t *testing.T) {
	owner := newInputOwner(t)
	for _, test := range []struct {
		name string
		want rpc.ErrorCode
		act  func(*inputClient)
	}{
		{"end of input", rpc.CodeCancelled, func(client *inputClient) { _ = client.input.Close() }},
		{"signal", rpc.CodeCancelled, func(client *inputClient) { client.cancel() }},
		{"extra byte", rpc.CodeInvalidParams, func(client *inputClient) { client.bytes("\n") }},
		{"bounded wait", rpc.CodeDeadlineExceeded, func(*inputClient) {}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.want == rpc.CodeDeadlineExceeded {
				defer func(wait time.Duration) { protectedInputLockWait = wait }(protectedInputLockWait)
				protectedInputLockWait = 200 * time.Millisecond
			}
			client := owner.serve(t)
			client.ready(client.plan("add", "dropped"), 5)
			lock, err := safefs.Lock(t.Context(), filepath.Join(owner.keys, "ledger.lock"), false, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Release()
			client.bytes("value")
			time.Sleep(100 * time.Millisecond)
			test.act(client)
			if code := client.finish(); code != test.want {
				t.Fatalf("got %q, want %q", code, test.want)
			}
		})
	}
	requireValues(t, owner)
}

// Once the write runs, neither the end of the input nor a signal cuts it.
func TestProtectedInputFinishesAStartedWrite(t *testing.T) {
	owner := newInputOwner(t)
	defer func(wait time.Duration) { protectedInputLockWait = wait }(protectedInputLockWait)
	protectedInputLockWait = time.Second
	client := owner.serve(t)
	client.ready(client.plan("add", "finished"), 5)
	testkit.WriteFile(t, owner.hold, nil, 0o600)
	client.bytes("value")
	waitForFile(t, t.Context(), owner.held)
	_ = client.input.Close()
	client.cancel()
	time.Sleep(1200 * time.Millisecond)
	if err := os.Remove(owner.hold); err != nil {
		t.Fatal(err)
	}
	if code := client.finish(); code != "" {
		t.Fatalf("a started write ended with %q; stderr %s", code, client.stderr.String())
	}
	requireValues(t, owner, "value")
	if code := owner.store(t, "next", "add", "next"); code != "" {
		t.Fatal(code)
	}
}

// The value is taken once: a refusal wins before that and has no effect after.
func TestProtectedInputIsTakenOrRefused(t *testing.T) {
	refused := newProtectedInput(t.Context())
	refused.value = bytes.NewReader([]byte("value"))
	refused.refuse(rpc.CodeCancelled, "gone")
	if count, err := refused.Read(make([]byte, 8)); count != 0 || rpc.FaultOf(t.Context(), err).Code != rpc.CodeCancelled {
		t.Fatalf("a refused value was read: %d, %v", count, err)
	}
	if err := refused.outcome(errors.New("signal: terminated")); rpc.FaultOf(t.Context(), err).Code != rpc.CodeCancelled {
		t.Fatalf("the reason of a refusal is lost: %v", err)
	}
	taken := newProtectedInput(t.Context())
	taken.value = bytes.NewReader([]byte("value"))
	if value, err := io.ReadAll(taken); err != nil || string(value) != "value" {
		t.Fatalf("read %d bytes: %v", len(value), err)
	}
	taken.refuse(rpc.CodeCancelled, "gone")
	if err := taken.ctx.Err(); err != nil {
		t.Fatalf("a started write was cancelled: %v", err)
	}
}

// A real process whose client vanished with all its streams finishes a started
// write and ends by itself, without dying of SIGHUP or SIGPIPE.
func TestProtectedInputSurvivesALostClient(t *testing.T) {
	if root := os.Getenv(inputProcessRoot); root != "" {
		ctx, _ := childwork.NotifyContext(context.Background())
		os.Exit(mustNew(t, Options{RepositoryRoot: root, WorkingDir: root, Environment: os.Environ(), Arguments: []string{"rpc", "--protected-input"},
			Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}).Run(ctx))
	}
	owner := newInputOwner(t)
	client, process := owner.process(t, 0)
	client.ready(client.plan("add", "survives"), 5)
	testkit.WriteFile(t, owner.hold, nil, 0o600)
	client.bytes("value")
	waitForFile(t, t.Context(), owner.held)
	_, _ = client.input.Close(), client.output.Close()
	if err := process.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := os.Remove(owner.hold); err != nil {
		t.Fatal(err)
	}
	if code := <-client.code; code != 1 {
		t.Fatalf("the owner ended with %v", process.ProcessState)
	}
	requireValues(t, owner, "value")
}

// Ctrl+C in the terminal of the client reaches its whole process group, also twice.
// The tools of a started write are not in it, so the write is finished.
func TestProtectedInputFinishesAStartedWriteAfterCtrlC(t *testing.T) {
	owner := newInputOwner(t)
	terminal := exec.Command("sleep", "60")
	terminal.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := terminal.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = terminal.Process.Kill(), terminal.Wait() }()
	client, _ := owner.process(t, terminal.Process.Pid)
	client.ready(client.plan("add", "finished"), 5)
	testkit.WriteFile(t, owner.hold, nil, 0o600)
	client.bytes("value")
	waitForFile(t, t.Context(), owner.held)
	for range 2 {
		if err := syscall.Kill(-terminal.Process.Pid, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := os.Remove(owner.hold); err != nil {
		t.Fatal(err)
	}
	if code := client.finish(); code != "" {
		t.Fatalf("a started write ended with %q; stderr %s", code, client.stderr.String())
	}
	requireValues(t, owner, "value")
}

// On the client's terminal, whose background groups may not write, a write is
// stored, and a signing key that wants a passphrase fails it instead of waiting.
func TestProtectedInputDoesNotUseTheClientsTerminal(t *testing.T) {
	owner := newInputOwner(t)
	add := func(label string) (rpc.ErrorCode, string) {
		master, terminal := testkit.OpenTerminal(t)
		modes, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}
		modes.Lflag |= unix.TOSTOP
		if err := unix.IoctlSetTermios(int(terminal.Fd()), unix.TCSETS, modes); err != nil {
			t.Fatal(err)
		}
		shown := make(chan string, 1)
		go func() {
			body, _ := io.ReadAll(master)
			shown <- string(body)
		}()
		// The shell leads the session, as a client does that starts the owner.
		client, process := owner.start(t, func(process *exec.Cmd) {
			process.Args = append([]string{"sh", "-c", `"$@"; exit $?`, "sh", process.Path}, process.Args[1:]...)
			process.Path, process.Stderr = "/bin/sh", terminal
			process.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 2}
		})
		_ = terminal.Close()
		limit := time.AfterFunc(20*time.Second, func() {
			_ = exec.Command("pkill", "-KILL", "-s", strconv.Itoa(process.Process.Pid)).Run()
		})
		defer limit.Stop()
		client.ready(client.plan("add", label), 5)
		client.bytes("value")
		code := client.finish()
		return code, <-shown
	}
	if code, shown := add("stored"); code != "" || !strings.Contains(shown, "added credential") {
		t.Fatalf("code %q, terminal %q", code, shown)
	}
	key := filepath.Join(owner.keys, "identity", "signing_ed25519")
	if output, err := exec.Command("ssh-keygen", "-q", "-p", "-P", "", "-N", "secret", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	if code, shown := add("locked"); code == "" || strings.Contains(shown, "assphrase") {
		t.Fatalf("code %q, terminal %q", code, shown)
	}
	requireValues(t, owner, "value")
}

// The engine of an installed release reads its root through a descriptor of this
// process, so every inspection comes before the protection, and the protection
// before the owner asks for the value.
func TestProtectedInputInspectsTheReleaseBeforeItsProtection(t *testing.T) {
	owner := newInputOwner(t)
	calls, _, _ := owner.installedRelease(t)
	client, process := owner.process(t, 0)
	plan := client.plan("add", "installed")
	planned := strings.Count(string(mustReadCLIFile(t, calls)), fmt.Sprintf("/proc/%d/fd/", process.Process.Pid))
	client.ready(plan, 5)
	limits := string(mustReadCLIFile(t, fmt.Sprintf("/proc/%d/limits", process.Process.Pid)))
	if _, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", process.Process.Pid)); !errors.Is(err, os.ErrPermission) ||
		!strings.Contains(strings.Join(strings.Fields(limits), " "), "Max core file size 0 0 ") {
		t.Fatalf("the owner asked for the value unprotected: %v\n%s", err, limits)
	}
	admitted := string(mustReadCLIFile(t, calls))
	if planned == 0 || strings.Count(admitted, "/proc/") <= planned {
		t.Fatalf("the engine ran %d time(s) for the plan, then in all:\n%s", planned, admitted)
	}
	client.bytes("value")
	if code := client.finish(); code != "" {
		t.Fatalf("%s; stderr %s", code, client.stderr.String())
	}
	if all := string(mustReadCLIFile(t, calls)); all != admitted {
		t.Fatalf("an engine ran after input.ready:\n%s", all)
	}
	requireValues(t, owner, "value")
}

// A value sent together with the confirmation stays in the pipe until the
// process is protected.
func TestProtectedInputLeavesAnEarlyValueInThePipe(t *testing.T) {
	owner := newInputOwner(t)
	client := owner.serve(t)
	plan := client.plan("add", "early")
	waiting := -1
	defer func(protect func() error) { protectProcess = protect }(protectProcess)
	protect := protectProcess
	protectProcess = func() error {
		connection, err := client.stdin.SyscallConn()
		if err == nil {
			err = connection.Control(func(descriptor uintptr) { waiting, _ = unix.IoctlGetInt(int(descriptor), unix.TIOCINQ) })
		}
		return errors.Join(err, protect())
	}
	value := strings.Repeat("early", 600)
	var sent bytes.Buffer
	codec := client.codec
	client.codec = rpc.NewCodec(nil, &sent)
	client.confirm(plan, len(value))
	client.codec = codec
	client.bytes(sent.String() + value)
	if event := client.read(); event.Event != rpc.EventInputReady {
		t.Fatalf("want input.ready, got %+v", event)
	}
	if code := client.finish(); code != "" {
		t.Fatalf("%s; stderr %s", code, client.stderr.String())
	}
	if waiting != len(value) {
		t.Fatalf("%d of %d bytes were still in the pipe when the process was protected", waiting, len(value))
	}
	requireValues(t, owner, value)
}

// Both refusals of a transfer leave nothing of it in the buffer it filled.
func TestProtectedInputClearsARefusedTransfer(t *testing.T) {
	for _, sent := range []string{"four", "value and more"} {
		reader := &keepingReader{Reader: strings.NewReader(sent)}
		if _, err := newProtectedInput(t.Context()).receive(rpc.NewStreamCodec(reader, io.Discard), 5); err == nil {
			t.Fatalf("%q was accepted", sent)
		}
		if len(reader.buffer) != 6 || !bytes.Equal(reader.buffer, make([]byte, 6)) {
			t.Fatalf("%q left %q", sent, reader.buffer)
		}
	}
}

// keepingReader keeps the first buffer it was given.
type keepingReader struct {
	io.Reader
	buffer []byte
}

func (reader *keepingReader) Read(buffer []byte) (int, error) {
	if reader.buffer == nil {
		reader.buffer = buffer
	}
	return reader.Reader.Read(buffer)
}

// An update that starts, goes on or completes while the client sends makes the
// admission stale: the write compares the release history under the owner lock.
func TestProtectedInputRefusesAnUpdateWhileTheClientSends(t *testing.T) {
	for _, state := range []string{"unfinished", "completed", "under the owner lock"} {
		t.Run(state, func(t *testing.T) {
			owner := newInputOwner(t)
			_, journal, changed := owner.installedRelease(t)
			if state == "completed" {
				changed = bytes.ReplaceAll(mustReadCLIFile(t, journal), []byte("tx-0123456789abcdef"), []byte("tx-fedcba9876543210"))
			}
			client, _ := owner.process(t, 0)
			client.ready(client.plan("add", "late"), 5)
			client.bytes("valu")
			release := func() {}
			if state == "under the owner lock" {
				var err error
				if _, release, err = uninstall.OwnerLock(t.Context(), owner.fixture.DataHome, nil); err != nil {
					t.Fatal(err)
				}
				client.bytes("e")
				time.Sleep(200 * time.Millisecond)
			}
			testkit.WriteFile(t, journal, changed, 0o600)
			release()
			if state != "under the owner lock" {
				client.bytes("e")
			}
			if code := client.finish(); code != rpc.CodePlanStale {
				t.Fatalf("got %q; stderr %s", code, client.stderr.String())
			}
			requireValues(t, owner)
		})
	}
}

// Without its protection, or for a repair, the owner never asks for the value.
func TestProtectedInputRefusesBeforeItAsks(t *testing.T) {
	owner := newInputOwner(t)
	func() {
		defer func(protect func() error) { protectProcess = protect }(protectProcess)
		protectProcess = func() error { return errors.New("refused by the kernel") }
		client := owner.serve(t)
		client.confirm(client.plan("add", "unprotected"), 5)
		if code := client.finish(); code != rpc.CodeInternal {
			t.Fatalf("got %q", code)
		}
	}()

	owner.installedRelease(t)
	program := owner.fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	defer handler.closePlans()
	source := filepath.Join(testkit.TempDir(t), "value")
	testkit.WriteFile(t, source, []byte("value"), 0o600)
	call := rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "input-1",
		Params: json.RawMessage(`{"command":"keys","arguments":["import","` + source + `"],"exact":true}`)}
	result, err := handler.Handle(t.Context(), call, nil)
	if err != nil {
		t.Fatal(err)
	}
	history, err := handler.plans["input-1"].CLI.readReleaseHistory()
	if err != nil {
		t.Fatal(err)
	}
	handler.plans["input-1"].gateRecord = &gateAdmission{kind: admissionRepair, history: *history}
	handler.input = newProtectedInput(t.Context())
	handler.stream = handler.input
	handler.input.obtain = func() error { t.Error("a repair asked for the value"); return errors.New("asked") }
	call.Method, call.Params = rpc.MethodOperationExecute, json.RawMessage(`{"confirmed":true,"digest":"`+result.(appoperation.ExactPlan).Digest+`"}`)
	if _, err := handler.Handle(t.Context(), call, nil); rpc.FaultOf(t.Context(), err).Code != rpc.CodeMutationGateFailed {
		t.Fatalf("a repair: %v", err)
	}
	requireValues(t, owner)
}

func TestProtectedInputAdmitsOnlyFormsThatReadIt(t *testing.T) {
	owner := newInputOwner(t)
	for _, test := range []struct {
		command   string
		arguments []string
		inexact   bool
		want      rpc.ErrorCode
	}{
		{command: "keys", arguments: []string{"add", "x", "--file", "/tmp/value"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "keys", arguments: []string{"import", "/tmp/value"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "keys", arguments: []string{"revoke", "x"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "keys", arguments: []string{"resolve", "x", "--rotate", "--choose", "y"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "keys", arguments: []string{"list"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "config", arguments: []string{"set", "SSH_PORT", "2224"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "profile", arguments: []string{"enable", "x"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "profile", arguments: []string{"setup", "x"}, want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "start", want: rpc.CodeInteractiveOrPayloadCommand},
		{command: "status", want: rpc.CodeCommandNotMutating},
		{command: "_keys-exchange", arguments: []string{"identity"}, want: rpc.CodeCommandNotFound},
		{command: "keys", arguments: []string{"add", "x"}, inexact: true, want: rpc.CodeExactPlanRequired},
	} {
		client := owner.serve(t)
		client.send(rpc.MethodOperationPlan, map[string]any{"command": test.command, "arguments": append([]string{}, test.arguments...), "exact": !test.inexact})
		if code := client.finish(); code != test.want {
			t.Errorf("%s %v: got %q, want %q", test.command, test.arguments, code, test.want)
		}
	}
	program := owner.fixture.New(Options{})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	limited := &rpcHandler{cli: program, loaded: loaded, ownerServicesOnly: true, input: newProtectedInput(t.Context())}
	if _, _, fault := limited.admitPlanForm("keys", []string{"add", "x"}, true); fault == nil || fault.Code != rpc.CodeOwnerConfigurationInvalid {
		t.Errorf("owner-services session: %v", fault)
	}
	single := &rpcHandler{cli: program, loaded: loaded, input: newProtectedInput(t.Context())}
	if _, _, fault := single.admitPlanForm("keys", []string{"add", "x"}, false); fault == nil || fault.Code != rpc.CodeExactPlanRequired {
		t.Errorf("an inexact plan of protected input: %v", fault)
	}
	session := &rpcHandler{cli: program, loaded: loaded}
	for _, arguments := range [][]string{{"add", "x"}, {"rotate", "x"}, {"resolve", "x", "--rotate"}, {"import", "/tmp/value", "--dry-run"}} {
		if _, _, fault := session.admitPlanForm("keys", arguments, true); fault == nil || fault.Code != rpc.CodeInteractiveOrPayloadCommand {
			t.Errorf("RPC session %v: %v", arguments, fault)
		}
	}
	if _, _, fault := session.admitPlanForm("profile", []string{"setup", "x", "--field", "a=1"}, true); fault == nil || fault.Code != rpc.CodeInteractiveOrPayloadCommand {
		t.Errorf("RPC session profile setup: %v", fault)
	}
	announced := rpc.Call{Method: rpc.MethodOperationExecute, OperationID: "x", Params: json.RawMessage(`{"confirmed":true,"inputBytes":1}`)}
	if _, err := session.Handle(t.Context(), announced, nil); rpc.FaultOf(t.Context(), err).Code != rpc.CodeInvalidParams {
		t.Errorf("an RPC session accepted announced bytes: %v", err)
	}
	requireValues(t, owner)
}

// An RPC session plans a value from a file of the owner like any operation.
func TestRPCSessionStoresOwnerFiles(t *testing.T) {
	owner := newInputOwner(t)
	source := filepath.Join(testkit.TempDir(t), "value")
	testkit.WriteFile(t, source, []byte("from a file\n"), 0o600)
	program := owner.fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	defer handler.closePlans()
	run := func(id string, change bool, arguments ...string) error {
		params, _ := json.Marshal(map[string]any{"command": "keys", "arguments": arguments, "exact": true, "stepSchema": 1})
		result, err := handler.Handle(t.Context(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: id, Params: params}, nil)
		if err != nil {
			return err
		}
		if arguments[0] == "import" && !strings.Contains(strings.Join(result.(appoperation.ExactPlan).Plan.Consequences, "\n"), "/"+filepath.Base(arguments[1])+`" as `) {
			t.Fatalf("the plan does not name the source: %q", result.(appoperation.ExactPlan).Plan.Consequences)
		}
		if change {
			testkit.WriteFile(t, source, []byte("changed"), 0o600)
		}
		params, _ = json.Marshal(map[string]any{"confirmed": true, "digest": result.(appoperation.ExactPlan).Digest})
		_, err = handler.Handle(t.Context(), rpc.Call{Method: rpc.MethodOperationExecute, OperationID: id, Params: params}, nil)
		return err
	}
	for id, arguments := range map[string][]string{"a": {"import", source, "--label", "imported"}, "b": {"add", "added", "--file", source}} {
		if err := run(id, false, arguments...); err != nil {
			t.Fatalf("%v: %v", arguments, err)
		}
	}
	long := filepath.Join(testkit.TempDir(t), strings.Repeat("d", 250), strings.Repeat("d", 250), "long-value")
	if err := os.MkdirAll(filepath.Dir(long), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, long, []byte("long"), 0o600)
	if err := run("long", false, "import", long, "--label", "long"); err != nil {
		t.Fatalf("a long source path: %v", err)
	}
	if err := run("c", true, "import", source, "--label", "late"); rpc.FaultOf(t.Context(), err).Code != rpc.CodePlanStale {
		t.Fatalf("a changed source file: %v", err)
	}
	if err := run("d", false, "import", source, "--dry-run"); err == nil {
		t.Fatal("a dry run was planned")
	}
	requireValues(t, owner, "from a file\n", "from a file\n", "long")
}

// The value reaches the ledger and nothing else, on success and on failure.
func TestProtectedInputNeverLeaksTheValue(t *testing.T) {
	owner := newInputOwner(t)
	owner.fixture.Environment = slices.DeleteFunc(slices.Clone(owner.fixture.Environment), func(assignment string) bool {
		return strings.HasPrefix(assignment, "SUBYARD_NO_AUDIT=")
	})
	const marker = "marker-value-0123456789"
	forms := []string{marker, base64.StdEncoding.EncodeToString([]byte(marker))}
	var seen strings.Builder
	run := func(label string, act func(*inputClient, inputPlan), want rpc.ErrorCode) {
		client := owner.serve(t)
		act(client, client.plan("add", label))
		if code := client.finish(); code != want {
			t.Fatalf("%s: got %q, want %q", label, code, want)
		}
		seen.WriteString(client.stdout.String() + client.stderr.String())
	}
	send := func(value string) func(*inputClient, inputPlan) {
		return func(client *inputClient, plan inputPlan) {
			client.ready(plan, len(marker))
			client.bytes(value)
		}
	}
	misplaced := owner.serve(t)
	misplaced.send(rpc.MethodOperationPlan, map[string]any{"command": "keys", "exact": true, marker: "x"})
	if code := misplaced.finish(); code != rpc.CodeInvalidParams {
		t.Fatalf("misplaced value: %q", code)
	}
	seen.WriteString(misplaced.stdout.String() + misplaced.stderr.String())
	run("stored", send(marker), "")
	run("extra", send(marker+marker), rpc.CodeInvalidParams)
	testkit.WriteFile(t, owner.broken, nil, 0o600)
	run("broken", send(marker), rpc.CodeOperationFailed)
	seen.Write(mustReadCLIFile(t, owner.calls))
	history, err := exec.Command("git", "-C", filepath.Join(owner.keys, "shared"), "log", "--format=%B%an%ae").Output()
	if err != nil {
		t.Fatal(err)
	}
	seen.Write(history)
	files, logged := 0, false
	if err := filepath.WalkDir(owner.fixture.Home, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			files++
			logged = logged || entry.Name() == "rpc-errors.log" && strings.Contains(string(mustReadCLIFile(t, path)), "plan takes command")
			seen.Write(mustReadCLIFile(t, path))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !logged || !strings.Contains(seen.String(), "sops fixture failed") || !strings.Contains(seen.String(), "encrypt --age") {
		t.Fatalf("the fixture recorded too little: %d files", files)
	}
	for _, form := range forms {
		if strings.Contains(seen.String(), form) {
			t.Fatal("the value appeared outside the ledger")
		}
	}
	requireValues(t, owner, marker)
}
