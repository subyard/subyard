package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application/cleanup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

const cleanupWitness = `{"projects":[{"id":"sample","digest":"original"}]}`

// cleanupWorld is the host, Incus and guest state that hard cleanup changes.
// Each effect can be interrupted right before and right after it, and refuses
// what the native adapter refuses.
type cleanupWorld struct {
	*testkit.Incus
	*initPlatformFixture
	ports.YardExecutor
	in       *interrupt.Injector
	stateDir string
	producer string // host service unit that the teardown removes first

	effects  []string
	fail     string // interrupts once "before" or "after" the named effect
	data     string // content of the yard's project volume
	backup   string // content of the independent backup
	attached bool
	created  int
	binds    bool
	shared   []ports.TeardownResource // bridge, pool and host profile
	busy     func() error             // ends what Incus still does on the yard
}

func (world *cleanupWorld) WaitInstanceIdle(_ context.Context, project, name string, _ time.Duration, _ io.Writer) error {
	if world.busy == nil || project != "subyard" || name != "yard" {
		return nil
	}
	return world.busy()
}

func (world *cleanupWorld) TeardownSharedInventory(context.Context, string, string) ([]ports.TeardownResource, error) {
	return world.shared, nil
}

func (world *cleanupWorld) effect(name string, apply func() error) error {
	hit := func(side string) error {
		if world.fail == side+" "+name {
			world.fail = ""
			return interrupt.ErrInjected
		}
		return world.in.Hit(side, name)
	}
	if err := hit("before"); err != nil {
		return err
	}
	world.effects = append(world.effects, name)
	return errors.Join(apply(), hit("after"))
}

func (world *cleanupWorld) yard() (ports.InstanceInfo, bool) {
	instance, ok := world.Instances["subyard/yard"]
	return instance, ok
}

func (world *cleanupWorld) create(uuid string) {
	markers := maps.Clone(lifecycleIncus().Instances["subyard/yard"].Config)
	markers["volatile.uuid"], markers["user.subyard.desired_power"] = uuid, "running"
	world.Instances["subyard/yard"] = ports.InstanceInfo{Name: "yard", Project: "subyard", Status: "Stopped", Config: markers, LocalConfig: markers}
	world.Reconcile.ProjectFound, world.Reconcile.InstanceFound, world.Reconcile.VolumeFound = true, true, true
}

func (world *cleanupWorld) SetInstancePower(ctx context.Context, project, name, action string, force bool) error {
	return world.effect(action, func() error { return world.Incus.SetInstancePower(ctx, project, name, action, force) })
}

func (world *cleanupWorld) PrepareYardBackup(_ context.Context, project, instance, pool, volume, token string, _ map[string]string) (ports.YardCleanupBackup, error) {
	return ports.YardCleanupBackup{Project: project, Instance: instance, Pool: pool, Volume: volume, Token: token, OriginalUUID: "original", DesiredPower: "running", ContentType: "filesystem", Native: []byte("{}")}, nil
}

func (world *cleanupWorld) CheckYardBackupSource(_ context.Context, plan ports.YardCleanupBackup) error {
	if yard, ok := world.yard(); !ok || yard.Config["volatile.uuid"] != plan.OriginalUUID {
		return domain.ErrPlanStale
	}
	return nil
}

func (world *cleanupWorld) CopyYardBackup(context.Context, ports.YardCleanupBackup) error {
	return world.effect("copy", func() error {
		if yard, _ := world.yard(); yard.Status != "Stopped" {
			return errors.New("stop selected yard before backup")
		}
		world.backup = world.data
		return nil
	})
}

func (world *cleanupWorld) CheckYardBackup(context.Context, ports.YardCleanupBackup) error {
	if world.backup == "" {
		return errors.New("independent cleanup backup is incomplete or has unexpected consumers")
	}
	return nil
}

func (world *cleanupWorld) AttachYardBackup(_ context.Context, _ ports.YardCleanupBackup, uuid string) error {
	return world.effect("attach", func() error {
		if yard, ok := world.yard(); !ok || yard.Config["volatile.uuid"] != uuid || yard.Status != "Running" || world.backup == "" {
			return domain.ErrPlanStale
		}
		world.attached = true
		return nil
	})
}

func (world *cleanupWorld) DetachYardBackup(_ context.Context, _ ports.YardCleanupBackup, uuid string) error {
	return world.effect("detach", func() error {
		if yard, ok := world.yard(); !ok || yard.Config["volatile.uuid"] != uuid {
			return domain.ErrPlanStale
		}
		world.attached = false
		return nil
	})
}

func (world *cleanupWorld) ReleaseYardBackup(context.Context, ports.YardCleanupBackup) error {
	return world.effect("release", func() error { world.backup = ""; return nil })
}

func (world *cleanupWorld) RestoreYardBinds(context.Context, ports.YardCleanupBackup, string) error {
	return world.effect("binds", func() error { world.binds = true; return nil })
}

func (world *cleanupWorld) Execute(_ context.Context, _ domain.Context, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if yard, _ := world.yard(); yard.Status != "Running" {
		return ports.InstanceExecResult{}, errors.New("instance is not running")
	}
	result := ports.InstanceExecResult{}
	if request.Command[0] != "python3" {
		return result, world.in.Hit("guest", request.Command[0])
	}
	action, source := request.Command[len(request.Command)-2], request.Command[len(request.Command)-1]
	err := world.effect("guest "+action, func() error {
		if source != "/srv" && !world.attached {
			return errors.New("backup is not attached")
		}
		if action == "restore" {
			world.data = world.backup
		}
		result.Stdout = []byte(world.data)
		return nil
	})
	return result, err
}

// Teardown removes in the order of scripts/teardown-physical.sh: the producer, the yard, its registration.
func (world *cleanupWorld) Teardown(context.Context) error {
	if err := world.effect("teardown producer", func() error {
		if err := os.Remove(world.producer); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	if err := world.effect("teardown yard", func() error {
		delete(world.Instances, "subyard/yard")
		world.Reconcile, world.data, world.binds = ports.ReconcileState{}, "", false
		clear(world.converged)
		return nil
	}); err != nil {
		return err
	}
	return world.effect("teardown state", func() error { return os.RemoveAll(world.stateDir) })
}

func (world *cleanupWorld) ApplyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	return world.effect("stage "+string(stage), func() error {
		if stage == ports.ReconcileStageInstance {
			world.created++
			world.create(fmt.Sprintf("replacement-%d", world.created))
			world.data = "empty"
		}
		return world.initPlatformFixture.ApplyStage(ctx, stage)
	})
}

func (world *cleanupWorld) ProvisionBase(context.Context) error {
	return world.effect("base", func() error { return nil })
}

func (world *cleanupWorld) RunProjectHooks(ctx context.Context) error {
	return world.effect("hooks", func() error { return world.initPlatformFixture.RunProjectHooks(ctx) })
}

type hardCleanupCase struct {
	fixture *cliFixture
	world   *cleanupWorld
	options Options
}

// newHardCleanupCase registers a running default yard with one project.
func newHardCleanupCase(t *testing.T) hardCleanupCase {
	t.Helper()
	fixture := newFixture(t, withEnv("SRV_POOL=default", "SRV_VOLUME=yard-srv"))
	shipped, err := os.ReadFile(filepath.Join(repositoryRoot(t), "config", "commands.registry"))
	if err != nil {
		t.Fatal(err)
	}
	fixture.Write("config/commands.registry", string(shipped))
	fixture.Write("scripts/lib/yard-cleanup-hard.py", "# fixture\n")
	if err := os.Mkdir(fixture.DataHome, 0o700); err != nil {
		t.Fatal(err)
	}
	platform := newInitPlatformFixture()
	platform.converged[ports.ReconcileStageProject] = true
	world := &cleanupWorld{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}, initPlatformFixture: platform,
		in: &interrupt.Injector{}, data: cleanupWitness, binds: true, producer: fixture.Write("units/producer.service", "unit\n")}
	world.create("original")
	if err := world.Incus.SetInstancePower(t.Context(), "subyard", "yard", "start", false); err != nil {
		t.Fatal(err)
	}
	options := Options{Incus: world, InitPlatform: world, ProjectData: world, NetworkPolicy: allowTestNetworkPolicy(),
		ObserveCoreProducers: func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error) {
			// The product reports a producer only while one of its files exists.
			artifact, err := uninstall.CaptureArtifact(world.producer)
			if err != nil || len(artifact.Entries) == 0 {
				return nil, err
			}
			return []uninstall.RecoveryService{{Scope: "system", Units: []string{"producer.service"}, Artifacts: []ports.TeardownArtifact{artifact}}}, nil
		}}
	loaded, err := fixture.New(options).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	world.stateDir = loaded.Context.Paths.StateDir
	test := hardCleanupCase{fixture, world, options}
	test.register(t, "sample", domain.ProjectSync)
	return test
}

func (test hardCleanupCase) register(t *testing.T, name string, mode domain.ProjectMode) {
	t.Helper()
	store, err := state.NewFileStore(test.world.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), domain.ProjectRecord{Schema: 1, ProjectID: name, Name: name, HostPath: "/host/" + name, YardPath: "/srv/workspaces/" + name + "/src", Mode: mode, SSHHost: "yard"}); err != nil {
		t.Fatal(err)
	}
}

func (test hardCleanupCase) run(in *interrupt.Injector, command ...string) interrupt.Outcome {
	if len(command) == 0 {
		command = []string{"cleanup", "--hard"}
	}
	test.world.in = in
	result := test.fixture.Run(test.options, append(command, "--yes")...)
	return interrupt.Outcome{Code: result.Code, Output: result.Stdout + result.Stderr}
}

// yardState names the generation of the yard, its data and its registration.
func (test hardCleanupCase) yardState() string {
	yard, _ := test.world.yard()
	generation, _, _ := strings.Cut(yard.Config["volatile.uuid"], "-")
	_, err := os.Lstat(filepath.Join(test.world.stateDir, "sample.json"))
	return fmt.Sprintf("%s %s registered=%t", generation, test.world.data, err == nil)
}

func (test hardCleanupCase) journal(t *testing.T) (config.Loaded, *cleanup.Journal) {
	t.Helper()
	loaded, err := test.fixture.New(test.options).loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	journal, err := cleanup.ReadJournal(cleanup.JournalPath(loaded.Context))
	if err != nil {
		t.Fatal(err)
	}
	return loaded, journal
}

// An interruption right before or right after any effect of cleanup --hard
// leaves the project data in the yard or in the backup, and the same command
// finishes the cleanup: one replacement yard with the original projects,
// registration and binds, no backup and no journal.
func TestHardCleanupResumesAtEveryInterruption(t *testing.T) {
	interrupt.Sweep(t, interrupt.Case[hardCleanupCase]{
		Setup: newHardCleanupCase,
		Run: func(_ *testing.T, test hardCleanupCase, in *interrupt.Injector) interrupt.Outcome {
			return test.run(in)
		},
		// A finished cleanup leaves nothing to resume; running it again starts a new one.
		Resume: func(t *testing.T, test hardCleanupCase) interrupt.Outcome {
			if loaded, journal := test.journal(t); journal == nil {
				if receipt, err := cleanup.ReadRetirement(loaded.Context); err != nil || receipt == nil {
					t.Fatalf("neither a journal nor a receipt remains: %v", err)
				}
				return interrupt.Outcome{}
			}
			return test.run(&interrupt.Injector{})
		},
		Signature: func(t *testing.T, test hardCleanupCase) any {
			loaded, journal := test.journal(t)
			receipt, err := cleanup.ReadRetirement(loaded.Context)
			if err != nil {
				t.Fatal(err)
			}
			if receipt != nil {
				receipt.Token, receipt.SourceBinding, receipt.NativeBinding = "", "", "" // differ in each run
			}
			content, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			world := test.world
			yard, _ := world.yard()
			signature := interrupt.Tree(t, test.fixture.ConfigHome, "yards/default/identity.json") // a random stable ID
			maps.Copy(signature, map[string]string{"receipt": string(content), "yard": yard.Config["volatile.uuid"] + " " + yard.Status,
				"data": world.data, "backup": world.backup, "world": fmt.Sprint(journal != nil, world.attached, world.binds, world.created)})
			return signature
		},
		Completed: func(t *testing.T, test hardCleanupCase, o interrupt.Outcome) {
			world := test.world
			yard, _ := world.yard()
			if _, journal := test.journal(t); o.Code != 0 || journal != nil || world.data != cleanupWitness || world.backup != "" || world.attached || !world.binds ||
				world.created != 1 || yard.Config["volatile.uuid"] != "replacement-1" || yard.Status != "Running" {
				t.Fatalf("outcome=%+v world=%+v", o, world)
			}
		},
		Interrupted: func(t *testing.T, test hardCleanupCase, p interrupt.Point, o interrupt.Outcome) {
			if o.Code != 1 || !strings.Contains(o.Output, "hard cleanup retained its backup/checkpoint; rerun cleanup --hard for the same yard: ") ||
				test.world.data != cleanupWitness && test.world.backup != cleanupWitness {
				t.Fatalf("%s: outcome=%+v data=%q backup=%q", p, o, test.world.data, test.world.backup)
			}
		},
		Resumed: func(t *testing.T, _ hardCleanupCase, p interrupt.Point, o interrupt.Outcome) {
			if o.Code != 0 {
				t.Fatalf("%s: %+v", p, o)
			}
		},
		MinPoints: 75,
		Require:   []string{"copy", "teardown producer", "teardown yard", "teardown state", "guest restore", "binds", "hooks", "release"},
	})
}

// cleanup --hard refuses before its journal and any effect. A pending journal
// resumes only with the configuration, runtime sources, backup and yard it was
// written for; a refusal then has no effect and keeps the journal bytes.
func TestHardCleanupRefusesAnotherState(t *testing.T) {
	const restore = "operation plan is stale: restore the original configuration and runtime before resuming cleanup"
	second := func(_ *testing.T, test hardCleanupCase) {
		test.world.Instances["subyard/other"] = ports.InstanceInfo{Name: "other", Project: "subyard"}
	}
	project := func(name string, mode domain.ProjectMode) func(*testing.T, hardCleanupCase) {
		return func(t *testing.T, test hardCleanupCase) { test.register(t, name, mode) }
	}
	for _, refusal := range []struct {
		name, cut, want string // without a cut nothing ran before
		arrange         func(*testing.T, hardCleanupCase)
	}{
		{"full uninstall and second instance", "", "finish full installation recovery before hard cleanup", func(t *testing.T, test hardCleanupCase) {
			test.fixture.Write("data.uninstall/plan.json", "{}")
			second(t, test)
		}},
		{"second instance", "", "hard cleanup refuses additional instances in selected project", second},
		{"inherited ownership", "", "selected yard native ownership differs from registration", func(_ *testing.T, test hardCleanupCase) {
			yard, _ := test.world.yard()
			yard.LocalConfig = map[string]string{"user.subyard.managed": "true"}
			test.world.Instances["subyard/yard"] = yard
		}},
		{"missing bind", "", "registered host bind destination differs", project("bound", domain.ProjectBind)},
		{"changed configuration", "copy", restore, func(_ *testing.T, test hardCleanupCase) {
			test.fixture.Write("state/config.env", "LIMITS_MEMORY=3GiB\n")
		}},
		{"changed runtime source", "teardown yard", restore, func(_ *testing.T, test hardCleanupCase) {
			test.fixture.Write("scripts/lib/added.sh", "true\n")
		}},
		{"changed registry", "copy", "operation plan is stale", project("added", domain.ProjectSync)},
		{"lost backup", "teardown yard", "independent cleanup backup is incomplete or has unexpected consumers", func(_ *testing.T, test hardCleanupCase) { test.world.backup = "" }},
		{"yard changed after the approval", "teardown yard", "operation plan is stale: teardown resource set or binding changed", second},
		{"host profile changed after the approval", "teardown yard", "operation plan is stale: teardown resource set or binding changed", func(_ *testing.T, test hardCleanupCase) {
			test.world.shared = []ports.TeardownResource{{Kind: "host-profile", Name: "default", Binding: "foreign"}}
		}},
		{"other replacement yard", "guest restore", "operation plan is stale", func(_ *testing.T, test hardCleanupCase) { test.world.create("foreign") }},
		{"unknown phase", "teardown yard", "unknown hard cleanup checkpoint", func(t *testing.T, test hardCleanupCase) {
			loaded, journal := test.journal(t)
			journal.Phase = "future"
			if err := cleanup.SaveJournal(cleanup.JournalPath(loaded.Context), journal); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			test := newHardCleanupCase(t)
			test.world.shared = []ports.TeardownResource{{Kind: "host-profile", Name: "default", Binding: "original"}}
			if refusal.cut != "" {
				test.world.fail = "before " + refusal.cut
				if o := test.run(&interrupt.Injector{}); o.Code != 1 || !strings.Contains(o.Output, "injected") {
					t.Fatalf("cut at %q: %+v", refusal.cut, o)
				}
			}
			refusal.arrange(t, test)
			loaded, _ := test.journal(t)
			before, _ := os.ReadFile(cleanup.JournalPath(loaded.Context)) // absent without a cut
			test.world.effects = nil
			o := test.run(&interrupt.Injector{})
			after, _ := os.ReadFile(cleanup.JournalPath(loaded.Context))
			if o.Code != 1 || !strings.HasSuffix(o.Output, ": "+refusal.want+"\n") || len(test.world.effects) != 0 || (before != nil) != (refusal.cut != "") || !bytes.Equal(before, after) {
				t.Fatalf("outcome=%+v effects=%v, want %q", o, test.world.effects, refusal.want)
			}
		})
	}
}

// Between the attempts yard network reconcile may save another policy, and the interrupted
// attempt itself takes the devices of an unused bridge or pool out of the host's default profile.
func TestHardCleanupFinishesAfterASharedChange(t *testing.T) {
	profile := ports.TeardownResource{Kind: "host-profile", Name: "default", Binding: "original", Bindings: []string{"without eth0"}}
	for name, change := range map[string]func(hardCleanupCase){
		"saved policy": func(test hardCleanupCase) {
			test.options.NetworkPolicy.Host.(*yardnetworktest.Host).Stored.ETag = "changed"
		},
		"host profile": func(test hardCleanupCase) {
			test.world.shared = []ports.TeardownResource{{Kind: "host-profile", Name: "default", Binding: "without eth0"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			test := newHardCleanupCase(t)
			test.world.shared = []ports.TeardownResource{profile}
			test.world.fail = "after teardown yard"
			if o := test.run(&interrupt.Injector{}); o.Code != 1 || !strings.Contains(o.Output, "injected") {
				t.Fatalf("first attempt: %+v", o)
			}
			change(test)
			if o := test.run(&interrupt.Injector{}); o.Code != 0 || test.world.data != cleanupWitness {
				t.Fatalf("repeat: %+v data=%q", o, test.world.data)
			}
		})
	}
}

// Incus may still create the yard when the interrupted command is repeated at once. The commands
// that change the yard wait for it before anything else, and change nothing if it goes on.
func TestCommandsWaitForIncusAfterAnInterruption(t *testing.T) {
	test := newHardCleanupCase(t)
	test.world.fail = "after stage instance"
	if o := test.run(&interrupt.Injector{}); o.Code != 1 || !strings.Contains(o.Output, "injected") {
		t.Fatalf("first attempt: %+v", o)
	}
	busy := func() error { return errors.New("Incus is still working on this yard") }
	test.world.effects, test.world.busy = nil, busy
	if o := test.run(&interrupt.Injector{}); o.Code != 1 || !strings.Contains(o.Output, busy().Error()) || len(test.world.effects) != 0 {
		t.Fatalf("busy yard: %+v effects=%v", o, test.world.effects)
	}
	waited := false
	test.world.busy = func() error { waited = len(test.world.effects) == 0; return nil }
	if o := test.run(&interrupt.Injector{}); o.Code != 0 || !waited || test.world.data != cleanupWitness {
		t.Fatalf("repeat: %+v waited first=%v", o, waited)
	}
	test.world.effects, test.world.busy = nil, busy
	for _, command := range [][]string{{"init"}, {"stop"}, {"start"}, {"teardown"}} {
		if o := test.run(&interrupt.Injector{}, command...); o.Code != 1 || !strings.Contains(o.Output, busy().Error()) || len(test.world.effects) != 0 {
			t.Fatalf("%v of a busy yard: %+v effects=%v", command, o, test.world.effects)
		}
	}
}
