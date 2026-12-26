package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
)

func TestTeardownScopeSelectionPrecedesConsent(t *testing.T) {
	for _, test := range []struct {
		name, input    string
		arguments      []string
		terminal       bool
		assume         string
		full, declined bool
	}{
		{name: "default", input: "\nyes\n", terminal: true},
		{name: "full", input: "2\nyes\n", terminal: true, full: true},
		{name: "cancel", input: "q\n", terminal: true, declined: true},
		{name: "EOF", terminal: true, declined: true},
		{name: "non terminal", input: "2\n"},
		{name: "automation", input: "2\n", terminal: true, arguments: []string{"--yes"}},
		{name: "environment automation", input: "2\n", terminal: true, assume: "1"},
		{name: "explicit full", arguments: []string{"--full"}, full: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := strings.NewReader(test.input)
			output := &bytes.Buffer{}
			program := &CLI{env: map[string]string{"ASSUME_YES": test.assume}, options: Options{Stdin: input, Stdout: output}, engine: engine{promptInputTerminal: func() bool { return test.terminal }}}
			arguments, err := program.chooseTeardownScope(domain.Context{YardName: "selected", AccessKind: domain.AccessLocal}, test.arguments)
			if test.declined {
				if !errors.Is(err, domain.ErrOperationDeclined) {
					t.Fatalf("decline=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			execution, err := prepareTeardownExecution(arguments)
			if err != nil || execution.full != test.full {
				t.Fatalf("execution=%#v err=%v", execution, err)
			}
			if test.input == "\nyes\n" || test.input == "2\nyes\n" {
				remaining, _ := io.ReadAll(input)
				if string(remaining) != "yes\n" {
					t.Fatalf("scope consumed consent: %q", remaining)
				}
				if !strings.Contains(output.String(), "selected on this local owner host") {
					t.Fatal(output.String())
				}
			}
			if strings.Contains(output.String(), "Proceed?") {
				t.Fatal("scope asked for deletion consent")
			}
		})
	}
}

func TestTeardownBindsUnusedDockerMask(t *testing.T) {
	for _, test := range []struct {
		name                                string
		keepData, neighbor, invalid, remove bool
	}{
		{name: "last user", remove: true},
		{name: "stopped neighbor", neighbor: true},
		{name: "keep data", keepData: true},
		{name: "non-empty file", invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			program, loaded, incus, _, fixture := teardownResetFixture(t)
			mask := filepath.Join(loaded.Context.Paths.DataHome, "docker-apparmor-disabled")
			contents := ""
			if test.invalid {
				contents = "foreign file"
			}
			fixture.Write(mask, contents, 0644)
			devices := map[string]map[string]string{"mask": {"source": mask}}
			incus.Instances["yard"] = ports.InstanceInfo{Project: loaded.Context.IncusProject, Devices: devices}
			if test.neighbor {
				incus.Instances["neighbor"] = ports.InstanceInfo{Project: "peer", Status: "Stopped", Devices: devices}
			}
			execution := &teardownExecution{keepData: test.keepData}
			if err := program.teardown().observeTeardownExecution(context.Background(), loaded, execution); err != nil {
				t.Fatal(err)
			}
			artifacts := execution.snapshot().Artifacts
			bound := slices.ContainsFunc(artifacts, func(a ports.TeardownArtifact) bool { return a.Path == mask && a.Binding != "" })
			if bound != test.remove {
				t.Fatalf("mask selected = %t, want %t", bound, test.remove)
			}
			if bound {
				if err := uninstall.RemoveArtifact(context.Background(), mask, ports.ArtifactBindings(artifacts)); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(mask); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("last user's mask survived teardown: %v", err)
				}
			}
		})
	}
}

func TestFullTeardownSnapshotCanonicalizesNativePartialPeers(t *testing.T) {
	program, loaded, incus, _, _ := teardownResetFixture(t)
	execution := &fullTeardown{}
	order := []string{"default", "neighbor", "stopped", "partial"}
	for _, name := range order {
		execution.Yards = append(execution.Yards, uninstall.RecoveryYard{Context: domain.Context{YardName: name}})
	}
	fresh, err := program.teardown().captureTeardownSnapshot(context.Background(), loaded, incus.Reconcile, nil, execution.contexts())
	if err != nil {
		t.Fatal(err)
	}
	approved := *fresh
	approved.Registered = execution.contexts()
	if err := checkTeardownSnapshot(&approved, fresh); err != nil {
		t.Fatal("unchanged native-only partial peer rejected", err)
	}
	for index, yard := range execution.Yards {
		if yard.Context.YardName != order[index] {
			t.Fatal("canonical peer projection changed execution order")
		}
	}
	fresh.Registered[1].SSHPort++
	if err := checkTeardownSnapshot(&approved, fresh); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatal("changed peer fact was admitted", err)
	}
}

func TestTeardownPendingRecoveryRejectsOriginalInvalidFlags(t *testing.T) {
	for _, flags := range [][]string{{"--full", "--keep-data", "--yes"}, {"--full", "--unknown", "--yes"}, {"--full", "--help", "--yes"}} {
		fixture := newFixture(t)
		root := fixture.Root
		home := filepath.Join(root, "data")
		directory := home + ".uninstall"
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
		original := uninstall.RecoveryPlan{Schema: uninstall.RecoverySchema, Installation: uninstall.Installation{Schema: 1, OperatorUID: uint32(os.Getuid()), DataHome: home, ConfigHome: filepath.Join(root, "state"), RuntimeRoot: filepath.Join(root, "runtime"), CacheRoot: filepath.Join(root, "cache")}, Stage: uninstall.RecoveryPrepared}
		body, _ := json.Marshal(original)
		path := filepath.Join(directory, ".plan-next")
		fixture.Write(path, string(body), 0600)
		prompt := &testkit.Prompt{Answers: []bool{true}}
		program := fixture.New(Options{Arguments: append([]string{"teardown"}, flags...), Prompt: prompt, Stdout: io.Discard, Stderr: io.Discard})
		want := 2
		if slices.Contains(flags, "--help") {
			want = 0
		}
		if code := program.Run(context.Background()); code != want || len(prompt.Requests) != 0 {
			t.Fatal("invalid original flags entered recovery", flags, code)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, body) {
			t.Fatal("invalid flags changed original recovery", err)
		}
		if entries, err := os.ReadDir(directory); err != nil || len(entries) != 1 {
			t.Fatal("invalid flags mutated pending inventory", err)
		}
	}
}

type fullOwnershipFixture struct {
	*testkit.Incus
	owner       ports.InstallationYard
	inventories int
	shared      []ports.TeardownResource
}

func (fake *fullOwnershipFixture) InstallationYards(context.Context) ([]ports.InstallationYard, error) {
	if fake.owner.Project == "" {
		return nil, nil
	}
	return []ports.InstallationYard{fake.owner}, nil
}

func (fake *fullOwnershipFixture) InstallationSharedInventory(context.Context, string, string) ([]ports.TeardownResource, error) {
	return fake.shared, nil
}

func (fake *fullOwnershipFixture) TeardownInventory(ctx context.Context, project string) ([]ports.TeardownResource, error) {
	fake.inventories++
	return fake.Incus.TeardownInventory(ctx, project)
}

func (fake *fullOwnershipFixture) ReconcileState(ctx context.Context, project, instance, pool, volume, network string) (ports.ReconcileState, error) {
	state, err := fake.Incus.ReconcileState(ctx, project, instance, pool, volume, network)
	if fake.owner.Context != nil {
		state.ProjectFound = project == fake.owner.Project
		state.ProfileFound, state.InstanceFound = state.ProjectFound, false
	}
	return state, err
}

func TestFullTeardownClassifiesNativeOwnershipBeforeDestructiveInventory(t *testing.T) {
	for _, kind := range []string{"same-uid-other-data", "same-uid-other-config", "other-operator", "unproven-legacy", "unproven-recorded", "owned-partial", "owned-unregistered", "foreign-missing-roots", "adopted"} {
		t.Run(kind, func(t *testing.T) {
			program, loaded, incus, _, fixture := teardownResetFixture(t)
			incus.Reconcile.ProjectFound = true
			for _, name := range []string{"subyard-power-reconcile.service.in", "subyard-keys-sync.service.in", "subyard-keys-sync.timer.in"} {
				body, err := os.ReadFile(filepath.Join("../../config/systemd", name))
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(program.options.RepositoryRoot, "config/systemd", name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				fixture.Write(path, string(body), 0600)
			}
			installation := uninstall.Installation{Schema: 1, OperatorUID: uint32(os.Getuid()), DataHome: loaded.Context.Paths.DataHome, ConfigHome: loaded.Context.Paths.ConfigHome, RuntimeRoot: filepath.Join(program.options.RepositoryRoot, "runtime"), CacheRoot: filepath.Join(program.options.RepositoryRoot, "cache")}
			if err := os.MkdirAll(installation.DataHome, 0700); err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(installation)
			fixture.Write(filepath.Join(installation.DataHome, uninstall.ManifestName), string(body), 0600)
			owner := ports.InstallationYard{Project: loaded.Context.IncusProject, OperatorUID: strconv.Itoa(os.Getuid()), DataHome: installation.DataHome, ConfigHome: installation.ConfigHome, HostBase: loaded.Context.Paths.HostBase}
			record := legacyRecordPath(loaded.Context)
			if kind == "unproven-recorded" || kind == "adopted" {
				requireDiagnosticNoError(t, os.MkdirAll(filepath.Dir(record), 0700))
				fixture.Write(record, "{}", 0600)
			}
			if kind == "unproven-recorded" {
				other := filepath.Join(installation.ConfigHome, "yards", "other", "config.env")
				requireDiagnosticNoError(t, os.MkdirAll(filepath.Dir(other), 0700))
				fixture.Write(other, "SSH_PORT=3334\n", 0600)
				fixture.Write(filepath.Join(filepath.Dir(record), "other.json"), "{}", 0600)
			}
			partialProfile, _ := json.Marshal(map[string]any{"name": "default", "config": map[string]string{}, "devices": map[string]any{}, "description": "partial profile"})
			switch kind {
			case "adopted":
				owner.Adopted = true
				program.options.DispatcherPath = filepath.Join(program.options.RepositoryRoot, "bin", "yard")
				for _, relative := range []string{"scripts/teardown-physical.sh", "scripts/lib/teardown-services.sh", "bin/yard"} {
					body := []byte("fixture retained executable\n")
					if relative != "bin/yard" {
						var err error
						body, err = os.ReadFile(filepath.Join("../..", relative))
						if err != nil {
							t.Fatal(err)
						}
					}
					path := filepath.Join(program.options.RepositoryRoot, relative)
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					fixture.Write(path, string(body), 0700)
				}
				if err := os.MkdirAll(filepath.Join(loaded.Context.Paths.HostBase, "backups"), 0700); err != nil {
					t.Fatal(err)
				}
				fixture.Write(filepath.Join(loaded.Context.Paths.HostBase, "backups", "preserved"), "preserve", 0600)
			case "same-uid-other-data":
				owner.DataHome += "-other"
			case "same-uid-other-config":
				owner.ConfigHome += "-other"
			case "other-operator":
				owner.OperatorUID = strconv.Itoa(os.Getuid() + 1)
			case "unproven-legacy", "unproven-recorded":
				owner.Project = ""
			case "owned-unregistered":
				partial := loaded.Context
				partial.YardName, partial.IncusProject, partial.YardInstanceName = "partial", "native-partial", "yard-partial"
				partial.Paths.HostBase += "-partial"
				owner.Context, owner.Project = &partial, partial.IncusProject
				owner.Pool, owner.Volume, owner.StoragePool = "partial-pool", "partial-volume", "partial-storage"
				incus.Reconcile.HostPoolFound, incus.Reconcile.HostNetworkFound = false, false
				incus.TeardownResources = []ports.TeardownResource{{Kind: "profile", Name: "default", Binding: fmt.Sprintf("%x", sha256.Sum256(partialProfile))}}
			case "foreign-missing-roots":
				owner.DataHome += "-other"
				owner.ConfigHome, owner.HostBase = "", ""
				publicRoot, absErr := filepath.Abs(newFixture(t, withCheckoutConfig()).Root)
				if absErr != nil {
					t.Fatal(absErr)
				}
				program.options.RepositoryRoot = publicRoot
				catalog, catalogErr := config.LoadCatalog(publicRoot)
				if catalogErr != nil {
					t.Fatal(catalogErr)
				}
				program.catalog = catalog
			}
			fake := &fullOwnershipFixture{Incus: incus, owner: owner}
			if kind == "adopted" {
				fake.shared = []ports.TeardownResource{{Kind: "pool", Name: "default", Binding: "pool", Path: loaded.Context.Paths.StoragePath}, {Kind: "network", Name: loaded.Context.IncusBridge, Binding: "network"}, {Kind: "host-profile", Name: "default", Binding: "profile"}}
			}
			program.options.Incus = fake
			execution := &fullTeardown{}
			err := program.teardown().observeFullTeardown(context.Background(), loaded, execution)
			if kind == "adopted" {
				if err != nil {
					t.Fatal(err)
				}
				if len(execution.Shared) != 0 || !slices.Contains(execution.PreservedRoots, loaded.Context.Paths.HostBase) {
					t.Fatal("adoption inferred shared or host creation ownership")
				}
				for _, tree := range execution.Trees {
					if tree.Path == loaded.Context.Paths.HostBase {
						t.Fatal("unrecorded adopted host namespace scheduled for deletion")
					}
				}
				owned, _, err := fullRootNamespaces(installation.ConfigHome, installation, execution, nil)
				if relative, _ := filepath.Rel(installation.ConfigHome, filepath.Dir(record)); err != nil || !slices.Contains(owned, relative) {
					t.Fatal("leftover legacy record is not part of the removal", err)
				}
			} else if kind == "owned-partial" || kind == "owned-unregistered" {
				if fake.inventories == 0 || len(execution.Yards) != 1 {
					t.Fatal("owned partial project was not admitted", err)
				}
				if kind == "owned-unregistered" {
					yard := execution.Yards[0]
					if yard.Context.IncusProject != owner.Project {
						t.Fatal("capture lost native partial ownership")
					}
					incusFake := newFixture(t, withCommands("incus"))
					bin := incusFake.Bin
					incusFake.Exec().On(testkit.Match{Tool: "incus", Args: []string{"query", "/1.0/profiles/default?project=native-partial"}}, testkit.Reply{Stdout: string(partialProfile)})
					values := structuredCommandContext(program.teardown().teardownLoaded(yard))
					payload, _ := json.Marshal(yard.Snapshot.Resources)
					engine, err := os.Executable()
					if err != nil {
						t.Fatal(err)
					}
					command := exec.Command(engine, "_teardown-guard", "guard-all", owner.Project)
					command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "SUBYARD_TEARDOWN_INVENTORY="+string(payload))
					if output, err := command.CombinedOutput(); err != nil {
						t.Fatalf("original native partial facts were not accepted: %v: %s", err, output)
					}
					command = exec.Command(engine, "_teardown-guard", "guard-all", values["INCUS_PROJECT"])
					command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "SUBYARD_TEARDOWN_INVENTORY="+string(payload))
					if output, err := command.CombinedOutput(); err != nil {
						t.Fatalf("captured native partial profile routed to another project: %v: %s", err, output)
					}
					incusFake.Exec().AssertCalls(
						testkit.Call{Tool: "incus", Args: []string{"query", "/1.0/profiles/default?project=native-partial"}},
						testkit.Call{Tool: "incus", Args: []string{"query", "/1.0/profiles/default?project=native-partial"}},
					)
					for key, expected := range structuredAdapterContext(*owner.Context) {
						if values[key] != expected {
							t.Fatalf("native partial context lost %s", key)
						}
					}
				}
			} else {
				if fake.inventories != 0 || len(execution.Yards) != 0 {
					t.Fatal("foreign project entered destructive inventory", kind, fake.inventories, len(execution.Yards))
				}
				if kind == "unproven-legacy" && (err == nil || !strings.Contains(err.Error(), "no exact installation ownership")) {
					t.Fatal("unprovable legacy ownership not diagnosed", err)
				}
				if kind == "unproven-recorded" && (err == nil || !strings.Contains(err.Error(), "run yard -Y default init to register it") || !strings.Contains(err.Error(), "run yard -Y other init to register it")) {
					t.Fatal("recorded unregistered projects lack their next steps", err)
				}
				if kind == "foreign-missing-roots" {
					approved := false
					for _, tree := range execution.Trees {
						approved = approved || tree.Path == installation.DataHome
					}
					if !approved {
						t.Fatal("absent foreign roots suppressed this installation's data cleanup", err)
					}
				}
			}
			if len(fake.ConfigUpdates) != 0 || len(fake.PowerUpdates) != 0 {
				t.Fatal("assessment changed foreign resources")
			}
		})
	}
}

func TestQueuedLocalMutationRefusesCompletedEpochInRetainedRoot(t *testing.T) {
	home := testkit.TempDir(t)
	generation, err := uninstall.CaptureRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := uninstall.OwnerLock(context.Background(), home, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = uninstall.AdvanceOwnerEpoch(home, 0, 1); err != nil {
		release()
		t.Fatal(err)
	}
	release()
	called := false
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: admitPreparedFixture(&CLI{}), Loaded: config.Loaded{Context: domain.Context{AccessKind: domain.AccessLocal, Paths: domain.RuntimePaths{DataHome: home, ConfigHome: filepath.Join(home, "config")}}}, Plan: domain.OperationPlan{Confirmed: true}, ownerAdmission: ownerWriteAdmission{home: home, generation: []uninstall.Tree{generation}}, execute: func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error) {
		called = true
		return domain.AdapterResult{}, nil
	}}
	authorizePreparedFixture(prepared)
	_, err = prepared.Execute(context.Background(), nil, io.Discard)
	if !errors.Is(err, domain.ErrPlanStale) || called {
		t.Fatal("queued mutation entered removed generation", err, called)
	}
}

func TestTeardownFullRejectsRemoteAndKeepDataBeforeConsent(t *testing.T) {
	program := &CLI{env: map[string]string{}, options: Options{Stdin: strings.NewReader(""), Stdout: io.Discard}}
	if _, err := program.chooseTeardownScope(domain.Context{AccessKind: domain.AccessRemote}, []string{"--full", "--yes"}); err == nil {
		t.Fatal("remote full permitted")
	}
	if _, err := prepareTeardownExecution([]string{"--full", "--keep-data"}); err == nil {
		t.Fatal("full retained data permitted")
	}
	if _, err := prepareTeardownExecution([]string{"--full", "--reset-config"}); err != nil {
		t.Fatal(err)
	}
}

func TestTeardownFirstPublicationAdmissionPrecedesContextAndConsent(t *testing.T) {
	for _, kind := range []string{"complete", "truncated", "empty", "broad-empty", "locked-empty"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newFixture(t)
			root := fixture.Root
			home := filepath.Join(root, "data")
			directory := home + ".uninstall"
			if err := os.Rename(testkit.TempDir(t), directory); err != nil {
				t.Fatal(err)
			}
			installation := uninstall.Installation{Schema: 1, OperatorUID: uint32(os.Getuid()), DataHome: home, ConfigHome: filepath.Join(root, "state"), RuntimeRoot: filepath.Join(root, "runtime"), CacheRoot: filepath.Join(root, "cache")}
			original := uninstall.RecoveryPlan{Schema: uninstall.RecoverySchema, Installation: installation, Stage: uninstall.RecoveryPrepared}
			body, _ := json.Marshal(original)
			if kind == "truncated" {
				body = body[:len(body)/2]
			}
			switch kind {
			case "locked-empty":
				_, unlock, err := uninstall.OwnerLock(t.Context(), home, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			case "broad-empty":
				// The operator's own broader recovery directory is repaired.
				if err := os.Chmod(directory, 0755); err != nil {
					t.Fatal(err)
				}
			case "complete", "truncated":
				fixture.Write(filepath.Join(directory, ".plan-next"), string(body), 0600)
			}
			// Ordinary context loading must not replace the original recovery facts.
			fixture.Write(filepath.Join(root, "config", "subyard.env"), "HOST_BASE='unterminated\n", 0600)
			prompt := &testkit.Prompt{Answers: []bool{false}}
			stderr := &bytes.Buffer{}
			program := fixture.New(Options{Arguments: []string{"teardown", "--full"}, Prompt: prompt, Stdout: io.Discard, Stderr: stderr})
			code := program.Run(context.Background())
			if kind == "complete" {
				if len(prompt.Requests) != 1 || prompt.Requests[0].Default != domain.ConfirmationDefaultNo {
					t.Fatal("original first plan did not reach its single default-no confirmation", code, stderr.String())
				}
			} else if kind == "empty" || kind == "broad-empty" {
				if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("empty recovery directory remains: %v", err)
				}
				if code != 2 || len(prompt.Requests) != 0 || !strings.Contains(stderr.String(), "unterminated quoted assignment") {
					t.Fatal("empty store did not continue to ordinary context loading", code, stderr.String())
				}
			} else if kind == "locked-empty" {
				if code != 1 || len(prompt.Requests) != 0 || !strings.Contains(stderr.String(), "another operation holds the owner lock. Retry the same command.") {
					t.Fatal("active publication was not protected", code, stderr.String())
				}
			} else if code == 0 || len(prompt.Requests) != 0 || !strings.Contains(stderr.String(), "ORIGINAL approved inventory") {
				t.Fatal("incomplete protected store bypassed admission", code, stderr.String())
			}
			if _, err := os.Lstat(directory); kind != "empty" && kind != "broad-empty" && err != nil {
				t.Fatalf("protected store was lost: %v", err)
			}
			if _, err := os.Stat(filepath.Join(directory, "plan.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("assessment published recovery", err)
			}
			if _, err := os.Stat(filepath.Join(directory, "runtime")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("assessment retained runtime before consent", err)
			}
		})
	}
}

func TestUninstallResumeRequiresSavedPlan(t *testing.T) {
	for _, kind := range []string{"empty", "absent"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newFixture(t)
			root := fixture.Root
			home := filepath.Join(root, "data")
			directory := home + ".uninstall"
			if err := os.Rename(testkit.TempDir(t), home); err != nil {
				t.Fatal(err)
			}
			installation := uninstall.Installation{Schema: 1, OperatorUID: uint32(os.Getuid()), DataHome: home,
				ConfigHome: filepath.Join(root, "state"), RuntimeRoot: filepath.Join(root, "runtime"), CacheRoot: filepath.Join(root, "cache")}
			body, err := json.Marshal(installation)
			if err != nil {
				t.Fatal(err)
			}
			manifest := filepath.Join(home, uninstall.ManifestName)
			fixture.Write(manifest, string(body), 0600)
			if kind == "empty" {
				if err := os.Rename(testkit.TempDir(t), directory); err != nil {
					t.Fatal(err)
				}
			}
			var stderr bytes.Buffer
			program := fixture.New(Options{Arguments: []string{"_uninstall-resume", directory, "--yes"},
				Stdout: io.Discard, Stderr: &stderr})
			if code := program.Run(t.Context()); code != 1 || stderr.String() != "yard: No saved full uninstall plan. Run 'yard teardown --full' again.\n" {
				t.Fatalf("resume exit=%d stderr=%s", code, &stderr)
			}
			if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery directory remains: %v", err)
			}
			if after, err := os.ReadFile(manifest); err != nil || !bytes.Equal(after, body) {
				t.Fatalf("resume altered the installed manifest: %v", err)
			}
		})
	}
}

func TestTeardownLegacySourceInventoryRetainsExactShellPaths(t *testing.T) {
	for _, kind := range []string{"same", "different", "foreign-record"} {
		t.Run(kind, func(t *testing.T) {
			root := testkit.TempDir(t)
			data := filepath.Join(root, "data")
			configHome := filepath.Join(root, "config")
			runtime := filepath.Join(root, "custom-runtime")
			rc := filepath.Join(root, "profile")
			login := rc
			if kind == "different" {
				login = filepath.Join(root, "login")
			}
			values := map[string]string{"data-home": data, "config-home": configHome, "bin-dir": filepath.Join(root, "bin"), "runtime-launcher": filepath.Join(runtime, "current/bin/yard"), "rc.path": rc, "login-rc.path": login}
			if kind == "foreign-record" {
				values["config-home"] = filepath.Join(root, "another-installation")
			}
			directory := filepath.Join(data, "recovery/pre-go-source")
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			for name, value := range values {
				testkit.WriteFile(t, filepath.Join(directory, name), []byte(value+"\n"), 0600)
			}
			program := &CLI{options: Options{RepositoryRoot: filepath.Join(root, "source")}, env: map[string]string{}}
			saved, err := program.teardown().discoverLegacyInstallation(config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{DataHome: data, ConfigHome: configHome, OperatorHome: root}}})
			if kind == "foreign-record" {
				if err == nil {
					t.Fatal("foreign recorded configuration root adopted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			expected := []string{rc}
			if kind == "different" {
				expected = append(expected, login)
			}
			if saved.RuntimeRoot != runtime || appoperation.StateDigest(saved.ShellFiles) != appoperation.StateDigest(expected) {
				t.Fatal("legacy source inventory changed exact paths", saved.RuntimeRoot, saved.ShellFiles)
			}
		})
	}
}

type teardownBatchLock struct {
	held         bool
	acquisitions int
}

func (lock *teardownBatchLock) Acquire(context.Context) (func(), error) {
	if lock.held {
		return nil, errors.New("recursive network lock")
	}
	lock.held = true
	lock.acquisitions++
	return func() { lock.held = false }, nil
}
func TestTeardownBatchUsesOneApprovedYardSetAndOneLock(t *testing.T) {
	ctx := context.Background()
	program, first, _, _, fixture := teardownResetFixture(t)
	path := filepath.Join(first.Context.Paths.ConfigHome, "yards", "neighbor.env")
	fixture.Write(path, "SSH_PORT=3334\nINCUS_PROJECT=subyard-neighbor\nYARD_INSTANCE_NAME=yard-neighbor\n", 0600)
	second, err := program.loadInventoryLoaded("neighbor", first)
	if err != nil {
		t.Fatal(err)
	}
	execution := &teardownExecution{full: true, revokeAgent: true}
	for _, loaded := range []config.Loaded{first, second} {
		if err := os.MkdirAll(loaded.Context.Paths.StateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(loaded.Context.Paths.StateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := program.teardown().observeTeardownExecution(ctx, loaded, execution); err != nil {
			t.Fatal(err)
		}
	}
	execution.Assessed = true
	for _, yard := range execution.Yards {
		yard.Snapshot.Registered = execution.contexts()
	}
	original := appoperation.StateDigest(execution.RecoveryPlan)
	lock := &teardownBatchLock{}
	program.options.NetworkPolicy.Lock = lock
	sessions := 0
	before := false
	runner := &testkit.ScriptedAdapter{}
	for range execution.Yards {
		runner.Steps = append(runner.Steps, testkit.AdapterStep{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Apply: func(request domain.AdapterRequest) {
			if !lock.held || !before || sessions != 2 {
				t.Fatal("yard applied before aggregate guards or outside the real lock")
			}
			if request.Context["SUBYARD_TEARDOWN_KEEP_SHARED"] != "1" || request.Context["SUBYARD_TEARDOWN_FULL"] != "1" {
				t.Fatal("full yard leaf lost exact aggregate scope")
			}
			if err := os.Remove(request.Context["SUBYARD_STATE_DIR"]); err != nil {
				t.Fatal(err)
			}
		}})
	}
	program.options.AdapterRunner = runner
	leaf := func(action string, _ map[string]string) error {
		if action != "check-sessions" || !lock.held || len(runner.Requests) != 0 {
			t.Fatal("unexpected or late session preflight")
		}
		sessions++
		return nil
	}
	orchestrator := &application.Orchestrator{Runner: runner, Clock: wallClock{}}
	plan := confirmedAdapterFixture(t, orchestrator, domain.OperationPlan{OperationID: "batch"})
	_, err = program.teardown().executeTeardownYards(ctx, orchestrator, first, plan, execution, io.Discard, func() error { before = true; return nil }, nil, leaf)
	if err != nil {
		t.Fatal(err)
	}
	if lock.held || lock.acquisitions != 1 || len(runner.Requests) != 2 || appoperation.StateDigest(execution.RecoveryPlan) != original {
		t.Fatal("batch duplicated locking, skipped a target, or changed original approved facts")
	}
}

func TestLifecycleOnlyManagedPathsWaitForInstallationCleanup(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			program, loaded, _, _, fixture := teardownResetFixture(t)
			declaration := filepath.Join(program.options.RepositoryRoot, "config/profiles/synthetic")
			if err := os.MkdirAll(declaration, 0700); err != nil {
				t.Fatal(err)
			}
			fixture.Write(filepath.Join(declaration, "profile.json"), `{"schema_version":1,"lifecycle_only":true,"full_cleanup":"cleanup.py","managed_paths":[{"root":"data","path":"routes/{yard}"}]}`, 0600)
			fixture.Write(filepath.Join(declaration, "cleanup.py"), "#!/usr/bin/env python3\n", 0700)
			route := filepath.Join(loaded.Context.Paths.DataHome, "routes/default/owned")
			peer := filepath.Join(loaded.Context.Paths.DataHome, "routes/foreign/keep")
			for _, path := range []string{route, peer} {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				fixture.Write(path, "preserve until owning phase", 0600)
			}
			if err := os.MkdirAll(loaded.Context.Paths.StateDir, 0700); err != nil {
				t.Fatal(err)
			}
			program.options.ObserveCoreProducers = func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error) {
				return nil, nil
			}
			execution := &teardownExecution{full: full, revokeAgent: true}
			ctx := context.Background()
			if err := program.teardown().observeTeardownExecution(ctx, loaded, execution); err != nil {
				t.Fatal(err)
			}
			execution.Assessed = true
			definitions, err := profile.Load(program.options.RepositoryRoot)
			if err != nil {
				t.Fatal(err)
			}
			// The service histories of this and of earlier releases.
			var histories []string
			for _, name := range []string{"services", "service-updates"} {
				path := filepath.Join(loaded.Context.Paths.DataHome, "logs", name, "events.jsonl")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte("{}\n"), 0o600)
				histories = append(histories, path)
			}
			namespaces, scoped, err := fullRootNamespaces(loaded.Context.Paths.DataHome, uninstall.Installation{DataHome: loaded.Context.Paths.DataHome}, execution, definitions)
			if err != nil || !scoped {
				t.Fatal("installation namespace assessment", err)
			}
			tree, err := uninstall.CaptureScoped(loaded.Context.Paths.DataHome, namespaces, nil)
			if err != nil {
				t.Fatal(err)
			}
			runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Apply: func(request domain.AdapterRequest) {
				if err := os.Remove(request.Context["SUBYARD_STATE_DIR"]); err != nil {
					t.Fatal(err)
				}
			}}}}
			program.options.AdapterRunner = runner
			leaf := func(string, map[string]string) error { return nil }
			orchestrator := &application.Orchestrator{Runner: runner, Clock: wallClock{}}
			plan := confirmedAdapterFixture(t, orchestrator, domain.OperationPlan{OperationID: "lifecycle-path"})
			_, err = program.teardown().executeTeardownYards(ctx, orchestrator, loaded, plan, execution, io.Discard, nil, nil, leaf)
			if err != nil {
				t.Fatal("common yard executor must finish before installation file cleanup", err)
			}
			if _, err := os.Stat(route); err != nil {
				t.Fatal("yard phase removed installation-only path", err)
			}
			if full {
				// The full executor runs this owned file phase only after common yard verification.
				if err := tree.Remove(); err != nil {
					t.Fatal(err)
				}
				if err := tree.VerifyRemoved(); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(route); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("installation-owned path remains", err)
				}
				for _, path := range histories {
					if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("a service history remains", err)
					}
				}
			}
			if body, err := os.ReadFile(peer); err != nil || string(body) != "preserve until owning phase" {
				t.Fatal("foreign sibling changed", err)
			}
		})
	}
}

// The yard-scoped pending activation records live under the configuration
// root; full teardown owns that directory, so it is removed, not preserved.
func TestFullTeardownOwnsPendingActivationRecords(t *testing.T) {
	const root = "/config-home"
	namespaces, scoped, err := fullRootNamespaces(root, uninstall.Installation{ConfigHome: root}, &fullTeardown{}, nil)
	if err != nil || !scoped {
		t.Fatalf("namespaces scoped=%v err=%v", scoped, err)
	}
	record, err := activationPendingRecordPath(root, "default", "sample-runtime")
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(root, record)
	if err != nil {
		t.Fatal(err)
	}
	if top := strings.Split(filepath.ToSlash(relative), "/")[0]; !slices.Contains(namespaces, top) || top != "activation-pending" {
		t.Fatalf("pending records %s are not owned by full teardown: %v", relative, namespaces)
	}
}

func TestFullTeardownOwnsReplacedJournalEvidence(t *testing.T) {
	const root = "/config-home"
	namespaces, scoped, err := fullRootNamespaces(root, uninstall.Installation{ConfigHome: root}, &fullTeardown{}, nil)
	if err != nil || !scoped {
		t.Fatalf("namespaces scoped=%v err=%v", scoped, err)
	}
	if !slices.Contains(namespaces, "release-transition-replaced-journals") {
		t.Fatalf("namespaces = %v", namespaces)
	}
}

func TestFullTeardownRetiresOnlyOwnedIdentityAuthority(t *testing.T) {
	for _, scenario := range []string{"remove", "changed", "foreign-uuid", "foreign-scope", "unsafe-mode"} {
		t.Run(scenario, func(t *testing.T) {
			root := testkit.TempDir(t)
			uuid := "11111111-1111-1111-1111-111111111111"
			yard := uninstall.RecoveryYard{Context: domain.Context{YardName: "owned", IncusProject: "project", YardInstanceName: "instance"}, Snapshot: &teardownSnapshot{State: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Config: map[string]string{"volatile.uuid": uuid}}}}}
			proof := map[string]any{"yard": map[string]any{"name": "owned", "project": "project", "instance": "instance", "uuid": uuid}}
			if scenario == "foreign-uuid" {
				proof["yard"].(map[string]any)["uuid"] = "22222222-2222-2222-2222-222222222222"
			}
			if scenario == "foreign-scope" {
				proof["yard"].(map[string]any)["project"] = "foreign"
			}
			body, _ := json.Marshal(proof)
			marker := config.DeveloperIdentityMarker{Schema: 1, Yard: "owned", Inputs: strings.Repeat("a", 64), Identity: appoperation.StateDigest(proof), Release: strings.Repeat("b", 64), Proof: string(body)}
			body, _ = json.Marshal(marker)
			path := config.DeveloperIdentityMarkerPath(root, "owned")
			mode := os.FileMode(0600)
			if scenario == "unsafe-mode" {
				mode = 0644
			}
			testkit.WriteFile(t, path, body, mode)
			if scenario == "unsafe-mode" {
				// Another hard link keeps the broader marker from being repaired.
				if err := os.Link(path, filepath.Join(root, "marker-alias")); err != nil {
					t.Fatal(err)
				}
			}
			hint := config.AppliedIdentityHint{Schema: 1, Yard: "owned", UUID: uuid, Source: strings.Repeat("a", 64), Release: strings.Repeat("b", 64), User: "developer", UID: 1001}
			if err := config.PublishAppliedIdentityHint(root, hint, config.PersistentFileSnapshot{}); err != nil {
				t.Fatal(err)
			}
			foreign := []string{filepath.Join(root, "foreign-data"), config.DeveloperIdentityMarkerPath(root, "foreign")}
			for _, sentinel := range foreign {
				testkit.WriteFile(t, sentinel, []byte("foreign retained bytes"), 0600)
			}
			execution := &fullTeardown{RecoveryPlan: uninstall.RecoveryPlan{Yards: []uninstall.RecoveryYard{yard}}}
			namespaces, scoped, err := fullRootNamespaces(root, uninstall.Installation{ConfigHome: root}, execution, nil)
			if strings.HasPrefix(scenario, "foreign-") || scenario == "unsafe-mode" {
				if err == nil {
					t.Fatal("unsafe removal marker admitted")
				}
				return
			}
			if err != nil || !scoped {
				t.Fatal("owned removal assessment", err)
			}
			tree, err := uninstall.CaptureScoped(root, namespaces, nil)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "changed" {
				testkit.WriteFile(t, path, []byte("concurrent winner"), 0600)
				if err := tree.Remove(); err == nil {
					t.Fatal("changed removal authority accepted")
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != "concurrent winner" {
					t.Fatal("changed marker removed", err)
				}
			} else {
				if err := tree.Remove(); err != nil {
					t.Fatal(err)
				}
				if err := tree.VerifyRemoved(); err != nil {
					t.Fatal(err)
				}
				for _, removed := range []string{path, config.AppliedIdentityHintPath(root, "owned")} {
					if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("owned identity state survived full removal", removed, err)
					}
				}
			}
			for _, sentinel := range foreign {
				if got, err := os.ReadFile(sentinel); err != nil || string(got) != "foreign retained bytes" {
					t.Fatal("foreign adjacent state changed", sentinel, err)
				}
			}
		})
	}
}

// Full teardown runs from its retained runtime copy: the network policy
// loads the yards it removes from there, not from the original repository
// root, which may be gone.
func TestFullTeardownLoadsNetworkYardsFromItsRuntime(t *testing.T) {
	program, loaded, _, _, _ := teardownResetFixture(t)
	original := loaded.Context
	original.Paths.RepositoryRoot = "/missing-original-runtime"
	original.Paths.ConfigDir = "/missing-original-runtime/config"
	yards := []uninstall.RecoveryYard{{Context: original, Environment: loaded.Environment}}
	execution := &teardownExecution{full: true}
	execution.Yards = yards
	contexts := program.teardown().teardownNetworkContexts(execution)
	if len(contexts) != 1 || contexts[0].Paths.ConfigDir != filepath.Join(program.options.RepositoryRoot, "config") {
		t.Fatalf("full teardown network contexts = %+v", contexts)
	}
	if _, found, err := program.networkYardLoader(contexts)(networkYard(original)); err != nil || !found {
		t.Fatalf("load the removed yard from the runtime copy: found=%t err=%v", found, err)
	}
	if _, _, err := program.networkYardLoader([]domain.Context{original})(networkYard(original)); err == nil {
		t.Fatal("the original contexts load from the runtime copy unchanged")
	}
	// A yard recovered from its project alone has no registration to load.
	partial := contexts[0]
	partial.YardName, partial.IncusProject, partial.YardInstanceName = "partial", "subyard-partial", "yard-partial"
	if _, found, err := program.networkYardLoader([]domain.Context{partial})(networkYard(partial)); err != nil || found {
		t.Fatalf("load an unregistered yard: found=%t err=%v", found, err)
	}
}
