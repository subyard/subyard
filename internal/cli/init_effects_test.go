package cli

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

// initWorld traces what init changes, in order: the root prompt, the stages and
// hooks of its platform and, between two of them, the files of the
// configuration home and the status of the setup history. Files written in one
// such gap are sorted by path.
type initWorld struct {
	rootPlatformFixture
	t       *testing.T
	fixture *cliFixture
	in      *interrupt.Injector
	files   map[string]string
	history string
	trace   []string
}

func (world *initWorld) note(effects ...string) {
	world.t.Helper()
	files := interrupt.Tree(world.t, world.fixture.ConfigHome, "generated/*.lock", "generated/integration-locks")
	paths := slices.Collect(maps.Keys(files))
	for path := range world.files {
		if _, ok := files[path]; !ok {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	for _, path := range paths {
		now, exists := files[path]
		switch before, existed := world.files[path]; {
		case !exists:
			world.trace = append(world.trace, "remove "+path)
		case existed && before != now:
			world.trace = append(world.trace, "rewrite "+path)
		case !existed && !strings.HasPrefix(now, "dir "):
			world.trace = append(world.trace, "write "+path)
		}
	}
	world.files = files
	records, err := audit.SetupHistory{Home: world.fixture.DataHome}.Read(1)
	if err != nil {
		world.t.Fatal(err)
	}
	if len(records) != 0 && world.history != records[0].AttemptID+records[0].Status {
		world.history = records[0].AttemptID + records[0].Status
		world.trace = append(world.trace, "history "+records[0].Status)
	}
	world.trace = append(world.trace, effects...)
}

func (world *initWorld) effect(name string, apply func() error) error {
	world.note()
	if err := world.in.Hit("before", name); err != nil {
		return err
	}
	world.note(name)
	if err := apply(); err != nil {
		return err
	}
	return world.in.Hit("after", name)
}

// CheckStage finds power pending until finalize has committed it, as the native
// platform does: without that, a continued init would leave finalize out.
func (world *initWorld) CheckStage(ctx context.Context, stage ports.ReconcileStageID) (bool, error) {
	if stage == ports.ReconcileStagePower && !world.converged[ports.ReconcileStageFinalize] {
		return false, nil
	}
	return world.rootPlatformFixture.CheckStage(ctx, stage)
}

func (world *initWorld) ApplyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	return world.effect(string(stage), func() error { return world.rootPlatformFixture.ApplyStage(ctx, stage) })
}

func (world *initWorld) RunProjectHooks(ctx context.Context) error {
	return world.effect("hooks", func() error { return world.rootPlatformFixture.RunProjectHooks(ctx) })
}

// RefreshProfiles only warns when it fails, so it is no interruption point.
func (world *initWorld) RefreshProfiles(ctx context.Context) error {
	world.note("profiles")
	return world.rootPlatformFixture.RefreshProfiles(ctx)
}

// run starts at a terminal of an ordinary account without a root authorization.
func (world *initWorld) run(in *interrupt.Injector) interrupt.Outcome {
	world.in, world.trace = in, nil
	if err := os.RemoveAll(filepath.Join(world.fixture.Root, "authorized")); err != nil {
		world.t.Fatal(err)
	}
	var output strings.Builder
	program := asRootless(world.fixture.New(Options{Arguments: []string{"-Y", "fresh", "init", "--yes"},
		InitPlatform: world, Stdin: strings.NewReader(""), Stdout: &output, Stderr: &output}), true)
	program.operatorTerminal = func() bool { world.note("root prompt"); return true }
	code := program.Run(context.Background())
	world.note()
	return interrupt.Outcome{Code: code, Output: output.String()}
}

// newInitWorld is a host without the named yard fresh. Every stage is pending;
// Incus and power need root.
func newInitWorld(t *testing.T) *initWorld {
	t.Helper()
	fixture := emptyNamedFixture(t, withCommands("sudo"))
	authorized := filepath.Join(fixture.Root, "authorized")
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{Script: "[ -e '" + authorized + "' ]"}).
		On(testkit.Match{Tool: "sudo", Args: []string{"-v"}}, testkit.Reply{Script: ": > '" + authorized + "'"})
	world := &initWorld{t: t, fixture: fixture, rootPlatformFixture: rootPlatformFixture{newInitPlatformFixture(),
		map[ports.ReconcileStageID]string{ports.ReconcileStageIncus: "install Incus", ports.ReconcileStagePower: "change power"}}}
	clear(world.converged)
	world.note()
	return world
}

var firstInitEffects = []string{
	"history unfinished", "root prompt",
	"incus", // before anything of the yard is saved
	"write host-id", "write yards/fresh/config.env", "write yards/fresh/identity.json",
	"project", "network", "network-policy", "power-import", "instance", "mounts", "provision", "test-vms", "ssh",
	"profile-services", "git-identity", "extras", "power", "keys", "security", "profile-runtimes",
	"profiles", "hooks", "finalize", "history success",
}

// init asks for root once, before its first change, and only for a step that
// uses it. The history has the attempt as unfinished before that prompt.
func TestInitOrdersItsEffects(t *testing.T) {
	world := newInitWorld(t)
	run := func(name string, want ...string) {
		t.Helper()
		if o := world.run(&interrupt.Injector{}); o.Code != 0 || !slices.Equal(world.trace, want) {
			t.Fatalf("%s: effects\n%q, want\n%q: %+v", name, world.trace, want, o)
		}
	}
	run("first", firstInitEffects...)
	run("repeated", "history unfinished", "profiles", "hooks", "history success")
	world.converged[ports.ReconcileStageKeys] = false
	run("a pending stage without root", "history unfinished", "keys", "profiles", "hooks", "history success")
	world.converged[ports.ReconcileStagePower] = false
	run("a pending stage with root", "history unfinished", "root prompt", "power", "profiles", "hooks", "history success")
	world.hooksApplicable = false
	run("repeated without hooks", "history unfinished", "profiles", "history success")
}

// An init interrupted right before or after any effect fails, and the next one
// does what is left, again from power until finalize has committed it. It asks
// for root again if a remaining stage uses it.
func TestInitContinuesAfterEveryInterruption(t *testing.T) {
	interrupted := map[*initWorld][]string{}
	interrupt.Sweep(t, interrupt.Case[*initWorld]{
		Setup: newInitWorld,
		Run:   func(_ *testing.T, world *initWorld, in *interrupt.Injector) interrupt.Outcome { return world.run(in) },
		Signature: func(_ *testing.T, world *initWorld) any {
			state := maps.Clone(world.files)
			delete(state, "yards/fresh/identity.json") // a random stable ID
			for stage := range world.converged {
				state["stage "+string(stage)] = "converged"
			}
			return state
		},
		Completed: func(t *testing.T, world *initWorld, o interrupt.Outcome) {
			if o.Code != 0 || !slices.Equal(world.trace, firstInitEffects) {
				t.Fatalf("effects %q: %+v", world.trace, o)
			}
		},
		Interrupted: func(t *testing.T, world *initWorld, p interrupt.Point, o interrupt.Outcome) {
			done, last := world.trace[:len(world.trace)-1], world.trace[len(world.trace)-1]
			if o.Code != 1 || last != "history failure" || !slices.Equal(done, firstInitEffects[:len(done)]) {
				t.Fatalf("%s: effects %q: %+v", p, world.trace, o)
			}
			interrupted[world] = done
		},
		Resumed: func(t *testing.T, world *initWorld, p interrupt.Point, o interrupt.Outcome) {
			done, repeated := interrupted[world], []string{"history unfinished", "profiles", "hooks"}
			if !slices.Contains(done, "finalize") {
				repeated = append(repeated, "root prompt", "power")
			}
			var want []string
			for _, effect := range firstInitEffects {
				if !slices.Contains(done, effect) || slices.Contains(repeated, effect) {
					want = append(want, effect)
				}
			}
			if o.Code != 0 || !slices.Equal(world.trace, want) {
				t.Fatalf("%s: effects\n%q, want\n%q: %+v", p, world.trace, want, o)
			}
		},
		MinPoints: 38,
	})
}
