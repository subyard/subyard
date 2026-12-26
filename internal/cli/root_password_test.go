package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// passwordStep waits as a root step of the operation until the file "go" exists.
const passwordStep = `TEST_STEP=: > "$TEST_STATE/running"; while [ ! -e "$TEST_STATE/go" ]; do sleep 0.02; done; sudo -n -- touch "$TEST_STATE/applied"`

// startPasswordClient starts `rpc --root-password` as an SSH server does. The login
// profile of the host names a dialog, which must never open.
func startPasswordClient(t *testing.T, environment ...string) (*inputClient, *rootClient) {
	t.Helper()
	host := newRootClient(t, rootPasswordForm, "echo secret", append([]string{"SSH_CONNECTION=192.0.2.1 40000 192.0.2.2 22"}, environment...)...)
	client := &inputClient{t: t, code: make(chan int, 1)}
	stdin, input, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.Create(filepath.Join(host.state, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	client.input, client.output = input, output
	client.codec = rpc.NewCodec(io.TeeReader(output, &client.stdout), input)
	host.command.Stdin, host.command.Stdout, host.command.Stderr = stdin, stdout, stderr
	if err := host.command.Start(); err != nil {
		t.Fatal(err)
	}
	_, _, _ = stdin.Close(), stdout.Close(), stderr.Close()
	go func() {
		_ = host.command.Wait()
		client.code <- host.command.ProcessState.ExitCode()
	}()
	t.Cleanup(func() {
		_, _ = input.Close(), output.Close()
		if host.lines("asked") != nil {
			t.Error("the dialog of the host was opened")
		}
		if t.Failed() {
			t.Logf("calls %q\nstderr %q", host.lines("calls"), host.lines("stderr"))
		}
	})
	return client, host
}

// planInit plans the operation of the root tests, whose fixture has no complete steps.
func (client *inputClient) planInit() inputPlan {
	client.t.Helper()
	return client.planRequest(map[string]any{"command": "init", "arguments": []string{}, "exact": true})
}

// prompts counts the calls that ask for a password.
func (client *rootClient) prompts() (count int) {
	for _, call := range client.lines("calls") {
		if strings.HasPrefix(call, "-A ") {
			count++
		}
	}
	return count
}

func (client *rootClient) applied() bool {
	_, err := os.Stat(filepath.Join(client.state, "applied"))
	return err == nil
}

// refused returns the refusal code of the final response, or its error code.
func (client *inputClient) refused() string {
	client.t.Helper()
	response := client.read()
	if code := <-client.code; response.Type != "response" || response.Error == nil || code != 1 {
		client.t.Fatalf("exit %d with final frame %+v", code, response)
	}
	if len(response.Error.Data) == 0 {
		return string(response.Error.Code)
	}
	return decodeErrorData(client.t, response.Error).Refusals[0].Code
}

func TestRootPasswordAuthorizesOneOperation(t *testing.T) {
	for _, environment := range [][]string{nil, {"TEST_QUESTION=" + rootPromptRust}} {
		client, host := startPasswordClient(t, environment...)
		plan := client.planInit()
		if plan.Input.Kind != rootPasswordKind || plan.Input.MaxBytes != rootPasswordLimit || plan.Plan.Privilege.Authorization != "prompt" {
			t.Fatalf("plan = %+v %+v", plan.Input, plan.Plan.Privilege)
		}
		if host.prompts() != 0 {
			t.Fatal("planning asked")
		}
		client.ready(plan, len("secret"))
		client.bytes("secret")
		if code := client.finish(); code != "" || !host.applied() || host.prompts() != 1 {
			t.Fatalf("code %q, applied %t, %d prompts", code, host.applied(), host.prompts())
		}
		host.ended()
	}
}

func TestRootPasswordRefusalsChangeNothing(t *testing.T) {
	for name, test := range map[string]struct {
		environment string
		value       string
		want        string
	}{
		"wrong password":      {"", "wrong", rootAuthorizationFailed},
		"one-time code":       {"TEST_QUESTION=One-time code: ", "secret", rootAuthorizationFailed},
		"one-time code, rust": {"TEST_QUESTION=[sudo: authenticate] One-time code: ", "secret", rootAuthorizationFailed},
		"not remembered":      {"TEST_FORGETS=1", "secret", rootAuthorizationNotSessionWide},
		"line break":          {"", "sec\nret", string(rpc.CodeInvalidParams)},
	} {
		t.Run(name, func(t *testing.T) {
			client, host := startPasswordClient(t, test.environment)
			client.ready(client.planInit(), len(test.value))
			client.bytes(test.value)
			if code := client.refused(); code != test.want || host.applied() || host.prompts() > 1 {
				t.Fatalf("code %q, applied %t, %d prompts", code, host.applied(), host.prompts())
			}
			host.ended()
		})
	}
}

func TestRootPasswordIsAskedOnlyAfterTheConfirmation(t *testing.T) {
	for name, test := range map[string]struct {
		confirm func(*inputClient, inputPlan)
		want    string
	}{
		"wrong digest": {func(client *inputClient, plan inputPlan) {
			plan.Digest = strings.Repeat("0", 64)
			client.confirm(plan, 6)
		}, string(rpc.CodePlanBindingInvalid)},
		"too long": {func(client *inputClient, plan inputPlan) {
			client.confirm(plan, rootPasswordLimit+1)
		}, string(rpc.CodeInvalidParams)},
		"no password": {func(client *inputClient, plan inputPlan) {
			client.send(rpc.MethodOperationExecute, map[string]any{"confirmed": true, "digest": plan.Digest})
		}, rootAuthorizationUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			client, host := startPasswordClient(t)
			test.confirm(client, client.planInit())
			if code := client.refused(); code != test.want || host.applied() || host.prompts() != 0 {
				t.Fatalf("code %q, applied %t, %d prompts", code, host.applied(), host.prompts())
			}
		})
	}
}

func TestRootPasswordIsNotOfferedWithoutNeed(t *testing.T) {
	for size, want := range []rpc.ErrorCode{"", rpc.CodeInvalidParams} {
		client, host := startPasswordClient(t, "TEST_GLOBAL=1")
		testkit.WriteFile(t, filepath.Join(host.state, "ticket.global"), nil, 0o600)
		plan := client.planInit()
		if plan.Input.MaxBytes != 0 || plan.Plan.Privilege.Authorization != "ready" {
			t.Fatalf("plan = %+v %+v", plan.Input, plan.Plan.Privilege)
		}
		client.confirm(plan, size)
		if code := client.finish(); code != want || host.applied() != (want == "") || host.prompts() != 0 {
			t.Fatalf("code %q, applied %t, %d prompts", code, host.applied(), host.prompts())
		}
	}
}

// Forms that carry a value of their own stay with --protected-input.
func TestRootPasswordAdmitsWhatASessionAdmits(t *testing.T) {
	owner := newInputOwner(t)
	for arguments, want := range map[string]rpc.ErrorCode{"add x": rpc.CodeInteractiveOrPayloadCommand, "import /missing": rpc.CodePlanFailed} {
		client := owner.serveWith(t, func(ctx context.Context, program *CLI) int {
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Error(err)
				return 1
			}
			handler := &rpcHandler{cli: program, loaded: loaded}
			return program.serveProtectedInput(ctx, handler, handler, true)
		})
		client.send(rpc.MethodOperationPlan, map[string]any{"command": "keys", "arguments": strings.Fields(arguments), "exact": true, "stepSchema": 1})
		if code := client.finish(); code != want {
			t.Errorf("%s: code %q", arguments, code)
		}
	}
}

// readable reports which of the memory and descriptors of a process this account can open.
func readable(process int) (found []string) {
	for _, name := range []string{"mem", "fd/0"} {
		if file, err := os.OpenFile(fmt.Sprintf("/proc/%d/%s", process, name), os.O_RDONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = file.Close()
			found = append(found, name)
		}
	}
	return found
}

// inMemory reports whether the memory of a process has text.
func inMemory(t *testing.T, process int, text string) bool {
	t.Helper()
	memory, err := os.Open(fmt.Sprintf("/proc/%d/mem", process))
	if err != nil {
		t.Fatal(err)
	}
	defer memory.Close()
	for _, line := range strings.Split(string(mustReadCLIFile(t, fmt.Sprintf("/proc/%d/maps", process))), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "r") {
			continue
		}
		from, to, _ := strings.Cut(fields[0], "-")
		start, _ := strconv.ParseInt(from, 16, 64)
		end, _ := strconv.ParseInt(to, 16, 64)
		if end-start > 1<<28 { // Reserved address space of the race detector.
			continue
		}
		content, _ := io.ReadAll(io.NewSectionReader(memory, start, end-start))
		if bytes.Contains(content, []byte(text)) {
			return true
		}
	}
	return false
}

// While the password exists, nothing of this account reads the processes that have it.
// The operation starts after it is gone, and its children read the engine again.
func TestRootPasswordIsGoneBeforeTheOperation(t *testing.T) {
	client, host := startPasswordClient(t, passwordStep)
	hold := filepath.Join(host.state, "hold")
	testkit.WriteFile(t, hold, nil, 0o600)
	password := rand.Text() // The engine is this executable and has its constants.
	testkit.WriteFile(t, filepath.Join(host.state, "password"), []byte(password), 0o600)
	client.ready(client.planInit(), len(password))
	client.bytes(password)
	eventually(t, "the prompt", func() bool { return host.lines("held") != nil && host.lines("held")[0] != "" })
	leader, err := strconv.Atoi(host.lines("held")[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, process := range []int{host.command.Process.Pid, leader} {
		if found := readable(process); found != nil {
			t.Errorf("process %d is readable: %v", process, found)
		}
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the operation", func() bool { return host.lines("running") != nil })
	if found := readable(leader); len(found) != 2 {
		t.Errorf("only %v of the engine is readable during the operation", found)
	}
	if !inMemory(t, leader, host.state) {
		t.Error("the scan does not find the environment")
	}
	if inMemory(t, leader, password) {
		t.Error("the password is still in memory")
	}
	testkit.WriteFile(t, filepath.Join(host.state, "go"), nil, 0o600)
	if code := client.finish(); code != "" || !host.applied() {
		t.Fatalf("code %q, applied %t", code, host.applied())
	}
	host.ended()
}

func TestRootPasswordEndsWithALostClient(t *testing.T) {
	for _, during := range []string{"held", "running"} {
		client, host := startPasswordClient(t, passwordStep)
		if during == "held" {
			testkit.WriteFile(t, filepath.Join(host.state, "hold"), nil, 0o600)
		}
		client.ready(client.planInit(), len("secret"))
		client.bytes("secret")
		eventually(t, during, func() bool { return host.lines(during) != nil })
		_ = client.input.Close()
		if code := client.finish(); code != rpc.CodeCancelled || host.applied() {
			t.Fatalf("%s: code %q, applied %t", during, code, host.applied())
		}
		host.ended()
	}
}

func TestRootPasswordNeverLeaks(t *testing.T) {
	const wrong = "wrong-password-0123456789"
	var seen bytes.Buffer
	client, host := startPasswordClient(t, "SUBYARD_NO_AUDIT=")
	client.ready(client.planInit(), len(wrong))
	client.bytes(wrong)
	if code := client.refused(); code != rootAuthorizationFailed {
		t.Fatal(code)
	}
	seen.Write(client.stdout.Bytes())
	logged := false
	for _, root := range []string{host.home, host.state} {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				logged = logged || entry.Name() == "rpc-errors.log"
				seen.Write(mustReadCLIFile(t, path))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !logged || !strings.Contains(seen.String(), envRootAnswer+"=1") || !strings.Contains(seen.String(), "-A -v|") {
		t.Fatal("the fixture recorded too little")
	}
	for _, form := range []string{wrong, base64.StdEncoding.EncodeToString([]byte(wrong))} {
		if strings.Contains(seen.String(), form) {
			t.Fatal("the password appeared outside the prompt")
		}
	}
}

// The askpass program protects itself before it asks for the password, gives it once,
// and answers only the password prompts.
func TestRootAnswerProtectsItselfFirst(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for prompt, answers := range map[string]bool{rootPromptMarker: true, rootPromptRust: true, "Password: ": false,
		"[sudo] password for operator: ": false, "[sudo: authenticate] One-time code: ": false} {
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		ours, theirs := os.NewFile(uintptr(pair[0]), "ours"), os.NewFile(uintptr(pair[1]), "theirs")
		var output bytes.Buffer
		program := exec.Command(executable, prompt)
		program.Env = append(slices.Clone(os.Environ()), envRootAnswer+"=1")
		program.Stdin, program.Stdout = theirs, &output
		if err := program.Start(); err != nil {
			t.Fatal(err)
		}
		_ = theirs.Close()
		asked, _ := ours.Read(make([]byte, 1))
		if asked == 1 {
			if found := readable(program.Process.Pid); found != nil && os.Geteuid() != 0 {
				t.Errorf("it asked while its %v was readable", found)
			}
			if _, err := io.WriteString(ours, "secret\n"); err != nil {
				t.Fatal(err)
			}
		}
		_ = ours.Close()
		err = program.Wait()
		if want := map[bool]string{true: "secret\n"}[answers]; asked == 1 != answers || (err == nil) != answers || output.String() != want {
			t.Errorf("%q: asked %d, %v, answer %q", prompt, asked, err, output.String())
		}
	}
}
