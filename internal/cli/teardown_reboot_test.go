package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardstate"
)

const earlierBoot = "11111111-1111-4111-8111-111111111111"

// interruptedFullUninstall saves a plan whose file removal is pending, as an
// interruption in boot leaves it, then clears the owner coordination files.
func interruptedFullUninstall(t *testing.T, fixture *cliFixture, boot string, cleared bool) (uninstall.RecoveryStore, uninstall.RecoveryPlan) {
	t.Helper()
	home := fixture.DataHome
	fixture.Write(filepath.Join(home, "state"), "approved", 0600)
	tree, err := uninstall.Capture(filepath.Join(home, "state"))
	if err != nil {
		t.Fatal(err)
	}
	lock, unlock, err := uninstall.OwnerLock(t.Context(), home, nil)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if cleared {
		// A held descriptor keeps the original inode from being reused.
		held, err := os.Open(lock.Path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { held.Close() })
		if err := os.Remove(lock.Path); err != nil {
			t.Fatal(err)
		}
	} else {
		testkit.WriteFile(t, uninstall.OwnerEpochPath(home), []byte("2\n"), 0600)
	}
	store := uninstall.RecoveryStore{Directory: home + ".uninstall", UID: uint32(os.Getuid())}
	if err := os.Rename(testkit.TempDir(t), store.Directory); err != nil {
		t.Fatal(err)
	}
	plan := uninstall.RecoveryPlan{Schema: uninstall.RecoverySchema, Stage: uninstall.RecoveryYardsRemoved, AssetsReady: true,
		Installation: uninstall.Installation{Schema: 1, OperatorUID: store.UID, DataHome: home, ConfigHome: fixture.ConfigHome,
			RuntimeRoot: filepath.Join(fixture.Root, "runtime"), CacheRoot: filepath.Join(fixture.Root, "cache")},
		Trees: []uninstall.Tree{tree}, OwnerLock: &lock, OwnerLockBoot: boot, EpochBefore: 2}
	if _, err := store.Save(plan, nil); err != nil {
		t.Fatal(err)
	}
	return store, plan
}

func adapterStep(apply func()) testkit.AdapterStep {
	return testkit.AdapterStep{Result: domain.AdapterResult{Schema: 1, OperationID: "resume", Status: "ok"},
		Apply: func(domain.AdapterRequest) { apply() }}
}

func TestFullTeardownResumesAcrossHostReboot(t *testing.T) {
	boot := yardstate.BootID()
	if boot == "" {
		t.Skip("this host exposes no boot ID")
	}
	for _, test := range []struct {
		name, boot, epoch, sidecar string
		cleared                    bool
		refusal                    string
	}{
		{name: "rebooted with a cleared /tmp", boot: earlierBoot, cleared: true},
		{name: "rebooted during a plan publication", boot: earlierBoot, cleared: true, sidecar: `{"Schema":2,"Installation"`},
		{name: "rebooted with a persistent /tmp", boot: earlierBoot},
		{name: "rebooted with a foreign epoch", boot: earlierBoot, cleared: true, epoch: "7\n", refusal: "owner epoch changed outside approved cleanup"},
		{name: "cleared without a reboot", boot: boot, cleared: true, refusal: "reboot this host, then run the same command again"},
		{name: "same boot", boot: boot},
		{name: "released plan", boot: ""},
		{name: "released plan with a cleared /tmp", boot: "", cleared: true, refusal: "no supported command continues this plan"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
			store, plan := interruptedFullUninstall(t, fixture, test.boot, test.cleared)
			if test.epoch != "" {
				testkit.WriteFile(t, uninstall.OwnerEpochPath(fixture.DataHome), []byte(test.epoch), 0600)
			}
			if test.sidecar != "" {
				for _, name := range []string{".plan-next", ".refined-plan-next"} {
					testkit.WriteFile(t, filepath.Join(store.Directory, name), []byte(test.sidecar), 0600)
				}
			}
			var removing uninstall.RecoveryPlan
			var bound error
			runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{adapterStep(func() {
				// The privileged helper reads the lock from the published plan.
				removing, _, bound = store.Read()
				if bound == nil {
					bound = uninstall.CheckOwnerLockIdentity(*removing.OwnerLock)
				}
				if _, err := os.Lstat(filepath.Join(store.Directory, ".refined-plan-next")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the earlier boot's refinement remains: %v", err)
				}
				if err := os.Remove(plan.Trees[0].Path); err != nil {
					t.Error(err)
				}
			})}}
			run := fixture.Run(Options{AdapterRunner: runner}, "teardown", "--full", "--yes")
			if test.refusal != "" {
				if run.Code == 0 || !strings.Contains(run.Stderr, test.refusal) || len(runner.Requests) != 0 {
					t.Fatalf("exit=%d removals=%d stderr=%s", run.Code, len(runner.Requests), run.Stderr)
				}
				if saved, _, err := store.Read(); err != nil || saved.OwnerLockBoot != test.boot {
					t.Fatalf("refusal changed the saved plan: %v", err)
				}
				return
			}
			if run.Code != 0 || len(runner.Requests) != 1 {
				t.Fatalf("exit=%d removals=%d stderr=%s", run.Code, len(runner.Requests), run.Stderr)
			}
			want := boot
			if test.boot == "" {
				want = "" // its retained engine still has to read it
			}
			if bound != nil || removing.OwnerLockBoot != want {
				t.Fatalf("removal started under boot %q, want %q: %v", removing.OwnerLockBoot, want, bound)
			}
			if epoch, err := uninstall.ReadOwnerEpoch(fixture.DataHome); err != nil || epoch != plan.EpochBefore+1 {
				t.Fatalf("epoch=%d: %v", epoch, err)
			}
			if _, err := os.Lstat(store.Directory); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery directory remains: %v", err)
			}
		})
	}
}

type promptFunc func() bool

func (prompt promptFunc) Confirm(context.Context, domain.ConfirmationRequest) (bool, error) {
	return prompt(), nil
}

// A resume confirmed after another one rebound the plan must not act on the
// plan it read before.
func TestConcurrentFullTeardownResumesAfterRebootRunOnce(t *testing.T) {
	if yardstate.BootID() == "" {
		t.Skip("this host exposes no boot ID")
	}
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
	store, plan := interruptedFullUninstall(t, fixture, earlierBoot, true)
	first := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Err: errors.New("interrupted removal")}}}
	second := &testkit.ScriptedAdapter{}
	run := fixture.Run(Options{AdapterRunner: second, Prompt: promptFunc(func() bool {
		if run := fixture.Run(Options{AdapterRunner: first}, "teardown", "--full", "--yes"); run.Code == 0 || len(first.Requests) != 1 {
			t.Errorf("first resume: exit=%d removals=%d stderr=%s", run.Code, len(first.Requests), run.Stderr)
		}
		return true
	})}, "teardown", "--full")
	if run.Code == 0 || len(second.Requests) != 0 {
		t.Fatalf("second resume: exit=%d removals=%d stderr=%s", run.Code, len(second.Requests), run.Stderr)
	}
	saved, _, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := uninstall.CheckOwnerLockIdentity(*saved.OwnerLock); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(plan.Trees)
	after, _ := json.Marshal(saved.Trees)
	if string(before) != string(after) {
		t.Fatal("approved targets changed")
	}
}

type yardInventory struct {
	*testkit.Incus
	yards map[string][]ports.TeardownResource
}

func (fake yardInventory) TeardownInventory(_ context.Context, project string) ([]ports.TeardownResource, error) {
	return fake.yards[project], nil
}

// A reboot stops or restarts the yards that an interruption left behind. The
// resume accepts them only as the approved ones, and publishes their live
// bindings with the new lock before anything is removed.
func TestFullTeardownRecognizesYardsAfterHostReboot(t *testing.T) {
	boot := yardstate.BootID()
	if boot == "" {
		t.Skip("this host exposes no boot ID")
	}
	digest := func(letter string) string { return strings.Repeat(letter, 64) }
	fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
	store, plan := interruptedFullUninstall(t, fixture, earlierBoot, true)
	incus := yardInventory{Incus: lifecycleIncus(), yards: map[string][]ports.TeardownResource{}}
	policy := allowTestNetworkPolicy()
	program := fixture.New(Options{Incus: incus, NetworkPolicy: policy})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	live := func(yard, binding, restart string) {
		incus.yards["subyard-"+yard] = []ports.TeardownResource{{Kind: "instance", Name: "yard-" + yard, Binding: digest(binding), RestartBinding: digest(restart)}}
	}
	approved := &teardown.Execution{Full: true, Assessed: true}
	targets := []config.Loaded{loaded, loaded}
	for index, name := range []string{"first", "second"} {
		target := &targets[index].Context
		target.YardName, target.YardInstanceName, target.IncusProject = name, "yard-"+name, "subyard-"+name
		program.teardown().SelectYard(approved, targets[index])
		live(name, "a", "e")
	}
	for index, target := range targets {
		if err := program.teardown().Observe(t.Context(), target, approved); err != nil {
			t.Fatal(err)
		}
		removal, err := policy.PrepareRemoval(t.Context(), networkYard(target.Context))
		if err != nil {
			t.Fatal(err)
		}
		approved.Yards[index].Network = &removal
	}
	plan.Stage, plan.Yards = uninstall.RecoveryProducersStopped, approved.Yards
	delete(incus.yards, "subyard-first") // removed before the interruption
	plan.BindInstances()
	_, binding, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if binding, err = store.Save(plan, &binding); err != nil {
		t.Fatal(err)
	}
	saved := func() (string, uninstall.RecoveryPlan) {
		t.Helper()
		current, tree, err := store.Read()
		if err != nil {
			t.Fatal(err)
		}
		binding = tree
		return current.Yards[1].Snapshot.Resources[0].Binding, current
	}
	resume := func() (fixtureRun, []string) {
		var published []string
		runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{adapterStep(func() {
			current, plan := saved()
			if plan.OwnerLockBoot != boot || uninstall.CheckOwnerLockIdentity(*plan.OwnerLock) != nil {
				t.Error("removal started before the new owner lock was published")
			}
			published = append(published, current)
		})}} // the next step is the interruption
		run := fixture.Run(Options{AdapterRunner: runner, Incus: incus, NetworkPolicy: policy}, "teardown", "--full", "--yes")
		return run, published
	}

	live("first", "b", "f")
	live("second", "b", "f")
	if run, removals := resume(); run.Code == 0 || len(removals) != 0 || !strings.Contains(run.Stderr, "yard first: ") || !strings.Contains(run.Stderr, "yard second: ") || !strings.Contains(run.Stderr, "more than a host reboot changes") {
		t.Fatalf("other instances: exit=%d removals=%d stderr=%s", run.Code, len(removals), run.Stderr)
	}
	delete(incus.yards, "subyard-first")
	if current, plan := saved(); current != digest("a") || plan.OwnerLockBoot != earlierBoot {
		t.Fatal("a refused resume changed the saved plan")
	}
	live("second", "b", "e")
	if run, removals := resume(); !slices.Equal(removals, []string{digest("b")}) {
		t.Fatalf("restarted yard: exit=%d removals=%v stderr=%s", run.Code, removals, run.Stderr)
	}
	// The same boot stays strict, whatever changed, and offers a reboot only
	// where the resume after it accepts the yard.
	foreign := ports.TeardownResource{Kind: "volume", Name: "added", Binding: digest("d")}
	for _, change := range []struct {
		name    string
		restart string
		added   []ports.TeardownResource
		reboot  bool
	}{
		{name: "another instance", restart: "f"},
		{name: "restarted with an added volume", restart: "e", added: []ports.TeardownResource{foreign}},
		{name: "restarted", restart: "e", reboot: true},
	} {
		live("second", "c", change.restart)
		incus.yards["subyard-second"] = append(incus.yards["subyard-second"], change.added...)
		run, _ := resume()
		if run.Code == 0 || !strings.Contains(run.Stderr, "teardown resource set or binding changed") ||
			strings.Contains(run.Stderr, "reboot this host, then run the same command again") != change.reboot {
			t.Fatalf("same boot, %s: exit=%d stderr=%s", change.name, run.Code, run.Stderr)
		}
	}
	current, next := saved()
	if current != digest("b") {
		t.Fatal("the same boot accepted a changed yard")
	}
	next.OwnerLockBoot = earlierBoot
	if _, err := store.Save(next, &binding); err != nil {
		t.Fatal(err)
	}
	if run, removals := resume(); !slices.Equal(removals, []string{digest("c")}) {
		t.Fatalf("second reboot: exit=%d removals=%v stderr=%s", run.Code, removals, run.Stderr)
	}
}

// Each yard is removed with its own settings, whichever yard runs the command.
func TestFullTeardownAdmitsSettingsOfEveryYard(t *testing.T) {
	const script = `#!/bin/bash
case "$1" in
  prepare-lock) ;;
  check-sessions) printf '%s %s/%s\n' "$YARD_NAME" "${SRV_VOLUME_TYPE-}" "${ROOT_DISK_SIZE-}" >> "$HOST_BASE/checked" ;;
  *) exit 1 ;; # the interruption
esac
`
	for _, order := range [][]string{{"plain", "block"}, {"block", "plain"}} {
		for _, resumed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s first/resumed=%t", order[0], resumed), func(t *testing.T) {
				fixture := newFixture(t, withEnv("SUBYARD_OPERATION_ID=resume"))
				store, plan := interruptedFullUninstall(t, fixture, "", false)
				if err := store.Remove(); err != nil {
					t.Fatal(err)
				}
				incus := yardInventory{Incus: lifecycleIncus(), yards: map[string][]ports.TeardownResource{}}
				policy := allowTestNetworkPolicy()
				program := fixture.New(Options{Incus: incus, NetworkPolicy: policy})
				program.effectiveUID = func() int { return 0 }
				loaded, err := program.loadContext("default")
				if err != nil {
					t.Fatal(err)
				}
				base := testkit.TempDir(t)
				execution := &teardown.Execution{Full: true, Assessed: true}
				var targets []config.Loaded
				for _, name := range order {
					target := loaded
					target.Environment = maps.Clone(loaded.Environment)
					target.Environment["HOST_BASE"], target.Context.Paths.HostBase = base, base
					target.Context.YardName, target.Context.YardInstanceName, target.Context.IncusProject = name, "yard-"+name, "subyard-"+name
					target.Environment["UNKNOWN_KEY"] = "never a setting"
					if name == "block" {
						target.Environment["SRV_VOLUME_TYPE"] = "block"
					} else {
						target.Environment["ROOT_DISK_SIZE"] = "10GiB"
					}
					targets = append(targets, target)
					program.teardown().SelectYard(execution, target)
				}
				for index, target := range targets {
					if err := program.teardown().Observe(t.Context(), target, execution); err != nil {
						t.Fatal(err)
					}
					removal, err := policy.PrepareRemoval(t.Context(), networkYard(target.Context))
					if err != nil {
						t.Fatal(err)
					}
					execution.Yards[index].Network = &removal
				}
				path := filepath.Join(fixture.Root, "scripts", "teardown-physical.sh")
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte(script), 0700)
				source, err := uninstall.Capture(path)
				if err != nil {
					t.Fatal(err)
				}
				plan.Stage, plan.OwnerLock, plan.AssetsReady = uninstall.RecoveryPrepared, nil, false
				plan.SourceRoot, plan.SourceAssets, plan.Yards = fixture.Root, []uninstall.Tree{source}, execution.Yards
				if resumed {
					if err := os.Mkdir(store.Directory, 0700); err != nil {
						t.Fatal(err)
					}
					if _, err := store.Save(plan, nil); err != nil {
						t.Fatal(err)
					}
					if err := os.RemoveAll(fixture.ConfigHome); err != nil {
						t.Fatal(err)
					}
					stderr := &strings.Builder{}
					retry := fixture.New(Options{Arguments: []string{"teardown", "--full", "--yes"}, Incus: incus, NetworkPolicy: policy, Stdout: io.Discard, Stderr: stderr})
					retry.effectiveUID = program.effectiveUID
					if code := retry.Run(t.Context()); code == 0 || !strings.Contains(stderr.String(), "exit status 1") {
						t.Fatalf("exit=%d stderr=%s", code, stderr)
					}
				} else {
					lock, unlock, err := uninstall.OwnerLock(t.Context(), fixture.DataHome, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer unlock()
					program.ownerMutationLock = &lock
					execution.RecoveryPlan = plan
					orchestrator := program.operationOrchestrator("resume", targets[0], nil, nil)
					operation, err := orchestrator.PlanAction(t.Context(), targets[0].Context, "teardown", domain.RemoteOnController, "yard.teardown.full", domain.ActionDelta{Changed: true, Consequences: []string{"remove every yard"}}, true)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := program.teardown().Execute(t.Context(), orchestrator, targets[0], operation, execution, io.Discard); err == nil || !strings.Contains(err.Error(), "exit status 1") {
						t.Fatal(err)
					}
					for _, key := range []string{"UNKNOWN_KEY", "SRV_VOLUME_SIZE"} {
						_, _, err := orchestrator.Runner.Run(t.Context(), domain.AdapterRequest{Schema: domain.AdapterProtocolSchema, OperationID: "resume",
							Adapter: "teardown", Action: "check-sessions", Context: map[string]string{key: "value"}}, nil)
						if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q is not allowed", key)) {
							t.Errorf("a key of no yard was admitted: %v", err)
						}
					}
				}
				want := map[string]string{"plain": "plain /10GiB\n", "block": "block block/\n"}
				if checked, err := os.ReadFile(filepath.Join(base, "checked")); err != nil || string(checked) != want[order[0]]+want[order[1]] {
					t.Fatalf("checked yards %q: %v", checked, err)
				}
			})
		}
	}
}

// The first publication carries everything a resume after a reboot relies on.
func TestFullTeardownRecordsBootAndInstancesBeforeRemoval(t *testing.T) {
	boot := yardstate.BootID()
	if boot == "" {
		t.Skip("this host exposes no boot ID")
	}
	fixture := newFixture(t)
	store, plan := interruptedFullUninstall(t, fixture, "", false)
	if err := store.Remove(); err != nil {
		t.Fatal(err)
	}
	lock, unlock, err := uninstall.OwnerLock(t.Context(), fixture.DataHome, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	program := fixture.New(Options{AdapterRunner: &testkit.ScriptedAdapter{}})
	program.ownerMutationLock = &lock
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("e", 64)
	plan.Stage, plan.OwnerLock = uninstall.RecoveryPrepared, nil
	plan.Yards = []uninstall.RecoveryYard{{Context: loaded.Context, Snapshot: &uninstall.TeardownSnapshot{
		Resources: []ports.TeardownResource{{Kind: "instance", Name: "yard", Binding: strings.Repeat("a", 64), RestartBinding: digest}}}}}
	execution := &teardown.Execution{Full: true, Assessed: true, RecoveryPlan: plan}
	orchestrator := &application.Orchestrator{Runner: &testkit.ScriptedAdapter{}}
	if _, err := program.teardown().Execute(t.Context(), orchestrator, loaded, domain.OperationPlan{OperationID: "fresh"}, execution, io.Discard); err == nil {
		t.Fatal("removal completed without an adapter")
	}
	saved, _, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if saved.OwnerLockBoot != boot || saved.OwnerLock == nil || saved.Yards[0].RestartBindings["yard"] != digest {
		t.Fatalf("saved boot=%q lock=%v instances=%v", saved.OwnerLockBoot, saved.OwnerLock, saved.Yards[0].RestartBindings)
	}
}
