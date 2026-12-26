package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
	"golang.org/x/sys/unix"
)

func TestStopCapturedNoOpRejectsNewWork(t *testing.T) {
	program, loaded, _, _ := credentialCLIFixture(t, strings.NewReader(""), &testkit.Prompt{}, false)
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Stopped"}}}
	program.options.Incus = incus
	execution, err := prepareLifecycleExecution(command.Definition{Name: "stop", Family: command.FamilyLifecycle}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := program.yardLifecycle(loaded).Observe(context.Background(), execution); err != nil {
		t.Fatal(err)
	}
	if execution.Changed || execution.Steps(loaded.Context)[0].Decision != domain.StepSkip {
		t.Fatal("stopped instance did not project skip")
	}
	instance := incus.Instances[loaded.Context.IncusProject+"/"+loaded.Context.YardInstanceName]
	instance.Status = "Running"
	incus.Instances[loaded.Context.IncusProject+"/"+loaded.Context.YardInstanceName] = instance
	if err := program.yardLifecycle(loaded).Observe(context.Background(), execution); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("stop expanded from skip: %v", err)
	}
}

// A stop of a yard that is already stopped while it should run, as Incus leaves one at a lost
// guest reboot, records desired=stopped so nothing starts it again. It asks nothing and does
// not claim a stop. A yard already recorded as stopped, without a valid desired power or
// unmanaged keeps its no-op.
func TestStopOfAStoppedYardRecordsDesiredStopped(t *testing.T) {
	const skipped = `  [skip] power: incus/subyard/instance/yard
    observed: stopped
    desired: stopped
    guard: captured instance configuration and ownership remain unchanged
    verify: instance stopped before desired power commit
`
	const recorded = `  [apply] desired-power: incus/subyard/instance/yard
    observed: running
    desired: stopped
    guard: the instance is still stopped
    verify: instance stopped before desired power commit
  [ ok ] yard was already stopped; recorded as stopped (desired=stopped)
`
	for _, test := range []struct {
		name, managed, desired string
		arguments              []string
		stdout, after          string
	}{
		{"should run", "true", "running", nil, skipped + recorded, "stopped"},
		{"should run, forced", "true", "running", []string{"--force"}, skipped + recorded, "stopped"},
		{"recorded as stopped", "true", "stopped", nil, skipped, "stopped"},
		{"no desired power", "true", "", nil, skipped, ""},
		{"invalid desired power", "true", "paused", nil, skipped, "paused"},
		{"unmanaged", "", "running", nil, skipped, "running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t)
			incus := lifecycleIncus()
			for key, value := range map[string]string{"managed": test.managed, "desired_power": test.desired} {
				incus.Instances["subyard/yard"].Config["user.subyard."+key] = value
				if value == "" {
					delete(incus.Instances["subyard/yard"].Config, "user.subyard."+key)
				}
			}
			before := maps.Clone(incus.Instances["subyard/yard"].Config)
			runner, prompt := &testkit.ScriptedAdapter{}, &testkit.Prompt{}
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{
				RepositoryRoot: fixture.Root, Program: "yard", Arguments: append([]string{"stop"}, test.arguments...),
				Environment: append(fixture.Environment, "SUBYARD_OPERATION_ID=operation-stop"),
				WorkingDir:  fixture.Root, Stdout: &stdout, Stderr: &stderr, AdapterRunner: runner, Prompt: prompt, Incus: incus,
			})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("stop failed: code=%d stderr=%q", code, stderr.String())
			}
			after := incus.Instances["subyard/yard"].Config
			if after["user.subyard.desired_power"] != test.after || test.stdout == skipped && !maps.Equal(before, after) {
				t.Fatalf("stop of a stopped yard changed %v to %v", before, after)
			}
			if len(prompt.Requests) != 0 || len(runner.Requests) != 0 {
				t.Fatalf("stop prompted or ran an adapter: prompts=%#v requests=%#v", prompt.Requests, runner.Requests)
			}
			if want := "Operation plan: operation-stop\n" + test.stdout; stdout.String() != want || stderr.Len() != 0 {
				t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}

// The exact RPC plan, which also serves remote controllers, records the stop the same way; a yard that the guest-reset watcher started meanwhile refuses and keeps desired=running.
func TestRPCStopOfAStoppedYardRefusesARestartedYard(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		fixture := newFixture(t)
		incus := lifecycleIncus()
		incus.Instances["subyard/yard"].Config["user.subyard.desired_power"] = "running"
		program := fixture.New(Options{RepositoryRoot: fixture.Root, Program: "yard", Environment: fixture.Environment,
			WorkingDir: fixture.Root, Stderr: io.Discard, AdapterRunner: &testkit.ScriptedAdapter{}, Incus: incus})
		loaded, err := program.loadContext("default")
		if err != nil {
			t.Fatal(err)
		}
		handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
		call := func(method, params string) (any, error) {
			return handler.Handle(context.Background(), rpc.Call{ID: "stop", OperationID: "operation-stop-rpc", Method: method,
				Params: json.RawMessage(params)}, func(string, any) (uint64, error) { return 1, nil })
		}
		planned, err := call("operation.plan", `{"command":"stop","arguments":[],"exact":true,"stepSchema":1}`)
		if err != nil {
			t.Fatal(err)
		}
		exact := planned.(appoperation.ExactPlan)
		if err := appoperation.ValidateOwnerPlan(exact, "operation-stop-rpc", "stop"); err != nil {
			t.Fatal(err)
		}
		plan := exact.Plan
		if plan.Assessment.Action != "yard.stop-record" || !plan.Assessment.Changed || plan.Confirmation != domain.ConfirmationNever {
			t.Fatalf("plan=%#v", plan)
		}
		if restarted {
			instance := incus.Instances["subyard/yard"]
			instance.Status = "Running"
			incus.Instances["subyard/yard"] = instance
		}
		_, err = call("operation.execute", `{"confirmed":true,"digest":"`+exact.Digest+`"}`)
		desired := incus.Instances["subyard/yard"].Config["user.subyard.desired_power"]
		if (err != nil) != restarted || desired != map[bool]string{false: "stopped", true: "running"}[restarted] {
			t.Fatalf("restarted=%v: err=%v desired=%q", restarted, err, desired)
		}
	}
}

// A yard that should run and stops by itself after its stop was planned makes that plan stale;
// the stop never ends as a silent no-op that leaves desired=running.
func TestStopRefusesAYardThatStoppedAfterThePlan(t *testing.T) {
	fixture := newFixture(t)
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	instance.Config["user.subyard.desired_power"] = "running"
	incus.Instances["subyard/yard"] = instance
	runner := &testkit.ScriptedAdapter{}
	var stderr bytes.Buffer
	program := fixture.New(Options{
		InitPlatform: newInitPlatformFixture(), RepositoryRoot: fixture.Root, Program: "yard", Arguments: []string{"stop"},
		Environment: append(fixture.Environment, "SUBYARD_OPERATION_ID=operation-stop"), WorkingDir: fixture.Root,
		Stderr: &stderr, AdapterRunner: runner, Incus: incus,
		Prompt: &callbackPrompt{callback: func() {
			instance := incus.Instances["subyard/yard"]
			instance.Status = "Stopped"
			incus.Instances["subyard/yard"] = instance
		}},
	})
	if code := program.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) {
		t.Fatalf("stop was not refused as stale: code=%d stderr=%q", code, stderr.String())
	}
	if desired := incus.Instances["subyard/yard"].Config["user.subyard.desired_power"]; desired != "running" || len(runner.Requests) != 0 {
		t.Fatalf("desired=%q requests=%#v", desired, runner.Requests)
	}
}

func TestTeardownSnapshotRejectsNewResourceAndArtifactChanges(t *testing.T) {
	resource := ports.TeardownResource{Kind: "instance", Name: "approved", Binding: strings.Repeat("a", 64)}
	approved := &teardownSnapshot{Resources: []ports.TeardownResource{resource}, Artifacts: []teardownArtifact{{Path: "owned", Binding: "before"}}}
	converged := &teardownSnapshot{Artifacts: []teardownArtifact{{Path: "owned"}}}
	if err := checkTeardownSnapshot(approved, converged); err != nil {
		t.Fatal(err)
	}
	newTarget := &teardownSnapshot{Resources: []ports.TeardownResource{resource, {Kind: "instance", Name: "new", Binding: strings.Repeat("b", 64)}}, Artifacts: approved.Artifacts}
	if err := checkTeardownSnapshot(approved, newTarget); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("new resource accepted: %v", err)
	}
	altered := &teardownSnapshot{Resources: approved.Resources, Artifacts: []teardownArtifact{{Path: "owned", Binding: "after"}}}
	if err := checkTeardownSnapshot(approved, altered); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("artifact drift accepted: %v", err)
	}
}

func TestTeardownArtifactReplacementRejectsPreservedMetadata(t *testing.T) {
	for _, kind := range []string{"file", "symlink", "contents"} {
		t.Run(kind, func(t *testing.T) {
			root := testkit.TempDir(t)
			path := filepath.Join(root, "owned")
			if kind == "symlink" {
				if err := os.Symlink("before", path); err != nil {
					t.Fatal(err)
				}
			} else {
				testkit.WriteFile(t, path, []byte("before"), 0600)
			}
			before, err := uninstall.ArtifactBinding(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			// Filesystems may share ctime ticks across immediate writes.
			time.Sleep(20 * time.Millisecond)
			if kind == "symlink" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("after!", path); err != nil {
					t.Fatal(err)
				}
				stamp := unix.NsecToTimespec(info.ModTime().UnixNano())
				if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{stamp, stamp}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
					t.Fatal(err)
				}
			} else {
				if kind == "file" {
					replacement := filepath.Join(root, "replacement")
					testkit.WriteFile(t, replacement, []byte("after!"), 0600)
					if err := os.Rename(replacement, path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, []byte("after!"), 0600); err != nil { //nolint:forbidigo // rewrites the file in place and keeps its mode
					t.Fatal(err)
				}
				if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			after, err := uninstall.ArtifactBinding(path)
			if err != nil {
				t.Fatal(err)
			}
			approved := &teardownSnapshot{Artifacts: []teardownArtifact{{Path: path, Binding: before}}}
			current := &teardownSnapshot{Artifacts: []teardownArtifact{{Path: path, Binding: after}}}
			if err := checkTeardownSnapshot(approved, current); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("%s drift with preserved size and permissions accepted: %v", kind, err)
			}
		})
	}
}

func TestTeardownAndResetRejectArtifactReplacementBeforeApply(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "teardown", true: "reset"}[reset], func(t *testing.T) {
			cliFixture := newFixture(t)
			root, environment := cliFixture.Root, cliFixture.Environment
			program := cliFixture.New(Options{
				RepositoryRoot: root, Program: "yard", Environment: environment,
				WorkingDir: root, Incus: lifecycleIncus(), NetworkPolicy: allowTestNetworkPolicy(),
			})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			loaded.Context.Paths.StateDir = testkit.TempDir(t)
			path := filepath.Join(loaded.Context.Paths.StateDir, "owned.json")
			testkit.WriteFile(t, path, []byte("before"), 0600)
			execution := &teardownExecution{}
			var baseline *resetTeardownBaseline
			if reset {
				baseline, err = program.teardown().prepareResetTeardownBaseline(context.Background(), loaded)
				if err != nil {
					t.Fatal(err)
				}
				init := &initExecution{loaded: loaded, mode: initReset, resetBaseline: baseline, teardownResources: baseline.resources()}
				init.rebuildPlatform(program)
				runtime := init.platform.(reconcileruntime.Runtime)
				if appoperation.StateDigest(runtime.TeardownArtifacts) != appoperation.StateDigest(baseline.artifacts()) {
					t.Fatal("reset platform rebuild lost approved artifact scope")
				}
				execution = baseline.execution
			} else if err := program.teardown().observeTeardownExecution(context.Background(), loaded, execution); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			replacement := filepath.Join(testkit.TempDir(t), "replacement")
			testkit.WriteFile(t, replacement, []byte("after!"), 0600)
			if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
			if reset {
				err = baseline.check(context.Background(), program.teardown())
			} else {
				err = program.teardown().observeTeardownExecution(context.Background(), loaded, execution)
			}
			if !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("replacement accepted before destructive apply: %v", err)
			}
		})
	}
}

func TestTeardownPhysicalStaleRefusalRetainsErrorType(t *testing.T) {
	cliFixture := newFixture(t)
	root, environment := cliFixture.Root, cliFixture.Environment
	command := exec.Command("sh", "-c", "exit 75")
	exitErr := command.Run()
	if exitErr == nil {
		t.Fatal("stale fixture did not fail")
	}
	runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Err: exitErr}}}
	incus := lifecycleIncus()
	incus.Reconcile.InstanceFound = true
	program := cliFixture.New(Options{
		RepositoryRoot: root, Program: "yard", Environment: environment,
		WorkingDir: root, Incus: incus, AdapterRunner: runner, NetworkPolicy: allowTestNetworkPolicy(),
	})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	orchestrator := &application.Orchestrator{Runner: runner, Clock: wallClock{}}
	plan := confirmedAdapterFixture(t, orchestrator, domain.OperationPlan{OperationID: "stale-teardown"})
	_, err = program.teardown().executeTeardown(context.Background(), orchestrator, loaded,
		plan, &teardownExecution{}, io.Discard)
	if !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("physical drift lost plan_stale type: %v", err)
	}
}

func TestTestVMNoOpRejectsNewAllocationBeforeWorker(t *testing.T) {
	loaded := config.Loaded{Context: domain.Context{NestedE2EVMs: true, AccessKind: domain.AccessLocal, YardKind: domain.YardContainer, IncusProject: "subyard", YardInstanceName: "yard"}}
	available := `{"schema_version":1,"status":"ok","pool":{"schema_version":2,"resource_type":"agent-e2e","resource_id":"test-vms","slots":[{"slot_id":"slot-001","resource_generation":7,"lease_epoch":0,"state":"available"}]}}`
	probe := &testVMStatusProbe{output: []byte(available)}
	program := &CLI{options: Options{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": {Name: "yard", Project: "subyard", Status: "Running"}}}, ProjectData: probe}}
	execution, err := program.prepareTestVMExecution(context.Background(), loaded, []string{"revoke", "--slot", "1"})
	if err != nil {
		t.Fatal(err)
	}
	if !execution.noOp || execution.steps()[0].Decision != domain.StepSkip {
		t.Fatal("available slot did not project skip")
	}
	probe.output = []byte(strings.Replace(strings.Replace(available, `"state":"available"`, `"state":"held"`, 1), `"lease_epoch":0`, `"lease_epoch":1`, 1))
	_, err = program.executeTestVMs(context.Background(), nil, loaded, domain.OperationPlan{OperationID: "no-op-slot"}, execution, io.Discard)
	if !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("new allocation accepted by no-op: %v", err)
	}
}

// A reset reads whether the policy binds the yard before its teardown, as
// the teardown's shared retention does: the yard's ID record the policy keys
// on need not survive the reset.
func TestResetBaselineReadsTheBindingBeforeTheTeardown(t *testing.T) {
	for _, bound := range []bool{false, true} {
		cliFixture := newFixture(t)
		policy := allowTestNetworkPolicy()
		host := policy.Host.(*yardnetworktest.Host)
		program := cliFixture.New(Options{RepositoryRoot: cliFixture.Root, Program: "yard", Environment: cliFixture.Environment,
			WorkingDir: cliFixture.Root, Incus: lifecycleIncus(), NetworkPolicy: policy})
		loaded, err := program.loadContext("default")
		if err != nil {
			t.Fatal(err)
		}
		if bound {
			host.Stored.Policy.Bindings = []yardnetwork.Binding{{Yard: networkYard(loaded.Context)}}
		}
		baseline, err := program.teardown().prepareResetTeardownBaseline(context.Background(), loaded)
		if err != nil || baseline.execution.bound != bound {
			t.Fatalf("bound=%t: baseline bound=%v err=%v", bound, baseline != nil && baseline.execution.bound, err)
		}
	}
}
