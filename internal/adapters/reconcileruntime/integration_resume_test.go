package reconcileruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

// Keep the real inventory protocol and bytes; only the guest transport and
// opaque lifecycle commands are substituted. All writes stay in /tmp.
type interruptedInventoryExecutor struct {
	configInventoryFixture
	retryableIntegrationExecutor
	cut       string
	committed bool
}

func newInterruptedInventoryExecutor(t *testing.T) *interruptedInventoryExecutor {
	t.Helper()
	f := &interruptedInventoryExecutor{configInventoryFixture: newConfigInventoryFixture(t)}
	// Model the fixture account's actual primary group, not a guest-only group.
	f.program = strings.NewReplacer(
		"os.fchown(stream.fileno(), uid, uid)", "os.fchown(stream.fileno(), uid, os.getgid())",
		"os.chown(directory, uid, uid if gid is None else gid)", "os.chown(directory, uid, os.getgid() if gid is None else gid)",
		"group = entry.get('gid', owner) if entry['kind'] == 'link' else owner", "group = entry.get('gid', os.getgid()) if entry['kind'] == 'link' else os.getgid()",
	).Replace(f.program)
	return f
}

func TestInstalledReadinessPreservesFailedInitIntent(t *testing.T) {
	for _, labelled := range []bool{false, true} {
		t.Run(fmt.Sprintf("leftover-pending=%t", labelled), func(t *testing.T) {
			executor := newInterruptedInventoryExecutor(t)
			root := testkit.TempDir(t)
			if err := os.Mkdir(filepath.Join(root, "config"), 0700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(root, "config/projects-changed.sh"), []byte("#!/bin/sh\nexit 0\n"), 0755)
			runtime := Runtime{RepositoryRoot: root, Executor: executor, Integrations: []profile.IntegrationDefinition{},
				Incus: &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "Running"}}},
				Yard:  domain.Context{DevUser: "dev", DevUID: os.Getuid()}}
			ctx := context.Background()
			installed, err := runtime.integrationArtifactsPhase("apply")
			if err != nil {
				t.Fatal(err)
			}
			inventory := func(mode string, entries []integrationArtifact) {
				t.Helper()
				if _, err := runtime.integrationInventory(ctx, mode, entries, ""); err != nil {
					t.Fatal(err)
				}
			}
			inventory("apply", installed)
			inventory("commit", installed)
			runtime = runtime.WithInstalledConfiguration()
			if labelled {
				inventory("apply", installed)
			}
			before, err := runtime.IntegrationPlan(ctx)
			if err != nil || before.InstalledChanged() {
				t.Fatalf("installed baseline: %#v %v", before, err)
			}
			if !labelled {
				// Labels appearing between inspect and converge change the bound
				// state. Observation itself must never cause this write.
				inventory("apply", installed)
				pending, err := runtime.IntegrationPlan(ctx)
				if err != nil || !pending.Changed || pending.Fingerprint == before.Fingerprint ||
					!errors.Is(CheckIntegrationPlan(before, pending), domain.ErrPlanStale) {
					t.Fatalf("intervening apply was not guarded as stale: %#v %v", pending, err)
				}
				inventory("commit", installed)
				committed, err := runtime.IntegrationPlan(ctx)
				if err != nil || committed.StateBinding() != before.StateBinding() || CheckIntegrationPlan(pending, committed) != nil {
					t.Fatalf("finishing redundant intent did not restore the original plan: %#v %v", committed, err)
				}
			}
			// Init selects a new integration. It labels the shared installed files
			// and writes the new config, then native provisioning fails before commit.
			payload := []byte("pending integration config\n")
			desired := append(append([]integrationArtifact{}, installed...), integrationArtifact{
				ID: "sample", Kind: "file", Path: executor.home + "/new-config", Mode: 0644,
				Digest: fmt.Sprintf("%x", sha256.Sum256(payload)), Content: base64.StdEncoding.EncodeToString(payload)})
			inventory("apply", desired)
			path := executor.state + "/inventory.json"
			saved := mustReadIntegrationFile(t, path)
			first, err := runtime.IntegrationPlan(ctx)
			if err != nil || !first.Changed || first.InstalledChanged() {
				t.Fatalf("failed init revoked installed readiness or lost apply tail: %#v %v", first, err)
			}
			second, err := runtime.IntegrationPlan(ctx)
			if err != nil || first.StateBinding() != second.StateBinding() || !bytes.Equal(saved, mustReadIntegrationFile(t, path)) {
				t.Fatalf("unchanged observation moved the plan or wrote inventory: %v", err)
			}
			executor.serviceChanged = true
			drift, err := runtime.IntegrationPlan(ctx)
			if err != nil || !drift.InstalledChanged() {
				t.Fatalf("pending init hid installed service drift: %#v %v", drift, err)
			}
			executor.serviceChanged = false
			// Real installed drift must still require repair and retain its refusal.
			file := executor.home + "/projects-changed"
			testkit.WriteFile(t, file, []byte("foreign bytes"), 0755)
			if _, err := runtime.IntegrationPlan(ctx); err == nil {
				t.Fatal("pending init hid foreign installed bytes")
			}
		})
	}
}

func mustReadIntegrationFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (f *interruptedInventoryExecutor) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	point := ""
	var result ports.InstanceExecResult
	var err error
	if len(request.Command) >= 5 && request.Command[0] == "python3" && request.Command[3] == IntegrationInventoryReader() {
		point = request.Command[4]
		if point == "observe-applied" && f.committed {
			point = "verify"
		}
		mode := request.Command[4]
		// Relocate source-owned absolute destinations without altering digests.
		request.Stdin = bytes.ReplaceAll(request.Stdin, []byte("/usr/local/libexec/subyard/"), []byte(f.home+"/"))
		request.Stdin = bytes.ReplaceAll(request.Stdin, []byte("/etc/subyard/"), []byte(f.home+"/"))
		var input map[string]any
		_ = json.Unmarshal(request.Stdin, &input)
		input["home"], input["uid"] = f.home, os.Getuid()
		request.Stdin, _ = json.Marshal(input)
		command := exec.CommandContext(ctx, "python3", "-B", "-c", f.program, mode)
		command.Stdin = bytes.NewReader(request.Stdin)
		result.Stdout, err = command.Output()
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			result.ExitCode, result.Stderr = failure.ExitCode(), failure.Stderr
		}
	} else {
		result, err = f.retryableIntegrationExecutor.Exec(ctx, project, instance, request)
		if strings.Contains(strings.Join(request.Command, " "), "exec timeout --kill-after=5s 120s") {
			point = "hooks"
		}
	}
	if point == "commit" {
		f.committed = true
	}
	if err == nil && f.cut != "" && point == f.cut {
		f.cut = ""
		return ports.InstanceExecResult{ExitCode: 1}, errors.New("fixture interruption after " + point)
	}
	return result, err
}

func TestIntegrationInterruptedInstalledApplyFinishesInventoryTail(t *testing.T) {
	for _, cut := range []string{"apply", "lifecycle", "hooks", "commit", "verify", "capture-settings"} {
		t.Run(cut, func(t *testing.T) {
			root := testkit.TempDir(t)
			cutPath := filepath.Join(root, "cut")
			for _, name := range []string{"config/projects-changed.sh", "scripts/reconcile-integrations.sh"} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, filepath.Join(root, name), []byte("#!/bin/sh\nif [ -s \"$CUT\" ]; then : > \"$CUT\"; exit 1; fi\nexit 0\n"), 0755)
			}
			executor := newInterruptedInventoryExecutor(t)
			runtime := Runtime{RepositoryRoot: root, Executor: executor, Environment: []string{"CUT=" + cutPath},
				Incus: &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "Running"}}},
				Yard:  domain.Context{YardName: "sample", IncusProject: "sample", YardInstanceName: "sample", DevUser: "dev", DevUID: os.Getuid()}}
			apply := func() error {
				plan, err := runtime.IntegrationPlan(context.Background())
				if err != nil {
					return err
				}
				return runtime.ApplyIntegrations(context.Background(), plan)
			}
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			// Simulate drift repair in the installed view, then interruption after
			// the inventory intent and desired artifacts have been published.
			runtime.appliedIntegrationInspection = true
			executor.serviceChanged, executor.cut, executor.committed = true, cut, false
			if cut == "lifecycle" {
				testkit.WriteFile(t, cutPath, []byte("1"), 0600)
				executor.cut = ""
			}
			if err := apply(); err == nil {
				t.Fatal("interruption did not fire")
			}
			if cut == "apply" {
				entry := executor.read()["entries"].([]any)[0].(map[string]any)
				path := entry["path"].(string)
				owned, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte("foreign bytes"), info.Mode().Perm())
				if err := apply(); err == nil {
					t.Fatal("pending intent accepted arbitrary bytes")
				}
				foreign, _ := os.ReadFile(path)
				if string(foreign) != "foreign bytes" {
					t.Fatal("foreign artifact was changed")
				}
				testkit.WriteFile(t, path, owned, info.Mode().Perm())
			}
			if err := apply(); err != nil {
				t.Fatalf("resume: %v", err)
			}
			for _, value := range executor.read()["entries"].([]any) {
				entry := value.(map[string]any)
				if entry["pending_digest"] != nil || entry["uncommitted"] != nil {
					t.Fatal("resume left inventory pending", entry)
				}
			}
			before := executor.hookAttempts
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			if executor.hookAttempts != before {
				t.Fatal("repeat reran hooks")
			}
		})
	}
}

// An installed integration this release cannot read, such as one a newer
// release installed before a rollback, is not repaired away by the installed
// view: its records and files stay for the pending yard init to retire.
func TestInstalledViewKeepsUnreadIntegrationRecordsForInit(t *testing.T) {
	setup := func(t *testing.T, newer func(home string, installed []integrationArtifact) []integrationArtifact) (Runtime, Runtime, []integrationArtifact, *interruptedInventoryExecutor) {
		t.Helper()
		executor := newInterruptedInventoryExecutor(t)
		root := testkit.TempDir(t)
		if err := os.Mkdir(filepath.Join(root, "config"), 0700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(root, "config/projects-changed.sh"), []byte("#!/bin/sh\nexit 0\n"), 0755)
		runtime := Runtime{RepositoryRoot: root, Executor: executor, Integrations: []profile.IntegrationDefinition{},
			Incus: &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "Running"}}},
			Yard:  domain.Context{DevUser: "dev", DevUID: os.Getuid()}}
		installed, err := runtime.integrationArtifactsPhase("apply")
		if err != nil {
			t.Fatal(err)
		}
		entries := newer(executor.home, installed)
		for _, mode := range []string{"apply", "commit"} {
			if _, err := runtime.integrationInventory(context.Background(), mode, entries, ""); err != nil {
				t.Fatal(err)
			}
		}
		repair := runtime.WithInstalledConfiguration()
		repair.UnreadInstalled = []string{"futuretool"}
		return runtime, repair, installed, executor
	}
	futureFile := func(path string) integrationArtifact {
		payload := []byte("newer release config\n")
		return integrationArtifact{ID: "futuretool", Kind: "file", Path: path, Mode: 0644,
			Digest: fmt.Sprintf("%x", sha256.Sum256(payload)), Content: base64.StdEncoding.EncodeToString(payload)}
	}
	ctx := context.Background()
	inventory := func(t *testing.T, runtime Runtime, mode string, entries []integrationArtifact) {
		t.Helper()
		if _, err := runtime.integrationInventory(ctx, mode, entries, ""); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("kept-until-init", func(t *testing.T) {
		var future string
		runtime, repair, installed, executor := setup(t, func(home string, installed []integrationArtifact) []integrationArtifact {
			future = home + "/future-config"
			return append(slices.Clone(installed), futureFile(future))
		})
		plan, err := repair.IntegrationPlan(ctx)
		if err != nil || plan.Changed {
			t.Fatalf("installed view would retire the unread integration: %#v %v", plan, err)
		}
		inventory(t, repair, "apply", installed)
		inventory(t, repair, "commit", installed)
		if _, err := os.Stat(future); err != nil {
			t.Fatalf("installed-view repair removed the unread integration's file: %v", err)
		}
		if !strings.Contains(string(mustReadIntegrationFile(t, executor.state+"/inventory.json")), "futuretool") {
			t.Fatal("installed-view repair forgot the unread integration's records")
		}
		// Ordinary init with a selection without it retires the records.
		init, err := runtime.IntegrationPlan(ctx)
		if err != nil || !init.Changed {
			t.Fatalf("init does not retire the unread integration: %#v %v", init, err)
		}
		inventory(t, runtime, "apply", installed)
		inventory(t, runtime, "commit", installed)
		if _, err := os.Stat(future); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("init kept the unread integration's file: %v", err)
		}
	})

	// The newer release moved a known owner's path to the unread integration;
	// the repair would rewrite it before init retires the record.
	t.Run("path-collision-refuses", func(t *testing.T) {
		known := func(kind, path string) integrationArtifact {
			payload := []byte("{\"older\": true}\n")
			entry := integrationArtifact{ID: "known", Kind: kind, Path: path, Mode: 0644,
				Digest: fmt.Sprintf("%x", sha256.Sum256(payload)), Content: base64.StdEncoding.EncodeToString(payload)}
			if kind == "structured" {
				entry.Format, entry.Content, entry.Mode = "json", "", 0
			}
			return entry
		}
		// The unread record's path, the path the older release requests, and
		// whether the retained file is absent.
		for _, test := range []struct {
			name, retained, requested, kind string
			absent                          bool
		}{
			{"same-kind", "/settings.json", "/settings.json", "file", false},
			{"cross-kind", "/settings.json", "/settings.json", "structured", false},
			{"ancestor", "/tool/prefs", "/tool", "file", true},
			{"descendant", "/tool", "/tool/prefs", "file", false},
		} {
			t.Run(test.name, func(t *testing.T) {
				var home string
				_, repair, installed, executor := setup(t, func(fixtureHome string, installed []integrationArtifact) []integrationArtifact {
					home = fixtureHome
					if err := os.MkdirAll(filepath.Dir(home+test.retained), 0700); err != nil {
						t.Fatal(err)
					}
					return append(slices.Clone(installed), futureFile(home+test.retained))
				})
				if test.absent {
					if err := os.RemoveAll(filepath.Dir(home + test.retained)); err != nil {
						t.Fatal(err)
					}
				}
				state := func() string {
					inventory := mustReadIntegrationFile(t, executor.state+"/inventory.json")
					files := ""
					for _, path := range []string{home + test.retained, home + test.requested} {
						data, err := os.ReadFile(path)
						files += fmt.Sprintf("%s:%q:%v;", path, data, errors.Is(err, os.ErrNotExist))
					}
					return string(inventory) + files
				}
				before := state()
				requested := append(slices.Clone(installed), known(test.kind, home+test.requested))
				if _, err := repair.integrationInventory(ctx, "apply", requested, ""); err == nil {
					t.Fatal("repair applied a path that overlaps an unread record")
				}
				if state() != before {
					t.Fatal("refused repair changed the inventory or the overlapping paths")
				}
			})
		}
	})

	// A kept record's path is init's to validate: an unreadable path does not
	// block the unrelated repair.
	t.Run("kept-path-not-read", func(t *testing.T) {
		var directory string
		_, repair, _, _ := setup(t, func(home string, installed []integrationArtifact) []integrationArtifact {
			directory = home + "/tool"
			if err := os.Mkdir(directory, 0700); err != nil {
				t.Fatal(err)
			}
			return append(slices.Clone(installed), futureFile(directory+"/prefs"))
		})
		if err := os.RemoveAll(directory); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(testkit.TempDir(t), directory); err != nil {
			t.Fatal(err)
		}
		if plan, err := repair.IntegrationPlan(ctx); err != nil || plan.Changed {
			t.Fatalf("kept record blocked the repair: %#v %v", plan, err)
		}
	})
}

// While the installed view keeps an unread integration's records, a deselected
// persist path may be that integration's: its transfer is left to yard init.
func TestInstalledViewLeavesDeselectedPersistToInit(t *testing.T) {
	runtime := Runtime{Integrations: []profile.IntegrationDefinition{{Name: "older"}},
		Environment: []string{"AGENT_older_PERSIST=.sessions:/srv/agents/sessions"}, Yard: domain.Context{DevUser: "dev"}}
	for _, test := range []struct {
		runtime Runtime
		want    int
	}{
		{runtime, 1},
		{runtime.WithInstalledConfiguration(), 1},
		{func() Runtime {
			repair := runtime.WithInstalledConfiguration()
			repair.UnreadInstalled = []string{"futuretool"}
			return repair
		}(), 0},
	} {
		mappings, err := test.runtime.transferMappings(nil)
		if err != nil || len(mappings) != test.want {
			t.Fatalf("unread %v: mappings %#v %v", test.runtime.UnreadInstalled, mappings, err)
		}
	}
}
