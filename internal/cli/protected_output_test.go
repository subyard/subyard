package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/Subyard/Subyard/internal/rpc"
	"golang.org/x/sys/unix"
)

const syntheticLink = "demo://pair?code=marker-link-0123456789"

// newLinkOwner has the resource demo, whose verb link restarts a service and
// returns syntheticLink as the file behavior of the repository says.
func newLinkOwner(t *testing.T, host string) *inputOwner {
	t.Helper()
	t.Cleanup(func() { _ = unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0) })
	fixture, _ := newResourceCommandFixture(t)
	fixture.Write("config/profiles/fixture/resources/demo.res", `COMMAND=demo
HANDLER=resources/demo/handler.sh
TITLE="Fixture service"
PROXY="demo-server DEMO_HOST DEMO_PORT tcp:127.0.0.1:6768 owner-metadata-v1 loopback-or-tailscale"
ACTION="up up yard-change reversible"
ACTION="down down yard-change reversible"
ACTION="status status read-only not-needed"
ACTION="link link external-change reversible"
PLAN_VERBS="up link down"
CLIENT="pairing-link link"
`, 0o600)
	fixture.Write("config/profiles/fixture/resources/demo/handler.sh", `#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys, time
root = pathlib.Path(os.environ['SUBYARD_REPOSITORY_ROOT'])
restarts, link = root / 'restarts', '`+syntheticLink+`'
behavior = (root / 'behavior').read_text() if (root / 'behavior').exists() else ''
mode, count = os.environ['SUBYARD_RESOURCE_MODE'], len(restarts.read_text()) if restarts.exists() else 0
if mode == 'prepare' and behavior == 'stopped':
    sys.exit('fixture service is stopped')
if mode == 'apply':
    restarts.write_text('x' * (count + 1))
    output = int(os.environ.get('SUBYARD_RESOURCE_OUTPUT_FD', '1'))
    print('fixture progress', flush=True)
    print('fixture diagnostics', file=sys.stderr)
    if behavior == 'hold':
        time.sleep(60)
    if behavior == 'background':
        subprocess.Popen(['sleep', '5'], pass_fds=[output], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if behavior == 'ignore':
        output = 1
    text = {'none': '', 'two lines': link + '\n' + link + '\n', 'long': link + 'x' * 9000 + '\n', 'space': link + ' x\n'}
    os.write(output, text.get(behavior, link + '\n').encode())
    sys.exit(1 if behavior == 'fail' else 0)
steps = json.loads(os.environ.get('SUBYARD_RESOURCE_STEPS') or '[]')
before = int(steps[0]['desired'].split(':')[1]) if steps else count
ready = count > before and behavior != 'unverified'
step = dict(id='service', target='fixture service', observed='after:%d' % before if ready else 'run:%d' % count, desired='after:%d' % before,
            decision='skip' if ready else 'apply', verify='read the restarts', consequence='restart the fixture service')
print(json.dumps(dict(schema='yard.resource-action-assessment.v2', action='link', changed=not ready,
    consequences=[] if ready else [step['consequence']], steps=[step], binding='0' * 64)))
`, 0o700)
	fixture.Environment = append(slices.DeleteFunc(slices.Clone(fixture.Environment), func(assignment string) bool {
		return strings.HasPrefix(assignment, "SUBYARD_NO_AUDIT=") || strings.HasPrefix(assignment, "PATH=")
	}), "PATH="+os.Getenv("PATH"), "ENVIRONMENT_PROFILES=fixture", "DEMO_HOST="+host, "DEMO_PORT=6768")
	return &inputOwner{fixture: fixture}
}

func (owner *inputOwner) restarts() int {
	content, _ := os.ReadFile(filepath.Join(owner.fixture.Root, "restarts"))
	return len(content)
}

func (client *inputClient) confirmLink(plan inputPlan) {
	client.t.Helper()
	client.send(rpc.MethodOperationExecute, map[string]any{"confirmed": true, "digest": plan.Digest})
}

// link reads output.ready and the raw bytes it announces.
func (client *inputClient) link() string {
	client.t.Helper()
	event := client.read()
	var data struct{ OutputBytes int }
	if err := json.Unmarshal(event.Data, &data); err != nil || event.Event != rpc.EventOutputReady || data.OutputBytes < 1 {
		client.t.Fatalf("want output.ready, got %+v; stderr %s", event, client.stderr.String())
	}
	link := make([]byte, data.OutputBytes)
	if _, err := io.ReadFull(client.codec, link); err != nil {
		client.t.Fatal(err)
	}
	return string(link)
}

// The link reaches the client as raw bytes and nothing else, on success and on
// failure, from a process of its own as a client starts it.
func TestProtectedOutputNeverLeaksTheLink(t *testing.T) {
	owner := newLinkOwner(t, "owner.tail1234.ts.net")
	var seen strings.Builder
	for index, test := range []struct {
		behavior string
		message  string // of the final response; empty for a delivered link
	}{
		{behavior: ""},
		{behavior: "background"},
		{"fail", "exited with status 1"},
		{"unverified", "did not report the approved converged postcondition"},
		{"none", "one valid link"},
		{"ignore", "one valid link"},
		{"two lines", "one valid link"},
		{"long", "one valid link"},
		{"space", "one valid link"},
	} {
		owner.fixture.Write("behavior", test.behavior)
		client, _ := owner.start(t, func(process *exec.Cmd) { process.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} })
		plan := client.planCommand("demo", "link")
		if plan.Output.MaxBytes != protectedOutputLimit || plan.Input.MaxBytes != 0 || !slices.Contains(plan.Plan.Consequences, "restart the fixture service") {
			t.Fatalf("plan %+v", plan)
		}
		client.confirmLink(plan)
		if test.message == "" {
			if link := client.link(); link != syntheticLink {
				t.Fatalf("the client received %d other bytes", len(link))
			}
		}
		response := client.read()
		code := <-client.code
		fmt.Fprintf(&seen, "%+v %v\n%s", response, response.Error, client.stderr.String())
		if test.message == "" {
			if response.Error != nil || code != 0 {
				t.Fatalf("exit %d: %v; stderr %s", code, response.Error, client.stderr.String())
			}
		} else if response.Error == nil || code != 1 || response.Error.Code != rpc.CodeOperationFailed || !strings.Contains(response.Error.Message, test.message) ||
			!strings.Contains(response.Error.Message, "state of the app is unknown; check yard -Y default status") {
			t.Errorf("%s: exit %d with %+v", test.behavior, code, response.Error)
		}
		if owner.restarts() != index+1 {
			t.Fatalf("%q: %d restarts", test.behavior, owner.restarts())
		}
	}
	recorded := false
	if err := filepath.WalkDir(owner.fixture.Root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() && entry.Name() != "handler.sh" {
			content := mustReadCLIFile(t, path)
			recorded = recorded || entry.Name() == "rpc-errors.log" && bytes.Contains(content, []byte("exited with status 1"))
			seen.Write(content)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !recorded || !strings.Contains(seen.String(), "fixture diagnostics") {
		t.Fatal("the fixture recorded too little")
	}
	if strings.Contains(seen.String(), "marker-link") {
		t.Fatal("the link appeared outside the raw bytes")
	}
}

func TestProtectedOutputEndsWithItsClient(t *testing.T) {
	owner := newLinkOwner(t, "100.64.0.10")
	client := owner.serve(t)
	plan := client.planCommand("demo", "link")
	_ = client.input.Close()
	if code := client.finish(); code != rpc.CodeCancelled || owner.restarts() != 0 {
		t.Fatalf("closed before the consent: %q after %d restarts", code, owner.restarts())
	}
	client = owner.serve(t)
	client.send(rpc.MethodOperationPlan, map[string]any{"command": "demo", "arguments": []string{"link"}, "exact": true})
	client.read()
	client.confirm(plan, 1)
	if code := client.finish(); code != rpc.CodeInvalidParams || owner.restarts() != 0 {
		t.Fatalf("announced input: %q after %d restarts", code, owner.restarts())
	}
	// A client that leaves during the restart ends it, and the answer is unknown.
	owner.fixture.Write("behavior", "hold")
	client = owner.serve(t)
	client.confirmLink(client.planCommand("demo", "link"))
	waitForFile(t, t.Context(), filepath.Join(owner.fixture.Root, "restarts"))
	_ = client.input.Close()
	response := client.read()
	if code := <-client.code; code != 1 || response.Error == nil || response.Error.Code != rpc.CodeOperationFailed ||
		!strings.Contains(response.Error.Message, "unknown") || !strings.Contains(response.Error.Message, "closed the input") {
		t.Fatalf("closed during the restart: exit %d, %+v", code, response.Error)
	}
}

func TestProtectedOutputRefusals(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", ""} {
		owner := newLinkOwner(t, host)
		owner.fixture.Write("behavior", "stopped")
		client := owner.serve(t)
		client.send(rpc.MethodOperationPlan, map[string]any{"command": "demo", "arguments": []string{"link"}, "exact": true})
		response := client.read()
		<-client.code
		// Both independent reasons are reported at once.
		if response.Error == nil || response.Error.Code != rpc.CodePlanFailed || !strings.Contains(response.Error.Message, "set DEMO_HOST") ||
			!strings.Contains(response.Error.Message, "yard -Y default demo up") || !strings.Contains(response.Error.Message, "fixture service is stopped") {
			t.Errorf("%q: %+v", host, response.Error)
		}
	}
	owner := newLinkOwner(t, "100.64.0.10")
	client := owner.serve(t)
	client.send(rpc.MethodOperationPlan, map[string]any{"command": "demo", "arguments": []string{"up"}, "exact": true})
	if code := client.finish(); code != rpc.CodeInteractiveOrPayloadCommand {
		t.Errorf("a verb without a link: %q", code)
	}
	program := owner.fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	session := &rpcHandler{cli: program, loaded: loaded}
	if _, fault := planRepair(session, "link", &rpc.Repair{Command: "demo", Arguments: []string{"link"}}); fault == nil || fault.Code != rpc.CodeInteractiveOrPayloadCommand {
		t.Errorf("an ordinary session planned the link: %v", fault)
	}
}

// In a terminal the link is the last line of standard output, also with a
// loopback address.
func TestResourceLinkInATerminal(t *testing.T) {
	owner := newLinkOwner(t, "127.0.0.1")
	run := func(want int) string {
		var stdout, stderr bytes.Buffer
		if code := owner.fixture.New(Options{Arguments: []string{"demo", "link", "--yes"}, Stdout: &stdout, Stderr: &stderr}).Run(t.Context()); code != want {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		return stdout.String()
	}
	if output := run(0); !strings.HasSuffix(output, "\n"+syntheticLink+"\n") {
		t.Fatalf("output %q", output)
	}
	owner.fixture.Write("behavior", "unverified")
	run(1)
}

// The owner of a remote yard prints the link itself; no session returns it.
func TestRemoteResourceLinkRunsOnOwner(t *testing.T) {
	owner := newLinkOwner(t, "127.0.0.1")
	environment, log := remoteOwnerFixture(t, owner.fixture)
	var stdout, stderr bytes.Buffer
	program := owner.fixture.New(Options{Arguments: []string{"-Y", "remote", "demo", "link", "--yes"}, Environment: environment, Stdout: &stdout, Stderr: &stderr})
	code := program.Run(t.Context())
	if commands := string(mustReadCLIFile(t, log)); code != 0 || strings.Contains(commands, "rpc") || !strings.HasSuffix(stdout.String(), syntheticLink+"\n") {
		t.Fatalf("code=%d owner commands=%q stdout=%q stderr=%s", code, commands, stdout.String(), stderr.String())
	}
}
