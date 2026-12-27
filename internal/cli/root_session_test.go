package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

const testRootServer = "SUBYARD_TEST_ROOT_SERVER"

// rootRPCStep has one root stage: a real script that makes the file "applied".
type rootRPCStep struct{ rootPlatformFixture }

func (fixture rootRPCStep) ApplyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	if stage == ports.ReconcileStageProject {
		return childwork.RunScript(ctx, exec.Command("bash", "-c", os.Getenv("TEST_STEP")))
	}
	return fixture.rootPlatformFixture.ApplyStage(ctx, stage)
}

func (fixture rootRPCStep) CheckStage(ctx context.Context, stage ports.ReconcileStageID) (bool, error) {
	if stage == ports.ReconcileStageProject {
		_, err := os.Stat(filepath.Join(os.Getenv("TEST_STATE"), "applied"))
		return err == nil, nil
	}
	return fixture.rootPlatformFixture.CheckStage(ctx, stage)
}

func (fixture rootRPCStep) VerifyStage(ctx context.Context, stage ports.ReconcileStageID) (bool, error) {
	return fixture.CheckStage(ctx, stage)
}

// runRootTestServer is the engine of these tests: a real process behind `rpc`.
func runRootTestServer(root string) int {
	for name, value := range map[string]*time.Duration{"TEST_ASK": &rootAskTimeout, "TEST_REFRESH": &rootRefreshInterval} {
		if text := os.Getenv(name); text != "" {
			*value, _ = time.ParseDuration(text)
		}
	}
	platform := convergedRootPlatform()
	platform.root[ports.ReconcileStageProject] = "create the project"
	ctx, stop := childwork.NotifyContext(context.Background())
	defer stop()
	program, err := New(Options{RepositoryRoot: root, Program: "yard", Arguments: os.Args[1:], Environment: os.Environ(),
		WorkingDir: root, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, InitPlatform: rootRPCStep{platform}, Native: defaultNativePorts})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	program.effectiveUID = func() int { return 1000 }
	return program.Run(ctx)
}

// fakeRootCommand remembers an authorization as the real one does: for the session of
// a terminal, or for the parent process where there is no terminal.
const fakeRootCommand = `#!/bin/bash
stat=$(</proc/$$/stat); stat=(${stat##*) }); session=${stat[3]} terminal=${stat[4]}
tr '\0' '\n' < /proc/$$/environ >> "$TEST_STATE/environment"
echo "$*|parent=${stat[1]}|group=$((stat[2] == $$))|session=$session|terminal=$terminal" >> "$TEST_STATE/calls"
ticket=$TEST_STATE/ticket.$session.$terminal
[ "$terminal" != 0 ] || ticket=$TEST_STATE/ticket.parent.$PPID
[ -z "$TEST_GLOBAL" ] || ticket=$TEST_STATE/ticket.global
case "$*" in
  '-A -v') for try in 1 2 3; do
      password=$("$SUDO_ASKPASS" "${TEST_QUESTION:-$SUDO_PROMPT}") && [ -n "$password" ] || exit 1
      while [ -e "$TEST_STATE/hold" ]; do echo $session > "$TEST_STATE/held"; sleep 0.02; done
      right=secret; [ ! -e "$TEST_STATE/password" ] || right=$(<"$TEST_STATE/password")
      [ "$password" != "$right" ] || { [ -n "$TEST_FORGETS" ] || : > "$ticket"; exit 0; }
    done; exit 1 ;;
  -k) rm -f "$ticket" ;;
  '-n true' | '-n -v' | '-n -- '*) [ -e "$ticket" ] || exit 1
    [ "$2" != -- ] || "${@:3}" ;;
  *) echo "a call that can prompt" >> "$TEST_STATE/calls"; exit 1 ;;
esac
`

// stubbornDialog ignores every signal it can.
const stubbornDialog = `trap '' HUP INT TERM; echo $$ > "$TEST_STATE/dialog.new"; mv "$TEST_STATE/dialog.new" "$TEST_STATE/dialog"; while :; do sleep 0.05; done`

type rootClient struct {
	t       *testing.T
	home    string
	state   string
	command *exec.Cmd
	input   io.WriteCloser
	output  io.ReadCloser
	codec   *rpc.Codec
}

// startRootClient starts a server without a controlling terminal, as a desktop client does.
func startRootClient(t *testing.T, askpass string, environment ...string) *rootClient {
	t.Helper()
	client := newRootClient(t, "--stdio", askpass, environment...)
	client.command.Stderr = os.Stderr
	var err error
	if client.input, err = client.command.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if client.output, err = client.command.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := client.command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.input.Close(); _ = client.command.Wait() })
	client.codec = rpc.NewCodec(client.output, client.input)
	client.send(rpc.Request{ID: "negotiate", Method: rpc.MethodRpcNegotiate, Params: json.RawMessage(`{}`)})
	client.receive("negotiate")
	return client
}

// newRootClient prepares the server process of one rpc form.
func newRootClient(t *testing.T, form, askpass string, environment ...string) *rootClient {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root needs no authorization")
	}
	fixture := newFixture(t, withWorkingDir(""))
	// An operation that creates these ends its session.
	if err := errors.Join(os.MkdirAll(fixture.DataHome, 0o700), os.MkdirAll(fixture.ConfigHome, 0o700)); err != nil {
		t.Fatal(err)
	}
	client := &rootClient{t: t, home: filepath.Dir(fixture.Home), state: testkit.TempDir(t)}
	testkit.WriteFile(t, filepath.Join(fixture.Bin, "sudo"), []byte(fakeRootCommand), 0o700)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client.command = exec.Command(executable, "rpc", form)
	client.command.Env = append(os.Environ(), fixture.Environment...)
	client.command.Env = append(client.command.Env, "SSH_CONNECTION=", "PATH="+fixture.Bin+":"+os.Getenv("PATH"), testRootServer+"="+fixture.Root,
		"TEST_STATE="+client.state, `TEST_STEP=sh -c 'sudo -n -- touch "$TEST_STATE/applied"'`)
	if askpass != "" {
		program := filepath.Join(fixture.Bin, "askpass")
		testkit.WriteFile(t, program, []byte("#!/bin/bash\necho asked >> \"$TEST_STATE/asked\"\n"+askpass+"\n"), 0o700)
		client.command.Env = append(client.command.Env, "SUDO_ASKPASS="+program)
	}
	client.command.Env = append(client.command.Env, environment...)
	client.command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return client
}

func (client *rootClient) send(request rpc.Request) {
	client.t.Helper()
	request.Version = 1
	if request.Type == "" {
		request.Type = "request"
	}
	if err := client.codec.Write(request); err != nil {
		client.t.Fatal(err)
	}
}

func (client *rootClient) receive(id string) rpc.Response {
	client.t.Helper()
	for {
		response, err := client.codec.ReadResponse()
		if err != nil {
			client.t.Fatalf("no response to %s: %v", id, err)
		}
		if response.Type == "response" && response.ID == id {
			return response
		}
	}
}

func (client *rootClient) plan(operation string) domain.PlanPrivilege {
	client.t.Helper()
	client.send(rpc.Request{ID: "plan-" + operation, OperationID: operation, Method: rpc.MethodOperationPlan,
		Params: json.RawMessage(`{"command":"init","arguments":[]}`)})
	response := client.receive("plan-" + operation)
	payload, _ := json.Marshal(response.Result)
	var plan domain.OperationPlan
	if err := json.Unmarshal(payload, &plan); err != nil || response.Error != nil || plan.Privilege == nil {
		client.t.Fatalf("plan = %s %+v %v", payload, response.Error, err)
	}
	return *plan.Privilege
}

func (client *rootClient) execute(operation string) {
	client.t.Helper()
	client.send(rpc.Request{ID: "execute-" + operation, OperationID: operation, Method: rpc.MethodOperationExecute,
		Params: json.RawMessage(`{"confirmed":true}`)})
}

func (client *rootClient) refusal(operation string) string {
	client.t.Helper()
	client.execute(operation)
	response := client.receive("execute-" + operation)
	if response.Error == nil {
		return ""
	}
	if len(response.Error.Data) == 0 {
		client.t.Fatalf("error = %+v", response.Error)
	}
	data := decodeErrorData(client.t, response.Error)
	if len(data.Refusals) != 1 {
		client.t.Fatalf("error = %+v", response.Error)
	}
	return data.Refusals[0].Code
}

func (client *rootClient) lines(name string) []string {
	body, err := os.ReadFile(filepath.Join(client.state, name))
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(body)), "\n")
}

// ended fails if an authorization is left, its withdrawal is not the last call, a call
// could prompt, or one ran outside the session of the private terminal.
func (client *rootClient) ended() {
	client.t.Helper()
	if tickets, _ := filepath.Glob(filepath.Join(client.state, "ticket.*")); len(tickets) != 0 {
		client.t.Errorf("the authorization stayed: %v", tickets)
	}
	calls := client.lines("calls")
	if !strings.HasPrefix(calls[len(calls)-1], "-k|") {
		client.t.Errorf("the withdrawal is not the last call: %v", calls)
	}
	_, session, _ := strings.Cut(calls[0], "|session=")
	for _, call := range calls {
		if !strings.HasSuffix(call, "|session="+session) || strings.HasSuffix(call, "|terminal=0") {
			client.t.Errorf("a root call left the session of the private terminal: %v", calls)
		}
	}
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still waiting for " + what)
		}
	}
}

func (client *rootClient) dialog() (gone func() bool) {
	client.t.Helper()
	eventually(client.t, "the dialog", func() bool { return client.lines("dialog") != nil })
	process := client.lines("dialog")[0]
	return func() bool {
		body, err := os.ReadFile("/proc/" + process + "/stat")
		return err != nil || strings.Contains(string(body), ") Z ")
	}
}

func TestAskpassAnswersOncePerOperation(t *testing.T) {
	client := startRootClient(t, "echo secret")
	for operation, name := range []string{"first", "second"} {
		if privilege := client.plan(name); privilege.Authorization != "prompt" || privilege.Reason != "" {
			t.Fatalf("privilege = %+v", privilege)
		}
		if asked := len(client.lines("asked")); asked != operation {
			t.Fatalf("planning asked: %d", asked)
		}
		if code := client.refusal(name); code != "" {
			t.Fatal(code)
		}
		if asked := len(client.lines("asked")); asked != operation+1 {
			t.Fatalf("asked %d times in %d operations", asked, operation+1)
		}
		if err := os.Remove(filepath.Join(client.state, "applied")); err != nil {
			t.Fatal(err)
		}
		client.ended()
	}
	calls := client.lines("calls")
	index := slices.IndexFunc(calls, func(call string) bool { return strings.HasPrefix(call, "-A -v|") })
	if !strings.Contains(calls[index], "|group=1|") || !strings.HasPrefix(calls[index+1], "-n true|") {
		t.Fatalf("the request has no group of its own or no check after it: %v", calls)
	}
}

// The operator's own authorization is neither extended nor withdrawn.
func TestAskpassLeavesAnotherAuthorizationAlone(t *testing.T) {
	client := startRootClient(t, "echo secret", "TEST_GLOBAL=1", "TEST_REFRESH=20ms", `TEST_STEP=sleep 0.2; sudo -n -- touch "$TEST_STATE/applied"`)
	testkit.WriteFile(t, filepath.Join(client.state, "ticket.global"), nil, 0o600)
	if privilege := client.plan("borrowed"); privilege.Authorization != "ready" {
		t.Errorf("privilege = %+v", privilege)
	}
	if code := client.refusal("borrowed"); code != "" {
		t.Fatal(code)
	}
	for _, call := range client.lines("calls") {
		if !strings.HasPrefix(call, "-n true|") && !strings.HasPrefix(call, "-n -- ") {
			t.Errorf("the session changed the operator's authorization: %s", call)
		}
	}
}

// The login profile of a host exports the variable for its own desktop.
func TestSSHSessionNeverOpensADialog(t *testing.T) {
	client := startRootClient(t, "echo secret", "SSH_CONNECTION=192.0.2.1 40000 192.0.2.2 22")
	if privilege := client.plan("remote"); privilege.Authorization != "unavailable" || privilege.Reason != "no-helper" {
		t.Errorf("privilege = %+v", privilege)
	}
	if code := client.refusal("remote"); code != rootAuthorizationUnavailable || client.lines("asked") != nil {
		t.Errorf("refusal = %q, asked %v", code, client.lines("asked"))
	}
}

// A variable from elsewhere must not make the server take over that terminal.
func TestForeignRootTerminalIsRefused(t *testing.T) {
	_, terminal := testkit.OpenTerminal(t)
	fixture := newFixture(t)
	program := fixture.New(Options{Environment: append(fixture.Environment, envRootTerminal+"="+terminal.Name()), Stdin: strings.NewReader("")})
	if code := program.serveRPC(context.Background(), "", []string{"--stdio"}); code != 2 {
		t.Errorf("exit = %d", code)
	}
}

// Answers that nobody reads must not fill the terminal.
func TestPrivateTerminalNeverBlocksItsWriters(t *testing.T) {
	master, terminal := testkit.OpenTerminal(t)
	go refusePrompts(master, terminal)
	written := make(chan error, 1)
	go func() {
		var err error
		prompt := bytes.Repeat([]byte{'x'}, 4096)
		for count := 0; count < 40000 && err == nil; count++ {
			_, err = terminal.Write(prompt)
		}
		written <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("a writer is blocked")
	}
}

// rootOperations returns a session's CLI, whose authorization is the returned file, and
// a function for one more operation of it. The dialog of the operation "refused" fails.
func rootOperations(t *testing.T) (*CLI, string, func(string) *CLI) {
	fixture := newFixture(t, withCommands("sudo"))
	ticket, askpass := filepath.Join(fixture.Root, "ticket"), filepath.Join(fixture.Root, "askpass")
	testkit.WriteFile(t, askpass, nil, 0o700)
	for arguments, script := range map[string]string{
		"-n true": `[ -e "` + ticket + `" ]`,
		"-A -v":   `[ "$SUBYARD_OPERATION_ID" != refused ] && : > "` + ticket + `"`,
		"-k":      `rm -f "` + ticket + `"`,
	} {
		fixture.Exec().On(testkit.Match{Tool: "sudo", Args: strings.Fields(arguments)}, testkit.Reply{Script: script})
	}
	program := asRootless(fixture.New(Options{Environment: append(fixture.Environment, "SUDO_ASKPASS="+askpass,
		"SUBYARD_ROOT_TERMINAL=/dev/pts/0")}), false)
	return program, ticket, program.rpcOperation
}

// What the start of an operation finds is the operator's. All else ends with it: a
// migration child asks in its own process, unseen by the server.
func TestOperationEndsWhatWasObtainedInIt(t *testing.T) {
	for _, test := range []struct {
		name            string
		before          bool
		during          func(t *testing.T, operation *CLI, ticket string)
		stays, borrowed bool
	}{
		{name: "available before", before: true, stays: true},
		{name: "obtained by a child", borrowed: true, during: func(t *testing.T, _ *CLI, ticket string) {
			testkit.WriteFile(t, ticket, nil, 0o600)
		}},
		{name: "lapsed before the dialog", before: true, borrowed: true, during: func(t *testing.T, operation *CLI, ticket string) {
			if err := errors.Join(os.Remove(ticket), operation.askBeforeHostRestart(context.Background(), "restart a yard")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, ticket, start := rootOperations(t)
			if test.before {
				testkit.WriteFile(t, ticket, nil, 0o600)
			}
			operation := start("one")
			finish := session.rootSession.execute(context.Background(), operation)
			if test.during != nil {
				test.during(t, operation, ticket)
			}
			state, _ := session.rootAuthorization(context.Background())
			if want := map[bool]string{true: domain.RootAuthorizationPrompt, false: domain.RootAuthorizationReady}[test.borrowed]; state != want {
				t.Errorf("a plan during the operation says %s", state)
			}
			finish()
			if _, err := os.Stat(ticket); (err == nil) != test.stays {
				t.Errorf("after the operation: %v", err)
			}
		})
	}
}

func TestOverlappingOperationsShareTheAuthorization(t *testing.T) {
	ctx := context.Background()
	session, ticket, start := rootOperations(t)
	refused, other := start("refused"), start("other")
	finishRefused, finishOther := session.rootSession.execute(ctx, refused), session.rootSession.execute(ctx, other)
	if data, ok := rootRefusalData(refused.askBeforeHostRestart(ctx, "restart a yard")); !ok || data.Refusals[0].Code != rootAuthorizationFailed {
		t.Fatalf("refusal = %+v", data)
	}
	if session.rootSession.refusal("refused") == nil {
		t.Error("the refusal is forgotten while its operation executes")
	}
	finishRefused()
	if err := session.rootSession.refusal("refused"); err != nil {
		t.Errorf("the refusal outlived its operation: %v", err)
	}
	if err := other.askBeforeHostRestart(ctx, "restart a yard"); err != nil {
		t.Fatal(err)
	}
	finishThird := session.rootSession.execute(ctx, start("third"))
	finishOther()
	if _, err := os.Stat(ticket); err != nil {
		t.Errorf("the authorization ended before the last operation: %v", err)
	}
	if state, _ := session.rootAuthorization(ctx); state != domain.RootAuthorizationPrompt {
		t.Errorf("a plan during the last operation says %s", state)
	}
	finishThird()
	if _, err := os.Stat(ticket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the authorization stayed: %v", err)
	}
}

// One refused dialog is enough for an operation that needs root for several yards.
func TestRefusedOperationAsksOnce(t *testing.T) {
	fixture := newFixture(t, withCommands("sudo"))
	asked := filepath.Join(fixture.Root, "asked")
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Script: "exit 1"})
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-A", "-v"}}, testkit.Reply{Script: `echo >> "` + asked + `"; exit 1`})
	askpass := filepath.Join(fixture.Root, "askpass")
	testkit.WriteFile(t, askpass, nil, 0o700)
	program := asRootless(fixture.New(Options{Environment: append(fixture.Environment, "SUDO_ASKPASS="+askpass,
		"SUBYARD_ROOT_TERMINAL=/dev/pts/0", "SUBYARD_INTERNAL_MIGRATION_CHILD=1")}), true)
	for operation, id := range []string{"first", "second"} {
		program.setOperationID(id)
		for range 3 {
			data, ok := rootRefusalData(program.askBeforeHostRestart(context.Background(), "restart a yard"))
			if !ok || data.Refusals[0].Code != rootAuthorizationFailed {
				t.Fatalf("refusal = %+v", data)
			}
		}
		if body, err := os.ReadFile(asked); err != nil || len(body) != operation+1 {
			t.Errorf("%d operations asked %d times (%v)", operation+1, len(body), err)
		}
	}
}

func TestAskpassEndsWithAFailedOperation(t *testing.T) {
	client := startRootClient(t, "echo secret", "TEST_STEP=exit 7")
	client.plan("failing")
	client.execute("failing")
	if response := client.receive("execute-failing"); response.Error == nil {
		t.Fatal("the step did not fail")
	}
	client.ended()
}

func TestAskpassRefusalsChangeNothing(t *testing.T) {
	for _, test := range []struct {
		name, askpass, environment string
		code, reason               string
		asked                      int
	}{
		{name: "wrong password", askpass: "echo wrong", code: rootAuthorizationFailed, asked: 3},
		{name: "cancelled dialog", askpass: "exit 1", code: rootAuthorizationFailed, asked: 1},
		{name: "a policy that forgets", askpass: "echo secret", environment: "TEST_FORGETS=1", code: rootAuthorizationNotSessionWide, asked: 1},
		{name: "nobody answers", askpass: stubbornDialog, environment: "TEST_ASK=300ms", code: rootAuthorizationTimedOut, asked: 1},
		{name: "relative path", askpass: "echo secret", environment: "SUDO_ASKPASS=askpass", code: rootAuthorizationUnavailable, reason: "unsafe-helper"},
		{name: "missing program", askpass: "echo secret", environment: "SUDO_ASKPASS=/nonexistent/askpass", code: rootAuthorizationUnavailable, reason: "unsafe-helper"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := startRootClient(t, test.askpass, test.environment)
			if privilege := client.plan("refused"); privilege.Reason != test.reason ||
				privilege.Authorization != map[bool]string{true: "prompt", false: "unavailable"}[test.reason == ""] {
				t.Errorf("privilege = %+v", privilege)
			}
			if code := client.refusal("refused"); code != test.code {
				t.Errorf("refusal = %q", code)
			}
			// A new operation asks again, also under the same id.
			client.plan("refused")
			if code := client.refusal("refused"); code != test.code {
				t.Errorf("second refusal = %q", code)
			}
			if asked := len(client.lines("asked")); asked != 2*test.asked {
				t.Errorf("asked %d times in two operations", asked)
			}
			if client.lines("dialog") != nil && !client.dialog()() {
				t.Error("the dialog stayed open")
			}
			if _, err := os.Stat(filepath.Join(client.state, "applied")); !errors.Is(err, os.ErrNotExist) {
				t.Error("a refused operation changed something")
			}
			client.ended()
		})
	}
}

func TestAskpassProgramMustBeSafe(t *testing.T) {
	directory := testkit.TempDir(t)
	program := filepath.Join(directory, "askpass")
	link := filepath.Join(directory, "link")
	if err := os.Symlink(program, link); err != nil {
		t.Fatal(err)
	}
	for mode, safe := range map[os.FileMode]bool{0o700: true, 0o755: true, 0o600: false, 0o720: false, 0o702: false} {
		testkit.WriteFile(t, program, []byte("#!/bin/sh\n"), mode)
		for _, path := range []string{program, link} {
			if got, err := (&rootSession{askpass: path}).program(); (err == nil) != safe || safe && got != program {
				t.Errorf("%s %o: %q %v", path, mode, got, err)
			}
		}
	}
	if _, err := (&rootSession{askpass: directory}).program(); err == nil {
		t.Error("a directory was accepted")
	}
}

func TestSessionWithoutAskpassStaysAsItWas(t *testing.T) {
	client := startRootClient(t, "", "SUDO_ASKPASS=")
	if privilege := client.plan("refused"); privilege.Authorization != "unavailable" || privilege.Reason != "no-helper" {
		t.Errorf("privilege = %+v", privilege)
	}
	if code := client.refusal("refused"); code != rootAuthorizationUnavailable {
		t.Errorf("refusal = %q", code)
	}
	for _, call := range client.lines("calls") {
		if !strings.HasPrefix(call, "-n true|") || !strings.HasSuffix(call, fmt.Sprintf("|session=%d|terminal=0", client.command.Process.Pid)) {
			t.Errorf("root call %s", call)
		}
	}
}

func TestCancelClosesTheDialog(t *testing.T) {
	client := startRootClient(t, stubbornDialog)
	client.plan("cancelled")
	client.execute("cancelled")
	gone := client.dialog()
	client.send(rpc.Request{ID: "cancel", OperationID: "cancelled", Type: "cancel"})
	if response := client.receive("execute-cancelled"); response.Error == nil || response.Error.Code != rpc.CodeCancelled {
		t.Fatalf("cancelled operation = %+v", response)
	}
	if !gone() {
		t.Error("the dialog stayed open")
	}
	client.ended()
}

// A killed engine takes the dialog along; a client that only closed its streams left
// its accepted operation to go on, so the dialog ends in time.
func TestLostClientClosesTheDialog(t *testing.T) {
	for name, lose := range map[string]func(*rootClient) error{
		"terminated":     func(client *rootClient) error { return client.command.Process.Signal(syscall.SIGTERM) },
		"killed":         func(client *rootClient) error { return client.command.Process.Kill() },
		"closed streams": func(client *rootClient) error { return errors.Join(client.input.Close(), client.output.Close()) },
	} {
		t.Run(name, func(t *testing.T) {
			limit := "TEST_ASK="
			if name == "closed streams" {
				limit = "TEST_ASK=1s"
			}
			client := startRootClient(t, stubbornDialog, limit)
			client.plan("lost")
			client.execute("lost")
			gone := client.dialog()
			if err := lose(client); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the dialog to close", gone)
			eventually(t, "the end of the authorization", func() bool {
				calls := client.lines("calls")
				return strings.HasPrefix(calls[len(calls)-1], "-k|")
			})
		})
	}
}

func TestLongOperationKeepsTheAuthorization(t *testing.T) {
	client := startRootClient(t, "echo secret", "TEST_REFRESH=50ms",
		`TEST_STEP=until grep -q '^-n -v|' "$TEST_STATE/calls"; do sleep 0.05; done; sudo -n -- touch "$TEST_STATE/applied"`)
	client.plan("long")
	if code := client.refusal("long"); code != "" {
		t.Fatal(code)
	}
	client.ended()
}

// The engine of a new release runs inside the update's session: it asks through the
// same program and never at the private terminal.
func TestMigrationChildAsksThroughAskpass(t *testing.T) {
	for _, child := range []bool{true, false} {
		fixture := newFixture(t, withCommands("sudo"))
		granted := filepath.Join(fixture.Root, "granted")
		fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Script: `[ -e "` + granted + `" ]`})
		if child {
			fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-A", "-v"}}, testkit.Reply{Script: `: > "` + granted + `"`})
		}
		askpass := filepath.Join(fixture.Root, "askpass")
		testkit.WriteFile(t, askpass, nil, 0o700)
		environment := append(fixture.Environment, "SUDO_ASKPASS="+askpass, "SUBYARD_ROOT_TERMINAL=/dev/pts/0")
		if child {
			environment = append(environment, "SUBYARD_INTERNAL_MIGRATION_CHILD=1")
		}
		program := asRootless(fixture.New(Options{Environment: environment}), true)
		program.openTerminal = func() (*os.File, error) { t.Error("opened the private terminal"); return nil, os.ErrNotExist }
		// A migration child ends with its work; in this process its refresh would reach later tests.
		t.Cleanup(func() {
			program.rootSession.mu.Lock()
			defer program.rootSession.mu.Unlock()
			program.rootSession.stopRefresh()
		})
		err := program.prepareSudoPrivileges(context.Background(), io.Discard, 1000, "update")
		if data, _ := rootRefusalData(err); child != (err == nil) || !child && data.Refusals[0].Code != rootAuthorizationUnavailable {
			t.Errorf("migration child %t: %v", child, err)
		}
	}
}
