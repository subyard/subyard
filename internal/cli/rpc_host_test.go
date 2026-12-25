package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

func setIncusLoginPending(t *testing.T, pending bool) {
	t.Helper()
	original := incusLoginPending
	t.Cleanup(func() { incusLoginPending = original })
	incusLoginPending = func() bool { return pending }
}

func TestHostCheckAnswersBeforeInitAndForABrokenWorkspace(t *testing.T) {
	for _, broken := range []bool{false, true} {
		fixture := newFixture(t, withCheckoutConfig(), withCommands("sudo"))
		fixture.exec.On(testkit.Match{Tool: "sudo"}, testkit.Reply{Exit: 1})
		if broken {
			fixture.Write(filepath.Join(fixture.ConfigHome, "config.env"), "SSH_PORT=broken\n", 0o600)
		} else if err := os.Remove(filepath.Join(fixture.ConfigHome, "config.env")); err != nil {
			t.Fatal(err)
		}
		capabilities, results := rpcSessionResults(t, fixture, map[string]string{rpc.MethodHostCheck: "host-check.schema.json"})
		if slices.Contains(capabilities, rpc.CapabilitySettingsListV1) == broken || !slices.Contains(capabilities, rpc.CapabilityHostCheckV1) {
			t.Fatalf("broken=%t capabilities=%v", broken, capabilities)
		}
		var result hostCheckResult
		if err := json.Unmarshal(results[rpc.MethodHostCheck], &result); err != nil {
			t.Fatal(err)
		}
		has := func(key string) bool {
			return slices.ContainsFunc(result.Findings, func(finding domain.HostFinding) bool { return finding.Key == key })
		}
		// A session without a valid yard configuration knows no yard storage.
		if !has("os") || !has("tools.incus") || has("storage") == broken {
			t.Fatalf("broken=%t findings=%+v", broken, result.Findings)
		}
		if os.Geteuid() != 0 && result.Root != (rootAccess{Authorization: "unavailable", Reason: "no-helper"}) {
			t.Fatalf("root=%+v", result.Root)
		}
		if bytes.Contains(results[rpc.MethodHostCheck], []byte(fixture.Home)) {
			t.Fatalf("the result names an owner path: %s", results[rpc.MethodHostCheck])
		}
	}
}

func TestRootAccessWithoutPrompt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root needs no authorization")
	}
	fixture := newFixture(t, withCommands("sudo"))
	fixture.exec.On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{})
	program := fixture.New(Options{})
	if access := program.rootAccess(context.Background()); access != (rootAccess{Authorization: "ready"}) {
		t.Fatalf("access=%+v", access)
	}
	t.Setenv("PATH", testkit.TempDir(t))
	if access := program.rootAccess(context.Background()); access != (rootAccess{Authorization: "unavailable", Reason: "no-sudo"}) {
		t.Fatalf("access=%+v", access)
	}
}

type rebootPorts struct {
	NativePorts
	reminder string
}

func (ports rebootPorts) HostRebootRequired() string { return ports.reminder }

// releaseSession is a session of an engine that runs from an installed release.
func releaseSession(t *testing.T, reminder string, steps int) (*rpcHandler, func(release string)) {
	t.Helper()
	fixture := newFixture(t, withWorkingDir(""))
	runtimeRoot := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(runtimeRoot, "releases"), 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(runtimeRoot, "releases", "release-a")
	if err := os.Symlink(fixture.Root, root); err != nil {
		t.Fatal(err)
	}
	activate := func(release string) {
		t.Helper()
		current := filepath.Join(runtimeRoot, "current")
		if err := os.Remove(current); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink("releases/"+release, current); err != nil {
			t.Fatal(err)
		}
	}
	activate("release-a")
	runner := &testkit.ScriptedAdapter{}
	for index := range steps {
		runner.Steps = append(runner.Steps, testkit.AdapterStep{Result: domain.AdapterResult{
			Schema: 1, OperationID: fmt.Sprintf("operation-%d", index), Status: "ok", Output: map[string]any{"kept": true},
		}})
	}
	program := fixture.New(Options{
		Program: "yard", AdapterRunner: runner, Incus: powerScriptedIncus(runner, nil),
		NetworkPolicy: allowTestNetworkPolicy(), Native: rebootPorts{defaultNativePorts, reminder},
	})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	program.options.RepositoryRoot = root
	handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
	t.Cleanup(handler.closePlans)
	return handler, activate
}

func (handler *rpcHandler) testStart(index int, started func()) (any, error) {
	call := rpc.Call{Method: rpc.MethodOperationPlan, OperationID: fmt.Sprintf("operation-%d", index),
		Params: json.RawMessage(`{"command":"start","arguments":[]}`)}
	if _, err := handler.Handle(context.Background(), call, nil); err != nil {
		return nil, err
	}
	call.Method, call.Params = rpc.MethodOperationExecute, json.RawMessage(`{"confirmed":true}`)
	return handler.Handle(context.Background(), call, func(string, any) (uint64, error) {
		if started != nil {
			started()
		}
		return 1, nil
	})
}

func followUpCodes(t *testing.T, result any) []string {
	t.Helper()
	output := result.(map[string]any)["result"].(domain.AdapterResult).Output
	if output["kept"] != true {
		t.Fatalf("output=%v", output)
	}
	var codes []string
	if followUps, ok := output["followUps"]; ok {
		for _, followUp := range followUps.([]followUp) {
			codes = append(codes, followUp.Code)
		}
	}
	return codes
}

func TestOperationNamesItsFollowUps(t *testing.T) {
	setIncusLoginPending(t, false)
	handler, _ := releaseSession(t, "", 1)
	result, err := handler.testStart(0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if codes := followUpCodes(t, result); codes != nil {
		t.Fatalf("follow-ups=%v", codes)
	}
	setIncusLoginPending(t, true)
	handler, activate := releaseSession(t, "reboot this host", 1)
	result, err = handler.testStart(0, func() { activate("release-b") })
	if err != nil {
		t.Fatal(err)
	}
	if codes := followUpCodes(t, result); !slices.Equal(codes, []string{"host-reboot-required", "new-login-required", "reconnect-required"}) {
		t.Fatalf("follow-ups=%v", codes)
	}
}

// A cancelled operation has not finished, whatever it already changed.
func TestCancelledOperationNamesNoFollowUp(t *testing.T) {
	setIncusLoginPending(t, true)
	handler, activate := releaseSession(t, "reboot this host", 1)
	step := &handler.cli.options.AdapterRunner.(*testkit.ScriptedAdapter).Steps[0]
	step.Apply, step.Err = func(domain.AdapterRequest) { activate("release-b") }, context.Canceled
	if result, err := handler.testStart(0, nil); !errors.Is(err, context.Canceled) || result != nil {
		t.Fatalf("result=%v err=%v", result, err)
	}
}

func TestSessionOfAReplacedReleaseOnlyAnswersQueries(t *testing.T) {
	setIncusLoginPending(t, false)
	handler, activate := releaseSession(t, "", 1)
	plan := rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "operation-0", Params: json.RawMessage(`{"command":"start","arguments":[]}`)}
	if _, err := handler.Handle(context.Background(), plan, nil); err != nil {
		t.Fatal(err)
	}
	activate("release-b")
	execute := rpc.Call{Method: rpc.MethodOperationExecute, OperationID: "operation-0", Params: json.RawMessage(`{"confirmed":true}`)}
	for _, call := range []rpc.Call{plan, execute} {
		var fault *rpc.Error
		if _, err := handler.Handle(context.Background(), call, nil); !errors.As(err, &fault) || fault.Code != rpc.CodeOwnerContextChanged {
			t.Fatalf("%s: err=%v", call.Method, err)
		}
	}
	if _, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodHostList, Params: json.RawMessage(`{}`)}, nil); err != nil {
		t.Fatal(err)
	}
	// The refusal kept the reviewed plan.
	activate("release-a")
	if _, err := handler.Handle(context.Background(), execute, func(string, any) (uint64, error) { return 1, nil }); err != nil {
		t.Fatal(err)
	}
}

// An update can switch the release while an operation waits for the owner barrier.
func TestOperationRefusesAReleaseSwitchedBeforeItsBarrier(t *testing.T) {
	setIncusLoginPending(t, false)
	handler, activate := releaseSession(t, "", 1)
	call := rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "operation-0", Params: json.RawMessage(`{"command":"start","arguments":[]}`)}
	if _, err := handler.Handle(context.Background(), call, nil); err != nil {
		t.Fatal(err)
	}
	_, unlock, err := uninstall.OwnerLock(context.Background(), handler.loaded.Context.Paths.DataHome, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	call.Method, call.Params = rpc.MethodOperationExecute, json.RawMessage(`{"confirmed":true}`)
	go func() {
		_, err := handler.Handle(context.Background(), call, func(string, any) (uint64, error) { return 1, nil })
		done <- err
	}()
	// Execute takes the plan after its first look at the active release.
	for taken := false; !taken; time.Sleep(time.Millisecond) {
		handler.plansMu.Lock()
		taken = len(handler.plans) == 0
		handler.plansMu.Unlock()
	}
	activate("release-b")
	unlock()
	var fault *rpc.Error
	if err := <-done; !errors.As(err, &fault) || fault.Code != rpc.CodeOwnerContextChanged {
		t.Fatalf("err=%v", err)
	}
}

func TestDeniedIncusAccessNamesANewLogin(t *testing.T) {
	denied := fmt.Errorf("get server: %w: %w", domain.ErrIncusAccessDenied, os.ErrPermission)
	blocked := &releasetransition.Inspection{
		Outcome: &releasetransition.Outcome{Status: releasetransition.StatusMigrationRequired, Code: releasetransition.CodeTransitionRequired},
		Blockers: []releasetransition.Blocker{{
			Code: releasetransition.CodeDependencyUnavailable, Message: "this account cannot access the Incus socket", Retry: domain.IncusAccessNextStep,
		}},
	}
	raw := func(err error) error {
		recorder := &rpcErrorRecorder{handler: rpc.HandlerFunc(func(context.Context, rpc.Call, rpc.Emit) (any, error) { return nil, err })}
		_, err = recorder.Handle(context.Background(), rpc.Call{Method: rpc.MethodYardStatus}, nil)
		return err
	}
	for _, test := range []struct {
		name    string
		pending bool
		err     func() error
		want    bool
	}{
		{"plan", true, func() error { return operationRPCError(rpc.CodePlanFailed, denied) }, true},
		{"gate", true, func() error { return mutationGateRPCError(blocked.Outcome, blocked) }, true},
		{"query", true, func() error { return raw(denied) }, true},
		{"account without access", false, func() error { return raw(denied) }, false},
		{"another failure", true, func() error { return raw(errors.New("disk full")) }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			setIncusLoginPending(t, test.pending)
			err := test.err()
			var fault *rpc.Error
			found := errors.As(err, &fault) && strings.Contains(string(faultData(t, fault)), `"source":"host","code":"incus-access-new-login"`)
			if found != test.want {
				t.Fatalf("err=%#v", err)
			}
		})
	}
}

func faultData(t *testing.T, fault *rpc.Error) []byte {
	t.Helper()
	payload, err := json.Marshal(fault.Data)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}
