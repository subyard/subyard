package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// rootPlatformFixture is an init platform whose stages may need root.
type rootPlatformFixture struct {
	*initPlatformFixture
	root map[ports.ReconcileStageID]string
}

func (fixture rootPlatformFixture) StageRoot(_ context.Context, stage ports.ReconcileStageID) string {
	return fixture.root[stage]
}

// convergedRootPlatform has one pending stage, project, that needs no root.
// Every converged stage would need it.
func convergedRootPlatform() rootPlatformFixture {
	platform := rootPlatformFixture{newInitPlatformFixture(), map[ports.ReconcileStageID]string{}}
	platform.converged[ports.ReconcileStageFinalize] = true
	for stage, converged := range platform.converged {
		if converged {
			platform.root[stage] = "change " + string(stage)
		}
	}
	return platform
}

// asRootless runs program as an ordinary account, at a terminal or without one.
func asRootless(program *CLI, terminal bool) *CLI {
	program.effectiveUID = func() int { return 1000 }
	program.operatorTerminal = func() bool { return terminal }
	return program
}

// The fake fails the test on any call it has no rule for, so a case without
// rules proves that the root command is not called at all.
func TestInitAsksForRootOnlyWhenAStepUsesIt(t *testing.T) {
	for _, test := range []struct {
		name string
		set  func(rootPlatformFixture)
		want string
	}{
		{name: "converged root stages behind a pending one", set: func(rootPlatformFixture) {}},
		{name: "a pending root stage", want: "init needs root to create the project: ",
			set: func(p rootPlatformFixture) { p.root[ports.ReconcileStageProject] = "create the project" }},
		{name: "an unconverged root stage behind a pending one", want: "init needs root to change power: ",
			set: func(p rootPlatformFixture) { p.converged[ports.ReconcileStagePower] = false }},
		{name: "several root stages", want: "init needs root to create the project and to change power: ", set: func(p rootPlatformFixture) {
			p.root[ports.ReconcileStageProject] = "create the project"
			p.converged[ports.ReconcileStagePower] = false
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withWorkingDir(""), withCommands("sudo"))
			if test.want != "" {
				fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Exit: 1})
			}
			platform := convergedRootPlatform()
			test.set(platform)
			var stderr bytes.Buffer
			program := asRootless(fixture.New(Options{Arguments: []string{"init", "--yes"}, Stderr: &stderr, InitPlatform: platform}), false)
			code := program.Run(context.Background())
			if test.want == "" {
				if code != 0 || !slices.Contains(platform.applied, ports.ReconcileStageProject) {
					t.Fatalf("init without root work: code=%d applied=%v stderr=%s", code, platform.applied, stderr.String())
				}
				return
			}
			if code == 0 || !strings.Contains(stderr.String(), test.want) || len(platform.applied) != 0 {
				t.Fatalf("refused init: code=%d applied=%v stderr=%s", code, platform.applied, stderr.String())
			}
		})
	}
}

// Turning on an app in a converged yard: the profile is newly selected, and a
// refused authorization leaves even the selection unwritten.
func TestResourceBootstrapAsksForRootBeforeItsFirstChange(t *testing.T) {
	for _, needsRoot := range []bool{false, true} {
		fixture, applyLog := newBootstrapCommandFixture(t, withCommands("sudo"))
		platform := convergedRootPlatform()
		if needsRoot {
			platform.converged[ports.ReconcileStageProfileServices] = false
			fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Exit: 1})
		}
		var stderr bytes.Buffer
		program := asRootless(fixture.New(Options{Arguments: []string{"demo", "run", "--yes"}, WorkingDir: fixture.Root, Stderr: &stderr, InitPlatform: platform}), false)
		code := program.Run(context.Background())
		_, selectionErr := os.Stat(filepath.Join(fixture.Root, "state", "yards", "default", "config.env"))
		_, applyErr := os.Stat(applyLog)
		if !needsRoot {
			if code != 0 || selectionErr != nil || applyErr != nil {
				t.Fatalf("app without root work: code=%d selection=%v apply=%v stderr=%s", code, selectionErr, applyErr, stderr.String())
			}
			continue
		}
		if code == 0 || !strings.Contains(stderr.String(), "demo needs root to change profile-services: ") ||
			!errors.Is(selectionErr, os.ErrNotExist) || !errors.Is(applyErr, os.ErrNotExist) || len(platform.applied) != 0 {
			t.Fatalf("refused app: code=%d selection=%v apply=%v applied=%v stderr=%s", code, selectionErr, applyErr, platform.applied, stderr.String())
		}
	}
}

func TestPlanStatesItsPrivilege(t *testing.T) {
	pendingPower := func(p rootPlatformFixture) { p.converged[ports.ReconcileStagePower] = false }
	pendingRoot := func(p rootPlatformFixture) { p.root[ports.ReconcileStageProject] = "create the project" }
	for _, test := range []struct {
		name     string
		set      func(rootPlatformFixture)
		probe    int // exit status of the probe without a prompt; -1: it must not run
		terminal bool
		want     domain.PlanPrivilege
	}{
		{name: "none", set: func(rootPlatformFixture) {}, probe: -1, want: domain.PlanPrivilege{Root: "none", Steps: []string{}}},
		{name: "conditional and ready", set: pendingPower, probe: 0,
			want: domain.PlanPrivilege{Root: "conditional", Authorization: "ready", Steps: []string{"init.stage.power"}}},
		{name: "finalize behind a pending instance", set: func(p rootPlatformFixture) {
			p.converged[ports.ReconcileStageInstance] = false
			delete(p.root, ports.ReconcileStageInstance)
		}, probe: 1, want: domain.PlanPrivilege{Root: "conditional", Authorization: "unavailable", Reason: "no-helper", Steps: []string{"init.finalize"}}},
		{name: "required without a helper", set: pendingRoot, probe: 1,
			want: domain.PlanPrivilege{Root: "required", Authorization: "unavailable", Reason: "no-helper", Steps: []string{"init.stage.project"}}},
		{name: "required beside conditional, at a terminal", set: func(p rootPlatformFixture) { pendingPower(p); pendingRoot(p) }, probe: 1, terminal: true,
			want: domain.PlanPrivilege{Root: "required", Authorization: "prompt", Steps: []string{"init.stage.project", "init.stage.power"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withWorkingDir(""), withCommands("sudo"))
			if test.probe >= 0 {
				fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Exit: test.probe})
			}
			platform := convergedRootPlatform()
			test.set(platform)
			program := asRootless(fixture.New(Options{InitPlatform: platform}), test.terminal)
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			definition, _ := program.manifest.Lookup("init")
			prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
				prepareCommandRequest{Loaded: loaded, Definition: definition, StatePrivilege: true})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			got := prepared.Plan.Privilege
			if got == nil || got.Root != test.want.Root || got.Authorization != test.want.Authorization || got.Reason != test.want.Reason ||
				!slices.Equal(got.Steps, test.want.Steps) {
				t.Fatalf("privilege = %+v, want %+v", got, test.want)
			}
			for _, id := range got.Steps {
				if !slices.ContainsFunc(prepared.Plan.Steps, func(step domain.OperationStep) bool { return step.ID == id }) {
					t.Fatalf("privilege names an unknown step %s", id)
				}
			}
		})
	}
}

func TestRootAuthorizationWithoutTheCommandIsUnavailable(t *testing.T) {
	program := asRootless(newFixture(t).New(Options{}), true)
	t.Setenv("PATH", testkit.TempDir(t))
	if state, reason := program.rootAuthorization(context.Background()); state != "unavailable" || reason != "no-sudo" {
		t.Fatalf("authorization = %s %s", state, reason)
	}
	program.effectiveUID = func() int { return 0 }
	if state, reason := program.rootAuthorization(context.Background()); state != "ready" || reason != "" {
		t.Fatalf("authorization of root = %s %s", state, reason)
	}
}

// Whether scripts may prompt and whether the session can be authorized is one decision.
func TestRootPromptNeedsATerminal(t *testing.T) {
	const child = "SUBYARD_INTERNAL_MIGRATION_CHILD=1"
	for _, test := range []struct {
		name        string
		environment string
		own, opens  bool
		want        bool
	}{
		{name: "migration child without a terminal", environment: child},
		{name: "migration child with a terminal", environment: child, opens: true, want: true},
		{name: "terminal session", own: true, want: true},
		{name: "RPC on a host with a terminal", opens: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCommands("sudo"))
			fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Exit: 1}).
				On(testkit.Match{Tool: "sudo", Args: []string{"-v"}}, testkit.Reply{Exit: 1})
			program := asRootless(fixture.New(Options{Environment: append(fixture.Environment, test.environment),
				Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}), test.own)
			program.openTerminal = func() (*os.File, error) {
				if !test.opens {
					return nil, os.ErrNotExist
				}
				return os.OpenFile(os.DevNull, os.O_RDWR, 0)
			}
			if got := program.rootPrompts(); got != test.want {
				t.Errorf("scripts may prompt = %t", got)
			}
			err := program.prepareSudoPrivileges(context.Background(), io.Discard, 1000, "init")
			data, _ := rootRefusalData(err)
			if len(data.Refusals) != 1 || (data.Refusals[0].Code != "root-authorization-unavailable") != test.want {
				t.Errorf("authorization refusal = %+v of %v", data, err)
			}
		})
	}
}

func TestRootRefusalsAreTyped(t *testing.T) {
	for _, test := range []struct {
		code     string
		terminal bool
		validate int
	}{
		{"root-authorization-unavailable", false, 0},
		{"root-authorization-failed", true, 1},
		{"root-authorization-not-session-wide", true, 0},
	} {
		fixture := newFixture(t, withCommands("sudo"))
		fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Exit: 1}).
			On(testkit.Match{Tool: "sudo", Args: []string{"-v"}}, testkit.Reply{Exit: test.validate})
		program := asRootless(fixture.New(Options{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}), test.terminal)
		err := program.authorizeRootSteps(context.Background(), io.Discard, "init", []setup.RootStep{{Why: "change power"}})
		data, ok := rootRefusalData(err)
		if !ok || len(data.Refusals) != 1 || data.Refusals[0].Source != "host" || data.Refusals[0].Code != test.code ||
			data.Refusals[0].Text == "" || data.Refusals[0].Next == "" {
			t.Fatalf("%s: refusal %+v of %v", test.code, data, err)
		}
	}
}

func TestRPCExecuteReturnsTheTypedRootRefusal(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""), withCommands("sudo"))
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Exit: 1})
	platform := convergedRootPlatform()
	platform.root[ports.ReconcileStageProject] = "create the project"
	program := asRootless(fixture.New(Options{InitPlatform: platform}), false)
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: admitPreparedFixture(program), loaded: loaded}
	defer handler.closePlans()
	planned, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: "root-refusal",
		Params: json.RawMessage(`{"command":"init","arguments":[]}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan := planned.(domain.OperationPlan); plan.Privilege == nil || plan.Privilege.Root != "required" {
		t.Fatalf("RPC plan privilege = %+v", plan.Privilege)
	}
	_, err = handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "root-refusal",
		Params: json.RawMessage(`{"confirmed":true}`)}, nil)
	var fault *rpc.Error
	if !errors.As(err, &fault) {
		t.Fatalf("execute = %v", err)
	}
	data := decodeErrorData(t, fault)
	if fault.Code != rpc.CodeOperationFailed || len(data.Refusals) != 1 || data.Refusals[0].Code != "root-authorization-unavailable" ||
		data.Refusals[0].Source != "host" || data.Incomplete || len(platform.applied) != 0 {
		t.Fatalf("refusal = %s %+v applied=%v", fault.Code, data, platform.applied)
	}
}
