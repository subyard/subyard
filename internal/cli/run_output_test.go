package cli

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

func keptRuns(t *testing.T, fixture *cliFixture) []audit.RunRecord {
	t.Helper()
	records, err := (audit.RunHistory{Home: fixture.DataHome}).Read(100)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

// scriptedInit runs a host script in its stages, as the native platform does.
type scriptedInit struct {
	*initPlatformFixture
	program *CLI
	script  string
}

func (platform *scriptedInit) ApplyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	command := exec.Command("/bin/sh", "-c", platform.script)
	command.Stdout, command.Stderr = platform.program.options.Stderr, platform.program.options.Stderr
	if err := childwork.RunScript(ctx, command); err != nil {
		return err
	}
	return platform.initPlatformFixture.ApplyStage(ctx, stage)
}

func (platform *scriptedInit) run(ctx context.Context, fixture *cliFixture, options Options) fixtureRun {
	var stdout, stderr strings.Builder
	options.Arguments, options.InitPlatform = []string{"-Y", "fresh", "init"}, platform
	options.Stdout, options.Stderr = &stdout, &stderr
	platform.program = fixture.New(options)
	code := platform.program.Run(ctx)
	return fixtureRun{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

func TestOutputOfAFailedInitIsReadLater(t *testing.T) {
	fixture := emptyNamedFixture(t)
	platform := &scriptedInit{initPlatformFixture: newInitPlatformFixture(), script: "echo guest step; echo no space left >&2; exit 4"}
	clear(platform.converged)
	declined := platform.run(t.Context(), fixture, Options{Prompt: &testkit.Prompt{Answers: []bool{false}}})
	if runs := keptRuns(t, fixture); declined.Code == 0 || len(runs) != 0 || strings.Contains(declined.Stderr, "logs --runs") {
		t.Fatalf("declined: %+v, runs %#v", declined, runs)
	}

	failed := platform.run(t.Context(), fixture, Options{Prompt: &testkit.Prompt{Answers: []bool{true}}})
	runs := keptRuns(t, fixture)
	if failed.Code != 1 || len(runs) != 1 || runs[0].Status != "failure" || runs[0].Yard != "fresh" || runs[0].Command != "init" ||
		!strings.Contains(failed.Stderr, "to read it, run: "+platform.program.options.Program+" logs --runs "+runs[0].RunID+"\n") {
		t.Fatalf("failed: %+v, runs %#v", failed, runs)
	}

	kept := runs[0]
	platform.script = "echo fine"
	passed := platform.run(t.Context(), fixture, Options{Prompt: &testkit.Prompt{Answers: []bool{true}}})
	if runs = keptRuns(t, fixture); passed.Code != 0 || strings.Contains(passed.Stderr, "logs --runs") || len(runs) != 2 ||
		runs[0].Status != "success" || runs[0].Output != "" {
		t.Fatalf("passed: %+v, runs %#v", passed, runs)
	}

	if list := fixture.Run(Options{}, "logs", "--runs"); list.Code != 0 || !strings.Contains(list.Stdout, "run="+kept.RunID+" yard=fresh command=init status=failure") {
		t.Fatalf("list: %+v", list)
	}
	shown := fixture.Run(Options{}, "logs", "--runs", kept.RunID)
	for _, want := range []string{"[ .. ] incus\n", "guest step\nno space left\n", ": init: "} {
		if shown.Code != 0 || !strings.Contains(shown.Stdout, want) {
			t.Errorf("shown lacks %q: %+v", want, shown)
		}
	}
	if missing := fixture.Run(Options{}, "logs", "--runs", "run-0"); missing.Code != 1 {
		t.Fatalf("missing: %+v", missing)
	}
}

// yard update quotes the last line of a failed init, which must stay the reason.
func TestUpdateRefusalNamesTheReasonOfAFailedInit(t *testing.T) {
	fixture := newPendingInitFixture(t, true, map[string]string{"default": pendingRename})
	enablePendingRepair(t, &fixture)
	program, _, _, stderr := fixture.program(t, []string{"migrate", "--yes"}, nil, func(_ nestedCall, diagnostics io.Writer) int {
		platform := &scriptedInit{initPlatformFixture: newInitPlatformFixture(), script: "exit 4"}
		clear(platform.converged)
		failed := platform.run(t.Context(), emptyNamedFixture(t), Options{Prompt: &testkit.Prompt{Answers: []bool{true}}})
		_, _ = io.WriteString(diagnostics, failed.Stderr)
		return failed.Code
	})
	code := program.Run(t.Context())
	_, refusal, _ := strings.Cut(stderr.String(), "pending yard init did not complete: ")
	if code != 1 || !strings.Contains(refusal, ": init: ") || !strings.Contains(refusal, "exit status 4") || strings.Contains(refusal, "logs --runs") {
		t.Fatalf("code=%d stderr=%s", code, stderr)
	}
}

func TestInterruptedInitKeepsItsOutput(t *testing.T) {
	fixture := emptyNamedFixture(t)
	started := filepath.Join(testkit.TempDir(t), "started")
	platform := &scriptedInit{initPlatformFixture: newInitPlatformFixture(),
		script: "trap 'echo cleaned >&2; exit 1' TERM; : > '" + started + "'; while :; do sleep 0.05; done"}
	clear(platform.converged)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
		}
	}()
	result := platform.run(ctx, fixture, Options{Prompt: &testkit.Prompt{Answers: []bool{true}}})
	runs := keptRuns(t, fixture)
	if result.Code != 1 || len(runs) != 1 || runs[0].Status != "interrupted" || !strings.Contains(runs[0].Output, "cleaned\n") {
		t.Fatalf("interrupted: %+v, runs %#v", result, runs)
	}
}

func TestRunHistoryNeverChangesTheCommand(t *testing.T) {
	fixture := emptyNamedFixture(t)
	if err := os.MkdirAll(filepath.Join(fixture.DataHome, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(fixture.DataHome, "logs", "runs"), nil, 0o600)
	platform := &scriptedInit{initPlatformFixture: newInitPlatformFixture(), script: "exit 4"}
	clear(platform.converged)
	if failed := platform.run(t.Context(), fixture, Options{Prompt: &testkit.Prompt{Answers: []bool{true}}}); failed.Code != 1 || strings.Contains(failed.Stderr, "logs --runs") {
		t.Fatalf("failed: %+v", failed)
	}
	platform.script = "echo fine"
	if passed := platform.run(t.Context(), fixture, Options{Prompt: &testkit.Prompt{Answers: []bool{true}}}); passed.Code != 0 {
		t.Fatalf("passed: %+v", passed)
	}
}

func TestProvisionKeepsItsOutputFromTheTerminalAndRPC(t *testing.T) {
	fixture := newFixture(t)
	platform := convergedProvisionInit(t, fixture.Root)
	writeCLIFile(t, filepath.Join(fixture.Root, "config", "host.env"), "ENVIRONMENT_PROFILES=sample\n", 0o600)
	writeProvisionProfile(t, fixture.Root, "sample")
	script := filepath.Join(fixture.Root, "scripts", "provision-profile.sh")
	writeCLIFile(t, script, "#!/bin/sh\ncat <&3 >/dev/null\n[ \"$1\" != --check ] || { echo changed; exit 0; }\necho installing\necho broken >&2\nexit 9\n", 0o755)
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	options := Options{Incus: incus, InitPlatform: platform}
	if failed := fixture.Run(options, "provision", "sample", "--yes"); failed.Code != 1 {
		t.Fatalf("failed: %+v", failed)
	}
	program := fixture.New(options)
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	if _, fault := rpcCall(handler, rpc.MethodOperationPlan, "desktop", map[string]any{"command": "provision", "arguments": []string{"sample"}}); fault != nil {
		t.Fatal(fault)
	}
	if _, fault := rpcCall(handler, rpc.MethodOperationExecute, "desktop", map[string]any{"confirmed": true}); fault == nil {
		t.Fatal("the failing provision succeeded over RPC")
	}
	runs := keptRuns(t, fixture)
	if len(runs) != 2 {
		t.Fatalf("runs=%#v", runs)
	}
	for _, run := range runs {
		if run.Command != "provision" || run.Status != "failure" || !strings.Contains(run.Output, "installing\n") ||
			!strings.Contains(run.Output, "broken\n") || !strings.Contains(run.Output, ": provision: ") {
			t.Errorf("run=%#v", run)
		}
	}
}
