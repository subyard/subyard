package testvmsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestBuilderProjectOwnershipCannotBeAdopted(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.Project += "-builder"
			owner := strings.Repeat("a", 32)
			created := false
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch command {
				case "project list --format csv -c n":
					if existing {
						return []byte(cfg.Project), nil, nil
					}
					return nil, nil, nil
				case "project get " + cfg.Project + " user.subyard.managed":
					return []byte(managedMarker), nil, nil
				case "project get " + cfg.Project + " user.subyard.base_owner":
					return []byte("foreign"), nil, nil
				}
				if strings.HasPrefix(command, "project create ") {
					if !strings.Contains(command, "user.subyard.base_owner="+owner) || !strings.Contains(command, "user.subyard.managed="+managedMarker) {
						t.Fatal("project created without atomic ownership")
					}
					created = true
					return nil, nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected command %s", command)
			}}
			runtime := Runtime{Config: cfg, Runner: runner}
			err := runtime.ensureBuilderProject(context.Background(), owner)
			if existing && (err == nil || created) {
				t.Fatalf("foreign project adopted: err=%v created=%v", err, created)
			}
			if !existing && (err != nil || !created) {
				t.Fatalf("new project: err=%v created=%v", err, created)
			}
		})
	}
}

func TestBuilderNativeEvidenceRetainsOnlyRecognizedDiagnostics(t *testing.T) {
	const native = "Failed getting remote image info: Failed getting image: The requested image couldn't be found"
	evidence := CommandEvidence{Command: "incus init", ExitCode: 1, DurationMS: 71, Error: "Error: Failed instance creation: " + native}
	if got := safeBuilderCommand(evidence); got.Error != native || got.Command != evidence.Command || got.ExitCode != 1 || got.DurationMS != 71 {
		t.Fatalf("recognized lookup failure was lost: %+v", got)
	}
	evidence.Command += " secret-argument"
	evidence.Error += " token='fixture credential'"
	if got := safeBuilderCommand(evidence); got.Command != "incus" || got.Error != "native output withheld" {
		t.Fatal("free-form native message or arguments reached builder evidence")
	}
}

const builderGuestLogFixture = "\x00reboot journal\x00previous boot journal\x00current journal\x00apt term\x00apt history\x00cloud-init"

func TestBuilderAPTNetworkEvidenceRetainsProbeFailure(t *testing.T) {
	runner := &fakeRunner{handler: func(_ string, _, _ []string, _ io.Reader) ([]byte, []byte, error) {
		return []byte("partial routes\n" + strings.Repeat("x", 4096)), nil,
			&CommandError{Name: "incus", ExitCode: 1, Message: strings.Repeat("x", 4096) + "\nprobe stderr: RuntimeError"}
	}}
	rt := &Runtime{Config: fixtureConfig(t), Runner: runner}
	output := rt.builderAPTNetworkEvidence(context.Background(), "e2e-base-1")
	if !strings.HasPrefix(output, "APT network snapshot incomplete: ") ||
		!strings.Contains(output, "exit_code=1") || !strings.Contains(output, "partial routes") ||
		!strings.HasSuffix(output, "\nprobe stderr: RuntimeError") || len(output) > 3072 {
		t.Fatalf("missing bounded failure evidence: %q", output)
	}
}

func TestCaptureBuilderGuestLogs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wait      bool
		readyAt   time.Duration
		stopped   bool
		late      bool
		cancel    bool
		badFrame  bool
		reread    bool
		wantExecs int
		wantWait  time.Duration
		wantError string
	}{
		{name: "reachable", wait: true, wantExecs: 1},
		{name: "stopped then running then agent", wait: true, readyAt: 4 * time.Second, wantExecs: 2, wantWait: 4 * time.Second},
		{name: "stopped held", wait: true, readyAt: -1, stopped: true, wantExecs: 1,
			wantWait: vmStoppedWindow, wantError: "held=30s"},
		{name: "unreachable after old build start", wait: true, readyAt: -1, late: true, wantExecs: 1,
			wantWait: 2 * time.Minute, wantError: "within 2m0s"},
		{name: "cancel during sleep", wait: true, readyAt: -1, cancel: true, wantExecs: 1,
			wantWait: 2 * time.Second, wantError: "context_canceled"},
		{name: "cleanup does not wait", readyAt: -1, wantExecs: 1, wantError: "exit_code=255"},
		{name: "discard misframed complete response", badFrame: true, wantExecs: 1, wantError: "probe_error"},
		{name: "agent reachable, read 2 fails", wait: true, reread: true, wantExecs: 2, wantError: "exit_code=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.BootTimeout = 5 * time.Minute
			vm := cfg.vm(1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			now := time.Unix(1_700_000_000, 0)
			waitStart := now
			execs, sleeps := 0, 0
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				switch {
				case args[0] == "list":
					if tc.stopped || (tc.readyAt == 4*time.Second && now == waitStart) {
						return []byte(vm + ",STOPPED"), nil, nil
					}
					return []byte(vm + ",RUNNING"), nil, nil
				case args[0] == "console" || args[0] == "query":
					return nil, nil, nil
				case args[0] == "exec" && args[len(args)-1] == "true":
					if tc.readyAt >= 0 && now.Sub(waitStart) >= tc.readyAt {
						return nil, nil, nil
					}
				case args[0] == "exec":
					execs++
					if tc.reread {
						if execs == 1 {
							return []byte(builderGuestLogFixture), nil, &CommandError{Name: "incus", ExitCode: 255, Message: "reset"}
						}
						return []byte("\x00truncated"), nil, &CommandError{Name: "incus", ExitCode: 1, Message: "read failed"}
					}
					if tc.badFrame {
						return []byte(builderGuestLogFixture + "\x00unexpected"), nil, nil
					}
					if tc.late && execs == 1 {
						now = now.Add(10 * time.Minute)
						waitStart = now
					}
					if tc.readyAt >= 0 && now.Sub(waitStart) >= tc.readyAt {
						return []byte(builderGuestLogFixture), nil, nil
					}
				default:
					t.Fatalf("unexpected probe: %v", args)
				}
				return nil, nil, &CommandError{Name: "incus", ExitCode: 255, Message: "agent unavailable"}
			}}
			var progress strings.Builder
			rt := &Runtime{Config: cfg, Runner: runner, Stdout: &progress, Now: func() time.Time { return now },
				Sleep: func(retryCtx context.Context, duration time.Duration) error {
					sleeps++
					now = now.Add(duration)
					if tc.cancel {
						cancel()
					}
					return retryCtx.Err()
				}}
			diagnostics := map[string]string{}
			rt.captureBuilderGuestLogs(ctx, vm, tc.wait, diagnostics)
			if execs != tc.wantExecs || now.Sub(waitStart) != tc.wantWait || sleeps != int(tc.wantWait/(2*time.Second)) {
				t.Fatalf("log execs=%d, sleeps=%d, waited=%s", execs, sleeps, now.Sub(waitStart))
			}
			status := diagnostics["builder_guest_log_status"]
			if tc.wantError == "" {
				if status != "" || diagnostics["builder_previous_boot_reboot_journal"] != "reboot journal" ||
					diagnostics["builder_apt_term"] != "apt term" {
					t.Fatalf("incomplete guest log capture: %v", diagnostics)
				}
			} else if !strings.Contains(status, tc.wantError) {
				t.Fatalf("capture status = %q, want %q", status, tc.wantError)
			} else if len(diagnostics) != 1 {
				t.Fatalf("failed capture left guest log values: %v", diagnostics)
			}
			if tc.reread && !strings.Contains(progress.String(), "collecting builder failure logs: waiting for") {
				t.Fatalf("diagnostic recovery progress missing: %q", progress.String())
			}
		})
	}
}

func TestBuilderCleanupRequiresPhysicalProofAndRecoversUncommittedImages(t *testing.T) {
	for _, failure := range []string{"", "other_task", "finished_publish", "marker", "publish", "operations", "stop", "delete", "reference", "shared-source", "evidence", "evidence_write", "evidence_foreign", "evidence_receipt"} {
		t.Run(failure, func(t *testing.T) {
			cfg := fixtureConfig(t)
			if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
				t.Fatal(err)
			}
			project := cfg.Project + "-builder"
			owner, key, fingerprint := strings.Repeat("a", 32), strings.Repeat("b", 64), strings.Repeat("c", 64)
			registry := ImageRegistry{SchemaVersion: 1, Owner: owner, Build: &BaseBuild{Key: key, Environment: EnvironmentPair, Project: project}}
			if strings.HasPrefix(failure, "evidence") {
				registry.Build.Failure = &readinessFailure{Project: project, VM: "e2e-base-1", Phase: "incus-agent", Budget: time.Second, StartedAt: time.Now(), ObservedAt: time.Now(), LastProbe: "error_kind=probe_error"}
				registry.Build.IncidentSlot = LeaseSlot{SlotID: "slot-000"}
			}
			store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
			recorder := EventRecorder{StateDir: cfg.StateDir, Source: "yard-source"}
			if failure == "evidence_write" {
				recorder.StateDir = filepath.Join(cfg.StateDir, "blocked")
				testkit.WriteFile(t, recorder.StateDir, nil, 0600)
			}
			vmDeleted, imageDeleted := false, false
			consoleCalls := 0
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch command {
				case "project list --format csv -c n":
					return []byte(project), nil, nil
				case "project get " + project + " user.subyard.managed":
					return []byte(managedMarker), nil, nil
				case "project get " + project + " user.subyard.base_owner":
					return []byte(owner), nil, nil
				case "operation list --project " + project + " --format json":
					if failure == "operations" {
						return nil, nil, errors.New("operation inventory failed")
					}
					if failure == "publish" {
						return []byte(`[{"class":"task","description":"Downloading image","status_code":103}]`), nil, nil
					}
					if failure == "finished_publish" {
						return []byte(`[{"class":"task","description":"Downloading image","status_code":200}]`), nil, nil
					}
					if failure == "other_task" {
						return []byte(`[{"class":"task","description":"Stopping instance","status_code":103}]`), nil, nil
					}
					return []byte("[]"), nil, nil
				case "list --project " + project + " -f csv -c n":
					if vmDeleted {
						return nil, nil, nil
					}
					return []byte("e2e-base-1"), nil, nil
				case "config get e2e-base-1 user.subyard.managed --project " + project:
					return []byte(managedMarker), nil, nil
				case "config get e2e-base-1 user.subyard.base_owner --project " + project:
					if failure == "marker" || failure == "evidence_foreign" {
						return []byte("foreign"), nil, nil
					}
					return []byte(owner), nil, nil
				case "config get e2e-base-1 user.subyard.base_key --project " + project:
					return []byte(key), nil, nil
				case "console e2e-base-1 --show-log --project " + project:
					consoleCalls++
					return []byte("builder boot console"), nil, nil
				case "stop e2e-base-1 --force --project " + project:
					if failure == "evidence" {
						batch, err := recorder.Export()
						if err != nil || len(batch.Incidents) != 1 {
							t.Fatalf("destruction preceded durable capture: %#v %v", batch, err)
						}
						artifact := batch.Incidents[0]
						if artifact.SlotID != "slot-000" || artifact.Source != "yard-source" || artifact.Context != nil || artifact.Diagnostics["vm_1_console_log"] != "builder boot console" || strings.Contains(artifact.Diagnostics["resource"], `"vm":"e2e-vm-1"`) || !strings.Contains(artifact.Diagnostics["resource"], project) || !strings.Contains(artifact.Diagnostics["readiness"], "incus-agent") {
							t.Fatalf("wrong builder attribution: %#v", artifact)
						}
						// Retry must not retrieve the consumptive console or rewrite evidence.
						body, _ := os.ReadFile(filepath.Join(recorder.incidentDirectory(), artifact.IncidentID+".json"))
						retryRuntime := Runtime{Config: cfg, Events: &recorder}
						if err := retryRuntime.captureBuilderFailure(context.Background(), &registry, nil); err != nil {
							t.Fatal(err)
						}
						later, _ := os.ReadFile(filepath.Join(recorder.incidentDirectory(), artifact.IncidentID+".json"))
						if string(body) != string(later) || consoleCalls != 1 {
							t.Fatal("builder incident changed on retry")
						}
					}
					return nil, nil, nil
				case "list e2e-base-1 --project " + project + " -f csv -c ns":
					if failure == "stop" {
						return []byte("e2e-base-1,RUNNING"), nil, nil
					}
					return []byte("e2e-base-1,STOPPED"), nil, nil
				case "delete e2e-base-1 --project " + project:
					if failure == "delete" {
						return nil, nil, errors.New("delete failed")
					}
					vmDeleted = true
					return nil, nil, nil
				case "image list local: user.subyard.build_key=" + key + " --project default --format json":
					image := incusImage{Fingerprint: fingerprint, Properties: map[string]string{"user.subyard.build_key": key, "user.subyard.base_owner": owner}}
					if failure != "shared-source" {
						image.Properties["user.subyard.base_key"] = key
					}
					payload, _ := json.Marshal([]incusImage{image})
					return payload, nil, nil
				case "list --all-projects --format json":
					if failure == "reference" || failure == "shared-source" {
						return []byte(`[{"config":{"volatile.base_image":"` + fingerprint + `"}}]`), nil, nil
					}
					return []byte("[]"), nil, nil
				case "image delete " + fingerprint + " --project default":
					if failure == "evidence_receipt" {
						recorder.StateDir = filepath.Join(cfg.StateDir, "blocked_receipt")
						testkit.WriteFile(t, recorder.StateDir, nil, 0600)
					}
					imageDeleted = true
					return nil, nil, nil
				case "image list local: " + fingerprint + " --project default --format json":
					return []byte("[]"), nil, nil
				}
				if strings.HasPrefix(command, "exec e2e-base-1 --project "+project+" -- sh -c ") {
					return []byte(builderGuestLogFixture), nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected command %s", command)
			}}
			runtime := Runtime{Config: cfg, Runner: runner, Events: &recorder}
			if strings.HasPrefix(failure, "evidence") {
				if err := writeJSONAtomic(runtime.imageRegistryPath(), registry); err != nil {
					t.Fatal(err)
				}
				captureErr := runtime.captureBuilderFailure(context.Background(), &registry, nil)
				if (failure == "evidence" || failure == "evidence_receipt") && captureErr != nil {
					t.Fatal(captureErr)
				}
				if failure != "evidence" && failure != "evidence_receipt" && captureErr == nil {
					t.Fatal("failed capture was accepted")
				}
				// Simulate restart: pending capture and permit must come from disk.
				var err error
				registry, err = runtime.imageRegistry()
				if err != nil || registry.Build.Failure == nil {
					t.Fatalf("pending capture lost: %v", err)
				}
			}
			err := runtime.cleanupImageBuild(context.Background(), store, &registry)
			if failure == "shared-source" {
				if err != nil || registry.Build != nil || !vmDeleted || imageDeleted {
					t.Fatalf("shared source blocked builder cleanup or was removed: %v", err)
				}
			} else if failure == "" || failure == "other_task" || failure == "finished_publish" || failure == "evidence" {
				if err != nil || registry.Build != nil || !vmDeleted || !imageDeleted {
					t.Fatalf("cleanup failed: err=%v build=%#v vm=%v image=%v", err, registry.Build, vmDeleted, imageDeleted)
				}
			} else {
				if err == nil || registry.Build == nil || (imageDeleted && failure != "evidence_receipt") {
					t.Fatalf("unsafe cleanup: err=%v build=%#v image=%v", err, registry.Build, imageDeleted)
				}
				if (failure == "marker" || failure == "publish" || failure == "operations" || failure == "stop" || failure == "evidence_write" || failure == "evidence_foreign") && vmDeleted {
					t.Fatal("unverified builder deleted")
				}
			}
		})
	}
}

func TestImagePruneRetainsCurrentExpiredAndUnknownReferences(t *testing.T) {
	for _, reference := range []string{"none", "physical", "quarantined"} {
		t.Run(reference, func(t *testing.T) {
			cfg := fixtureConfig(t)
			if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			owner := strings.Repeat("a", 32)
			old := BaseImage{Key: strings.Repeat("b", 64), Fingerprint: strings.Repeat("c", 64), Environment: EnvironmentPair, Recipe: strings.Repeat("d", 64), Architecture: "x86_64", CreatedAt: now.Add(-30 * 24 * time.Hour)}
			current := old
			current.Key = strings.Repeat("e", 64)
			current.Fingerprint = strings.Repeat("f", 64)
			current.CreatedAt = now.Add(-10 * 24 * time.Hour)
			registry := ImageRegistry{SchemaVersion: 1, Owner: owner, Bases: []BaseImage{old, current}}
			store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
			if reference == "quarantined" {
				spec, err := cfg.EnvironmentSpec(EnvironmentPair)
				if err != nil {
					t.Fatal(err)
				}
				grant, err := store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
				if err != nil {
					t.Fatal(err)
				}
				if err := store.mutateOwned(grant, func(slot *LeaseSlot, _ time.Time) error {
					slot.BaseFingerprint = old.Fingerprint
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := store.Quarantine(grant, errors.New("fixture stop failure")); err != nil {
					t.Fatal(err)
				}
			}
			deleted := false
			metadata := incusImage{Fingerprint: old.Fingerprint, Type: "virtual-machine", Architecture: old.Architecture, Properties: map[string]string{"user.subyard.base_owner": owner, "user.subyard.base_key": old.Key, "user.subyard.base_recipe": old.Recipe}}
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				if strings.Contains(command, current.Fingerprint) {
					t.Fatal("expired current base was touched before replacement")
				}
				switch command {
				case "image list local: " + old.Fingerprint + " --project default --format json":
					if deleted {
						return []byte("[]"), nil, nil
					}
					p, _ := json.Marshal([]incusImage{metadata})
					return p, nil, nil
				case "query /1.0/images/" + old.Fingerprint + "?project=default":
					p, _ := json.Marshal(metadata)
					return p, nil, nil
				case "list --all-projects --format json":
					if reference == "physical" {
						return []byte(`[{"config":{"volatile.base_image":"` + old.Fingerprint + `"}}]`), nil, nil
					}
					return []byte("[]"), nil, nil
				case "image delete " + old.Fingerprint + " --project default":
					deleted = true
					return nil, nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected command %s", command)
			}}
			runtime := Runtime{Config: cfg, Runner: runner, Now: func() time.Time { return now }}
			if err := runtime.pruneImages(context.Background(), store, &registry, true); err != nil {
				t.Fatal(err)
			}
			wantBases := 1
			referenced := reference != "none"
			if referenced {
				wantBases++
			}
			if deleted == referenced || len(registry.Bases) != wantBases {
				t.Fatalf("unsafe prune: deleted=%v bases=%d", deleted, len(registry.Bases))
			}
			if reference == "quarantined" {
				if err := store.BeginRecovery("slot-001"); err != nil {
					t.Fatal(err)
				}
				if _, err := store.FinishRecovery("slot-001", nil, "", ""); err != nil {
					t.Fatal(err)
				}
				if err := runtime.pruneImages(context.Background(), store, &registry, true); err != nil {
					t.Fatal(err)
				}
				if !deleted || len(registry.Bases) != 1 {
					t.Fatal("obsolete base retained after verified drain removed its last pin")
				}
			}
		})
	}
}

func TestImageBuildWaitCancellationPreservesActiveBuilder(t *testing.T) {
	path := filepath.Join(testkit.TempDir(t), "images.lock")
	active, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if err := syscall.Flock(int(active.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(active.Fd()), syscall.LOCK_UN)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	operationResult := errors.New("operation ran")
	done := make(chan error, 1)
	go func() {
		done <- imageBuildLock(ctx, path, func() error { return operationResult })
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting request did not cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiting request blocked behind active builder")
	}
	probe, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
		t.Fatalf("canceled waiter disturbed active builder lock: %v", err)
	}
	if err := syscall.Flock(int(active.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := imageBuildLock(context.Background(), path, func() error { return operationResult }); !errors.Is(err, operationResult) {
		t.Fatalf("subsequent request could not acquire released builder: %v", err)
	}
}

func TestImageReaperDoesNotWaitForActiveBuilder(t *testing.T) {
	cfg := fixtureConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Config: cfg}
	registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("a", 32)}
	if err := writeJSONAtomic(runtime.imageRegistryPath(), registry); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(runtime.imageRegistryPath()+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runtime.ReapImages(ctx, LeaseStore{Path: cfg.leaseState(), SlotCount: 1}); err != nil {
		t.Fatalf("busy builder blocked cache reap: %v", err)
	}
}

func TestRecipeRequestKeepsItsResolvedGeneration(t *testing.T) {
	root := testkit.TempDir(t)
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	for _, directory := range []string{first, second} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, filepath.Join(first, "manifest.sha256"), []byte("first recipe"), 0600)
	testkit.WriteFile(t, filepath.Join(second, "manifest.sha256"), []byte("second recipe"), 0600)
	current := filepath.Join(root, "current")
	if err := os.Symlink(first, current); err != nil {
		t.Fatal(err)
	}
	cfg := fixtureConfig(t)
	cfg.RecipeRoot = current
	runtime := Runtime{Config: cfg}
	pinned, err := runtime.pinnedRecipeRuntime()
	if err != nil {
		t.Fatal(err)
	}
	before, err := pinned.recipeDigest(EnvironmentPair)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(root, "replacement")
	if err := os.Symlink(second, replacement); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, current); err != nil {
		t.Fatal(err)
	}
	after, err := pinned.recipeDigest(EnvironmentPair)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := runtime.recipeDigest(EnvironmentPair)
	if err != nil {
		t.Fatal(err)
	}
	if before != after || after == changed {
		t.Fatal("concurrent recipe switch changed pinned request")
	}
}

func TestBuilderAdmissionUsesSequentialPeakAndKeepsOtherReservations(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.DiskBudget = "160GiB"
	cfg.Memory, cfg.Disk = "4GiB", "20GiB"
	store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 2}
	spec, err := cfg.environmentSpecForArch(EnvironmentAndroid, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	grant, err := store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.mutateOwned(grant, func(slot *LeaseSlot, _ time.Time) error { slot.Reserved = true; return nil }); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Config: cfg, diskUsageProbe: func(context.Context) (uint64, error) { return 10 << 30, nil }, cacheProbe: func(context.Context) (CacheUsage, error) { return CacheUsage{}, nil }, memoryProbe: func() (MemoryCapacity, error) { return MemoryCapacity{Available: 256 << 30}, nil }, Runner: &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		if strings.Join(args, " ") == "query /1.0/storage-pools/default/resources" {
			return []byte(`{"space":{"total":507085107200,"used":133920153600}}`), nil, nil
		}
		return nil, nil, errors.New("unexpected command")
	}}}
	registry := ImageRegistry{}
	if err := runtime.admitBuild(context.Background(), store, grant, 9<<30, 120<<30, &registry); err != nil {
		t.Fatalf("sequential Android build double counted pending allocation: %v", err)
	}
	legacy, err := store.AcquireSlot("legacy", "SHA256:legacy", "", "tests", "slot-002")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkHeld(legacy); err != nil {
		t.Fatal(err)
	}
	var capacity *CapacityError
	if err := runtime.admitBuild(context.Background(), store, grant, 9<<30, 120<<30, &registry); !errors.As(err, &capacity) || capacity.Resource != "disk" {
		t.Fatalf("builder ignored another held legacy pair: %v", err)
	}
	runtime.Config.DiskBudget = "0GiB"
	if err := runtime.admitBuild(context.Background(), store, grant, 9<<30, 120<<30, &registry); err != nil {
		t.Fatalf("unlimited quota rejected sufficient physical space: %v", err)
	}
	if err := runtime.admitBuild(context.Background(), store, grant, 9<<30, 340<<30, &registry); !errors.As(err, &capacity) || capacity.Resource != "disk" {
		t.Fatalf("unlimited quota ignored held pair growth and physical reserve: %v", err)
	}
	stale := grant
	stale.LeaseEpoch++
	if err := runtime.admitBuild(context.Background(), store, stale, 9<<30, 120<<30, &registry); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale builder reservation excluded current allocation: %v", err)
	}
}

func TestCachedBaseMissingOrChangedIsExcludedWithoutDeletion(t *testing.T) {
	for _, mode := range []string{"missing", "changed", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			base := BaseImage{Fingerprint: strings.Repeat("a", 64), Key: strings.Repeat("b", 64), Recipe: strings.Repeat("c", 64), Architecture: "x86_64"}
			runtime := Runtime{Config: fixtureConfig(t), Runner: &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				if args[0] == "image" {
					if mode == "missing" {
						return []byte("[]"), nil, nil
					}
					return []byte(`[{"fingerprint":"` + base.Fingerprint + `"}]`), nil, nil
				}
				if args[0] == "query" {
					if mode == "unavailable" {
						return nil, nil, errors.New("daemon unavailable")
					}
					return []byte(`{"fingerprint":"` + base.Fingerprint + `","type":"virtual-machine","architecture":"x86_64","properties":{"user.subyard.base_owner":"foreign"}}`), nil, nil
				}
				t.Fatalf("cache verification mutated image: %v", args)
				return nil, nil, nil
			}}}
			usable, err := runtime.cachedBaseUsable(context.Background(), "owner", base)
			if usable || (err != nil) != (mode == "unavailable") {
				t.Fatalf("cache decision=%v err=%v", usable, err)
			}
		})
	}
}

func TestWarmAcquireRechecksUpstreamFingerprint(t *testing.T) {
	for _, image := range []string{"", "ubuntu-24.04", "ubuntu-26.04"} {
		for _, environment := range []string{EnvironmentPair, EnvironmentContainer} {
			t.Run(environment+"/"+normalizedImage(image), func(t *testing.T) {
				testWarmAcquireImage(t, image, environment, "warm", "changed", "offline")
			})
		}
	}
}

func TestWarmAcquireDefersUpstreamRefresh(t *testing.T) {
	testWarmAcquireImage(t, "ubuntu-26.04", EnvironmentPair,
		"disk", "memory", "recipe", "expired", "different-environment", "different-architecture",
		"invalid-cache", "invalid-newest", "cache-unavailable")
}

func TestWarmAcquirePreservesRefreshDiagnosticsDuringBackoff(t *testing.T) {
	testWarmAcquireImage(t, "ubuntu-26.04", EnvironmentContainer,
		"retry-current", "retry-offline", "retry-cleanup-failed", "retry-cross-cleanup-error")
}

func TestColdVMAcquireCanCleanFailedContainerBuildDuringItsBackoff(t *testing.T) {
	testColdVMAcquireDuringOtherBuildBackoff(t, false)
}

func TestColdVMAcquireDoesNotInheritBackoffFromConfiguredMirror(t *testing.T) {
	testColdVMAcquireDuringOtherBuildBackoff(t, true)
}

func testColdVMAcquireDuringOtherBuildBackoff(t *testing.T, mirror bool) {
	t.Helper()
	cfg := fixtureConfig(t)
	previous := BaseBuild{Key: strings.Repeat("c", 64), Environment: EnvironmentContainer, Image: "ubuntu-26.04", Project: cfg.Project + "-builder"}
	requested := ""
	if mirror {
		cfg.Image = "mirror:debian/13/cloud"
		previous.Environment, previous.Image = EnvironmentPair, ""
		requested = DefaultImage
	}
	cfg.StateDir = testkit.TempDir(t)
	cfg.RecipeRoot = testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(cfg.RecipeRoot, "manifest.sha256"), []byte("pinned recipe"), 0600)
	now := time.Now()
	buildStarted := errors.New("cold VM build reached")
	upstreamCalls := 0
	rt := Runtime{Config: cfg, Now: func() time.Time { return now },
		brokerMemoryProbe: syntheticBrokerMemory, memoryProbe: func() (MemoryCapacity, error) { return MemoryCapacity{Available: 64 << 30}, nil },
		diskUsageProbe: func(context.Context) (uint64, error) { return 10 << 30, nil },
		cacheProbe:     func(context.Context) (CacheUsage, error) { return CacheUsage{}, nil },
		Runner: &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
			switch command := strings.Join(args, " "); {
			case command == "image list images: debian/13/cloud type=virtual-machine --format json":
				upstreamCalls++
				if upstreamCalls == 2 {
					return nil, nil, buildStarted
				}
				return []byte(`[{"fingerprint":"` + strings.Repeat("a", 64) + `","architecture":"` + imageArchitecture() + `","type":"virtual-machine","aliases":[{"name":"debian/13/cloud"}]}]`), nil, nil
			case command == "query /1.0/storage-pools/default/resources":
				return []byte(`{"space":{"total":171798691840,"used":10737418240}}`), nil, nil
			case command == "project list --format csv -c n":
				return nil, nil, nil
			case command == "list --all-projects --format json", strings.HasPrefix(command, "image list local: user.subyard.build_key="):
				return []byte("[]"), nil, nil
			default:
				return nil, nil, fmt.Errorf("unexpected native command %s", command)
			}
		}},
	}
	registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("b", 32), LastError: upstreamRefreshDeferredPrefix + "build_failed",
		RetryAfter: now.Add(time.Minute), RetryAttempt: 1, Build: &previous}
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		t.Fatal(err)
	}
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: 1}
	spec, err := cfg.EnvironmentSpec(EnvironmentPair)
	if err != nil {
		t.Fatal(err)
	}
	spec.Image = requested
	grant, err := store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = rt.prepareEnvironment(context.Background(), store, grant, rt.slotRuntime(1, "")); !errors.Is(err, buildStarted) {
		t.Fatalf("another base's backoff blocked a cold VM build: %v", err)
	}
	got, err := rt.imageRegistry()
	if err != nil || got.Build != nil {
		t.Fatalf("VM build started before reconciling prior staging: build=%+v err=%v", got.Build, err)
	}
	previousCfg, err := cfg.withImage(previous.Image)
	if err != nil {
		t.Fatal(err)
	}
	previousRetry := got.BuildRetries[baseRetryKey(previous.Environment, previousCfg.Image)]
	vmRetry := got.BuildRetries[baseRetryKey(EnvironmentPair, "images:debian/13/cloud")]
	if len(got.BuildRetries) != 2 || !previousRetry.After.Equal(registry.RetryAfter) || previousRetry.Attempt != 1 || vmRetry.Attempt != 1 || !vmRetry.After.After(now) {
		t.Fatalf("build retry schedules interfered: previous=%+v vm=%+v", previousRetry, vmRetry)
	}
}

func testWarmAcquireImage(t *testing.T, image, environment string, modes ...string) {
	t.Helper()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			retry := strings.HasPrefix(mode, "retry-")
			offline := mode == "offline" || mode == "retry-offline"
			changed := mode != "warm" && !offline && !retry
			limitedDisk := changed && mode != "changed" && mode != "memory"
			deferred := mode == "disk" || mode == "memory" || mode == "invalid-newest" || mode == "changed"
			cfg := fixtureConfig(t)
			cfg.RecipeRoot = testkit.TempDir(t)
			manifest := filepath.Join(cfg.RecipeRoot, "manifest.sha256")
			testkit.WriteFile(t, manifest, []byte("pinned recipe"), 0600)
			if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			oldUpstream, newUpstream := strings.Repeat("a", 64), strings.Repeat("b", 64)
			selected, err := cfg.withImage(image)
			if err != nil {
				t.Fatal(err)
			}
			upstreamCalls := 0
			runtime := Runtime{Config: selected, diskUsageProbe: func(context.Context) (uint64, error) { return 10 << 30, nil }, Now: func() time.Time { return now },
				brokerMemoryProbe: syntheticBrokerMemory, cacheProbe: func(context.Context) (CacheUsage, error) { return CacheUsage{}, nil },
				memoryProbe: func() (MemoryCapacity, error) {
					if mode == "memory" && upstreamCalls == 2 {
						return MemoryCapacity{Available: 4 << 30}, nil
					}
					return MemoryCapacity{Available: 256 << 30}, nil
				}}
			recipe, err := runtime.recipeDigest(environment)
			if err != nil {
				t.Fatal(err)
			}
			base := BaseImage{Key: strings.Repeat("c", 64), Fingerprint: strings.Repeat("d", 64), Environment: environment, Image: image, Recipe: recipe, Architecture: imageArchitecture(), Upstream: oldUpstream, CreatedAt: now.Add(-time.Hour)}
			switch mode {
			case "recipe":
				testkit.WriteFile(t, manifest, []byte("new pinned recipe"), 0600)
			case "expired":
				base.CreatedAt = now.Add(-baseMaxAge - time.Hour)
			case "different-environment":
				base.Environment = EnvironmentContainer
			case "different-architecture":
				base.Architecture = "aarch64"
				if base.Architecture == imageArchitecture() {
					base.Architecture = "x86_64"
				}
			}
			runtime.Config = cfg // Acquire must select the requested OS itself.
			registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("e", 32), Bases: []BaseImage{base}}
			wantBuildError := ""
			if retry {
				// Debian VM refresh state is shared with this current Ubuntu container base.
				registry.RetryAfter = now.Add(time.Minute)
				registry.RetryAttempt = 1
				registry.LastError = "base_build_failed"
				wantBuildError = registry.LastError
				if mode == "retry-cleanup-failed" {
					registry.Build = &BaseBuild{Key: strings.Repeat("2", 64), Environment: EnvironmentPair,
						Project: cfg.Project + "-builder", Memory: 1 << 30}
					registry.LastError = "base_cleanup_failed"
					wantBuildError = registry.LastError
				} else if mode == "retry-cross-cleanup-error" {
					registry.Build = &BaseBuild{Key: strings.Repeat("2", 64), Environment: EnvironmentPair,
						Project: cfg.Project + "-builder", Memory: 1 << 30}
					wantBuildError = "base_cleanup_failed"
				} else if offline {
					wantBuildError = "upstream_lookup_failed"
				}
			}
			newest := base
			newest.Key, newest.Fingerprint = strings.Repeat("f", 64), strings.Repeat("1", 64)
			newest.CreatedAt = now.Add(-time.Minute)
			if mode == "invalid-newest" {
				registry.Bases = append(registry.Bases, newest)
			}
			if err := writeJSONAtomic(runtime.imageRegistryPath(), registry); err != nil {
				t.Fatal(err)
			}
			store := LeaseStore{Path: cfg.leaseState(), SlotCount: 1}
			spec, err := cfg.EnvironmentSpec(environment)
			if err != nil {
				t.Fatal(err)
			}
			spec.Image = image
			grant, err := store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
			if err != nil {
				t.Fatal(err)
			}
			alias := "debian/13/cloud"
			switch image {
			case "ubuntu-24.04":
				alias = "ubuntu/24.04/cloud"
			case "ubuntu-26.04":
				alias = "ubuntu/26.04/cloud"
			}
			buildRequired := errors.New("new base build reached")
			inventoryErr := errors.New("Incus image query unavailable")
			metadata := func(candidate BaseImage, owner string) incusImage {
				return incusImage{Fingerprint: candidate.Fingerprint, Type: environmentImageType(candidate.Environment), Architecture: candidate.Architecture,
					Properties: map[string]string{"user.subyard.base_owner": owner, "user.subyard.base_key": candidate.Key, "user.subyard.base_recipe": candidate.Recipe}}
			}
			runtime.Runner = &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch command {
				case "project list --format csv -c n":
					return nil, nil, errors.New("builder project inventory unavailable")
				case "query /1.0/storage-pools/default/resources":
					if limitedDisk {
						// 40 GiB fits the lease and reserve, but not the builder peak and reserve.
						return []byte(`{"space":{"total":42949672960,"used":10737418240}}`), nil, nil
					}
					return []byte(`{"space":{"total":171798691840,"used":10737418240}}`), nil, nil
				case "query /1.0/storage-pools/default":
					return []byte(`{"driver":"dir"}`), nil, nil
				case "image list images: " + alias + " type=" + environmentImageType(environment) + " --format json":
					upstreamCalls++
					if offline {
						return nil, nil, errors.New("upstream temporarily unavailable")
					}
					if mode == "changed" && upstreamCalls > 1 {
						return nil, nil, buildRequired
					}
					fingerprint := oldUpstream
					if changed {
						fingerprint = newUpstream
					}
					return []byte(`[{"fingerprint":"` + fingerprint + `","architecture":"` + imageArchitecture() + `","type":"` + environmentImageType(environment) + `","aliases":[{"name":"` + alias + `"}]}]`), nil, nil
				case "image list local: " + base.Fingerprint + " --project default --format json":
					if mode == "invalid-newest" {
						// An existing Incus alias keeps the older generation through pruning.
						return []byte(`[{"fingerprint":"` + base.Fingerprint + `","aliases":[{"name":"retained"}]}]`), nil, nil
					}
					payload, _ := json.Marshal([]incusImage{metadata(base, registry.Owner)})
					return payload, nil, nil
				case "query /1.0/images/" + base.Fingerprint + "?project=default":
					if mode == "cache-unavailable" {
						return nil, nil, inventoryErr
					}
					owner := registry.Owner
					if mode == "invalid-cache" {
						owner = "foreign"
					}
					payload, _ := json.Marshal(metadata(base, owner))
					return payload, nil, nil
				case "image list local: " + newest.Fingerprint + " --project default --format json":
					payload, _ := json.Marshal([]incusImage{metadata(newest, "foreign")})
					return payload, nil, nil
				case "query /1.0/images/" + newest.Fingerprint + "?project=default":
					payload, _ := json.Marshal(metadata(newest, "foreign"))
					return payload, nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected command %s", command)
			}}
			child := runtime.slotRuntime(1, "")
			acquired, err := runtime.prepareEnvironment(context.Background(), store, grant, child)
			wantCalls := 1
			if changed {
				wantCalls = 2
			}
			if upstreamCalls != wantCalls {
				t.Fatalf("upstream calls=%d, want %d (err=%v)", upstreamCalls, wantCalls, err)
			}
			stored, slotErr := storeSlot(store, grant.SlotID)
			if slotErr != nil {
				t.Fatal(slotErr)
			}
			if mode == "invalid-cache" || mode == "invalid-newest" {
				persisted, readErr := runtime.imageRegistry()
				if readErr != nil || len(persisted.Bases) == 0 || !persisted.Bases[0].Unusable {
					t.Fatalf("failed verification did not mark the newest base unusable: %+v, %v", persisted.Bases, readErr)
				}
			}
			if changed && !deferred {
				var capacity *CapacityError
				switch mode {
				case "cache-unavailable":
					if !errors.Is(err, inventoryErr) || errors.As(err, &capacity) {
						t.Fatalf("expected an ordinary verification error, got %v", err)
					}
					status := runtime.ResourceStatus(context.Background(), LeasePool{})
					if status.LastBuildError != "cached_base_check_failed" || status.BaseRefreshDeferred != "" || len(status.Bases) != 1 || status.Bases[0].Unusable {
						t.Fatalf("transient error should leave the base eligible: %+v", status)
					}
				default:
					if !errors.As(err, &capacity) || capacity.Resource != "disk" {
						t.Fatalf("expected builder disk refusal, got %v", err)
					}
				}
				if stored.BaseFingerprint != "" || acquired.BaseFingerprint != "" || child.Config.Image == base.Fingerprint {
					t.Fatal("refused acquire used a stale base")
				}
				return
			}
			if err != nil || acquired.BaseFingerprint != base.Fingerprint || stored.BaseFingerprint != base.Fingerprint || child.Config.Image != base.Fingerprint {
				t.Fatalf("warm base failed: fingerprint=%q pin=%q err=%v", acquired.BaseFingerprint, stored.BaseFingerprint, err)
			}
			if retry {
				persisted, err := runtime.imageRegistry()
				if err != nil {
					t.Fatal(err)
				}
				status := runtime.ResourceStatus(context.Background(), LeasePool{})
				if persisted.LastError != wantBuildError || status.BaseRefreshDeferred != "" ||
					status.LastBuildError != wantBuildError || !status.RetryAfter.Equal(registry.RetryAfter) {
					t.Fatalf("warm acquire changed backoff diagnostics: persisted=%q status=%q deferred=%q retry_after=%v",
						persisted.LastError, status.LastBuildError, status.BaseRefreshDeferred, status.RetryAfter)
				}
				if mode == "retry-cross-cleanup-error" && (persisted.Build == nil || persisted.CleanupRetry.Attempt != 1) {
					t.Fatalf("failed cleanup did not retain the builder and schedule a retry: %+v", persisted.Build)
				}
			}
			if deferred {
				resource := "disk"
				if mode == "memory" {
					resource = "memory"
				}
				if mode == "changed" {
					resource = "build_failed"
				}
				status := runtime.ResourceStatus(context.Background(), LeasePool{})
				if status.BaseRefreshDeferred != resource || status.LastBuildError != "" || status.RetryAfter.IsZero() == (mode == "changed") {
					t.Fatalf("deferred refresh missing or delayed: resource=%q last_build_error=%q retry_after=%v", status.BaseRefreshDeferred, status.LastBuildError, status.RetryAfter)
				}
			}
		})
	}
}

func TestPruneRetainsUnusableForeignImageWithoutBlockingHealthyBase(t *testing.T) {
	cfg := fixtureConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	old := BaseImage{Key: strings.Repeat("a", 64), Fingerprint: strings.Repeat("b", 64), Environment: EnvironmentPair, Recipe: strings.Repeat("c", 64), Architecture: "x86_64", Unusable: true, CreatedAt: time.Now()}
	current := old
	current.Key = strings.Repeat("d", 64)
	current.Fingerprint = strings.Repeat("e", 64)
	current.Unusable = false
	current.CreatedAt = old.CreatedAt.Add(-time.Minute)
	registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("f", 32), Bases: []BaseImage{old, current}}
	runtime := Runtime{Config: cfg, Runner: &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		command := strings.Join(args, " ")
		if strings.Contains(command, current.Fingerprint) {
			t.Fatal("unusable image displaced healthy current retention")
		}
		switch command {
		case "image list local: " + old.Fingerprint + " --project default --format json":
			return []byte(`[{"fingerprint":"` + old.Fingerprint + `"}]`), nil, nil
		case "query /1.0/images/" + old.Fingerprint + "?project=default":
			return []byte(`{"fingerprint":"` + old.Fingerprint + `","type":"virtual-machine","architecture":"x86_64","properties":{"user.subyard.base_owner":"foreign"}}`), nil, nil
		}
		return nil, nil, fmt.Errorf("unsafe command %s", command)
	}}}
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: 1}
	if err := runtime.pruneImages(context.Background(), store, &registry, false); err != nil {
		t.Fatalf("foreign image blocked healthy issuance: %v", err)
	}
	if len(registry.Bases) != 2 {
		t.Fatal("foreign image evidence was discarded")
	}
}

func TestBuilderPreCreationFailureRecoveryAfterRestart(t *testing.T) {
	for _, phase := range []string{"project-create", "init-empty", "partial-init", "init-active", "project-unavailable", "inventory-unavailable", "ssh-policy", "upstream-cache-miss", "upstream-wrong-archive", "upstream-late-upload"} {
		t.Run(phase, func(t *testing.T) {
			cfg := fixtureConfig(t)
			if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
				t.Fatal(err)
			}
			project, owner := cfg.Project+"-builder", strings.Repeat("a", 32)
			projectExists, vmExists := false, false
			buildKey := ""
			const archive = "fixture upstream archive"
			fingerprint := imageKey(archive)
			sourceFallback := strings.HasPrefix(phase, "upstream-")
			var stagedSource, sourceReferenced bool
			var uploadCheckpoint []byte
			const credentialFixture = `token='single-quoted credential' password="double-quoted credential" capability=bare-credential Authorization: Bearer header-credential`
			afterLocalInit := errors.New("builder reached cloud-init preparation from the local source")
			nativeFailure := &CommandError{Name: "incus", ExitCode: 1, Duration: 188 * time.Millisecond, Message: credentialFixture}
			stops, deletes, consoles := 0, 0, 0
			runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				command := strings.Join(args, " ")
				switch command {
				case "image list images: debian/13/cloud type=virtual-machine --format json":
					return []byte(`[{"fingerprint":"` + fingerprint + `","architecture":"` + imageArchitecture() + `","type":"virtual-machine","aliases":[{"name":"debian/13/cloud"}]}]`), nil, nil
				case "image list local: " + fingerprint + " --project default --format json":
					return []byte("[]"), nil, nil
				case "query /1.0/storage-pools/default/resources":
					return []byte(`{"space":{"total":171798691840,"used":10737418240}}`), nil, nil
				case "project list --format csv -c n":
					if phase == "project-unavailable" {
						return nil, nil, errors.New("native project inventory unavailable")
					}
					if projectExists {
						return []byte(project), nil, nil
					}
					return nil, nil, nil
				case "project get " + project + " user.subyard.managed", "config get e2e-base-1 user.subyard.managed --project " + project:
					return []byte(managedMarker), nil, nil
				case "project get " + project + " user.subyard.base_owner", "config get e2e-base-1 user.subyard.base_owner --project " + project:
					return []byte(owner), nil, nil
				case "config get e2e-base-1 user.subyard.base_key --project " + project:
					return []byte(buildKey), nil, nil
				case "project get " + project + " limits.cpu", "project get " + project + " limits.memory":
					return nil, nil, nil
				case "profile device list default --project " + project:
					return []byte("root\neth0"), nil, nil
				case "info e2e-base-1 --project " + project:
					if vmExists {
						return nil, nil, nil
					}
					return nil, nil, errors.New("instance absent before init")
				case "query /1.0/instances/e2e-base-1?project=" + project:
					body, err := json.Marshal(map[string]any{"type": "virtual-machine", "status": "Stopped", "stateful": false,
						"config":           map[string]string{"user.subyard.managed": managedMarker, "user.subyard.base_owner": owner, "user.subyard.base_key": buildKey, "volatile.uuid": "00000000-0000-0000-0000-000000000001"},
						"devices":          map[string]any{cloudInitDevice: map[string]string{"type": "disk", "source": "cloud-init:config"}},
						"expanded_devices": map[string]any{cloudInitDevice: map[string]string{"type": "disk", "source": "cloud-init:config"}}})
					return body, nil, err
				case "start e2e-base-1 --project " + project:
					if phase == "upstream-cache-miss" {
						return nil, nil, afterLocalInit
					}
					return nil, nil, nil
				case "operation list --project default --format json":
					return []byte(`[{"class":"task","description":"Downloading image","status_code":103}]`), nil, nil
				case "image delete " + fingerprint + " --project default":
					stagedSource = false
					return nil, nil, nil
				case "operation list --project " + project + " --format json":
					if phase == "init-active" {
						return []byte(`[{"class":"task","description":"Creating instance","status_code":103}]`), nil, nil
					}
					return []byte("[]"), nil, nil
				case "list --project " + project + " -f csv -c n":
					if phase == "inventory-unavailable" {
						return nil, nil, errors.New("native instance inventory unavailable")
					}
					if vmExists {
						return []byte("e2e-base-1"), nil, nil
					}
					return nil, nil, nil
				case "list e2e-base-1 --project " + project + " -f csv -c ns":
					return []byte("e2e-base-1,STOPPED"), nil, nil
				case "console e2e-base-1 --show-log --project " + project:
					consoles++
					return []byte("partial init stopped console"), nil, nil
				case "stop e2e-base-1 --force --project " + project:
					batch, err := (EventRecorder{StateDir: cfg.StateDir}).Export()
					if err != nil || len(batch.Incidents) != 1 {
						t.Fatalf("stop preceded durable partial-init capture: %+v %v", batch, err)
					}
					stops++
					return nil, nil, nil
				case "delete e2e-base-1 --project " + project:
					deletes++
					vmExists = false
					return nil, nil, nil
				case "list --all-projects --format json":
					if sourceReferenced {
						return []byte(`[{"project":"other","config":{"volatile.base_image":"` + fingerprint + `"}}]`), nil, nil
					}
					return []byte("[]"), nil, nil
				}
				switch {
				case sourceFallback && len(args) > 3 && args[0] == "image" && args[1] == "export":
					if args[2] != "images:"+fingerprint {
						t.Fatalf("export used the wrong image: %v", args)
					}
					body := archive
					if phase == "upstream-wrong-archive" {
						body += " changed after the fingerprint lookup"
					}
					testkit.WriteFile(t, args[3]+".tar.xz", []byte(body), 0600)
					return nil, nil, nil
				case sourceFallback && strings.HasPrefix(command, "image import "):
					if phase == "upstream-wrong-archive" {
						t.Fatal("import accepted different bytes under the requested fingerprint")
					}
					if !strings.Contains(command, "user.subyard.base_owner="+owner) || !strings.Contains(command, builderSourceMarker+"="+buildKey) {
						t.Fatalf("source imported without durable staging ownership: %v", args)
					}
					if phase == "upstream-late-upload" {
						var err error
						uploadCheckpoint, err = os.ReadFile(filepath.Join(cfg.StateDir, "images.json"))
						if err != nil {
							t.Fatal(err)
						}
						return nil, nil, context.Canceled
					}
					stagedSource = true
					return nil, nil, nil
				case phase == "upstream-cache-miss" && strings.HasPrefix(command, "init local:"+fingerprint+" "):
					if !stagedSource {
						t.Fatal("builder retried before the source import completed")
					}
					vmExists = true
					return nil, nil, nil
				case strings.HasPrefix(command, "query /1.0/instances/e2e-base-1/metadata?"):
					return []byte(`{"templates":{}}`), nil, nil
				case strings.HasPrefix(command, "exec e2e-base-1 "):
					if strings.HasSuffix(command, "systemctl reload-or-restart ssh.service") {
						return nil, nil, nativeFailure
					}
					if strings.Contains(command, "cloud-init status --wait") {
						return []byte(`{"status":"done"}`), nil, nil
					}
					if strings.HasSuffix(command, " passwd --status dev") {
						return []byte("dev P fixture"), nil, nil
					}
					return nil, nil, nil
				case strings.HasPrefix(command, "project create "+project+" "):
					if phase == "project-create" {
						return nil, nil, errors.New("native project creation failed")
					}
					projectExists = true
					return nil, nil, nil
				case strings.HasPrefix(command, "init images:"):
					for _, arg := range args {
						if value, ok := strings.CutPrefix(arg, "user.subyard.base_key="); ok {
							buildKey = value
						}
					}
					vmExists = phase == "partial-init" || phase == "ssh-policy"
					if phase == "ssh-policy" {
						return nil, nil, nil
					}
					if phase == "init-empty" {
						nativeFailure.Args = args
						return nil, nil, nativeFailure
					}
					if sourceFallback {
						nativeFailure.Args = args
						nativeFailure.Message = "Error: Failed instance creation: Failed getting remote image info: Failed getting image: The requested image couldn't be found"
						return nil, nil, nativeFailure
					}
					return nil, nil, errors.New("native init failed")
				case strings.HasPrefix(command, "project set "+project+" "), strings.HasPrefix(command, "profile device set default root "):
					return nil, nil, nil
				case command == "image list local: user.subyard.base_owner="+owner+" --project default --format json":
					if stagedSource {
						payload, err := json.Marshal([]incusImage{{Fingerprint: fingerprint, Properties: map[string]string{
							"user.subyard.base_owner": owner, builderSourceMarker: buildKey,
						}}})
						return payload, nil, err
					}
					return []byte("[]"), nil, nil
				case strings.HasPrefix(command, "image list local: user.subyard.build_key="):
					return []byte("[]"), nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected native command %s", command)
			}}
			runtime := Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: io.Discard, Now: time.Now,
				memoryProbe:    func() (MemoryCapacity, error) { return MemoryCapacity{Available: 64 << 30}, nil },
				diskUsageProbe: func(context.Context) (uint64, error) { return 10 << 30, nil },
				cacheProbe:     func(context.Context) (CacheUsage, error) { return CacheUsage{}, nil }}
			runtime.prepareDefaults()
			spec, err := cfg.EnvironmentSpec(EnvironmentPair)
			if err != nil {
				t.Fatal(err)
			}
			store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
			registry := ImageRegistry{SchemaVersion: 1, Owner: owner}
			grant := LeaseGrant{Environment: &spec}
			if phase == "ssh-policy" {
				grant, err = store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
				if err != nil {
					t.Fatal(err)
				}
				if err := store.mutateOwned(grant, func(slot *LeaseSlot, _ time.Time) error { slot.Reserved = true; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			_, buildErr := runtime.buildBase(context.Background(), store, grant, &registry, "recipe")
			if phase == "upstream-wrong-archive" {
				if buildErr == nil || !strings.Contains(buildErr.Error(), "exported upstream image fingerprint mismatch") || vmExists || stagedSource {
					t.Fatalf("builder failed to refuse a changed upstream archive: %v", buildErr)
				}
				return
			}
			if phase == "upstream-cache-miss" {
				if !errors.Is(buildErr, afterLocalInit) || !stagedSource {
					t.Fatalf("builder failed to resume from the verified local source: %v", buildErr)
				}
				dir := runtime.builderSourceDir(registry.Build)
				sourceReferenced = true
				if err := runtime.cleanupImageBuild(context.Background(), store, &registry); err != nil || !stagedSource || registry.Build != nil {
					t.Fatalf("unrelated download or shared source blocked cleanup: %v", err)
				}
				if err := runtime.ReapImages(context.Background(), store); err != nil || !stagedSource {
					t.Fatalf("reaper did not preserve the shared source: %v", err)
				}
				sourceReferenced = false
				if err := runtime.ReapImages(context.Background(), store); err != nil || stagedSource {
					t.Fatalf("reaper did not collect the released source: %v", err)
				}
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("staged archive remained after cleanup: %v", err)
				}
				return
			}
			if phase == "upstream-late-upload" {
				if !errors.Is(buildErr, context.Canceled) || len(uploadCheckpoint) == 0 {
					t.Fatalf("fixture did not reach the upload: %v", buildErr)
				}
				// Recovery starts from the last state before the client submits its upload.
				testkit.WriteFile(t, runtime.imageRegistryPath(), uploadCheckpoint, 0600)
				if err := runtime.ReapImages(context.Background(), store); err != nil {
					t.Fatal(err)
				}
				persisted, err := runtime.imageRegistry()
				if err != nil || persisted.Build != nil {
					t.Fatalf("recovery held the builder while Incus had no upload task: %v", err)
				}
				stagedSource = true // The surviving uploader creates the image after recovery.
				if err := runtime.ReapImages(context.Background(), store); err != nil || stagedSource {
					t.Fatalf("late upload escaped reconciliation: %v", err)
				}
				return
			}
			if phase == "ssh-policy" {
				persisted, err := runtime.imageRegistry()
				if !errors.Is(buildErr, nativeFailure) || err != nil || persisted.Build == nil || persisted.Build.IncidentID == "" || persisted.Build.Failure == nil || persisted.Build.Failure.Phase != "builder-preparation" {
					t.Fatalf("raw SSH failure lost durable builder receipt: %+v %v %v", persisted.Build, err, buildErr)
				}
				if err := runtime.QuarantineSlot(context.Background(), store, grant, buildErr); err != nil {
					t.Fatal(err)
				}
				batch, err := runtime.eventRecorder().Export()
				if err != nil || len(batch.Incidents) != 2 {
					t.Fatalf("missing builder/slot incidents: %+v %v", batch, err)
				}
				for _, incident := range batch.Incidents {
					if strings.Contains(incidentJSON(incident), "credential") {
						t.Fatal("private native output reached an incident")
					}
					if incident.SlotID != grant.SlotID || incident.ResourceGeneration != grant.ResourceGeneration || incident.LeaseEpoch != grant.LeaseEpoch {
						t.Fatalf("incident belongs to another allocation: %+v", incident)
					}
					if incident.IncidentID == persisted.Build.IncidentID {
						resource := incidentJSON(map[string]string{"resource_kind": "base_builder", "project": project, "vm": "e2e-base-1", "build_key": persisted.Build.Key})
						if incident.Diagnostics["resource"] != resource || !strings.Contains(incident.Diagnostics["readiness"], "exit_code=1 duration=188ms") || strings.Contains(incident.FailureReason, "private") {
							t.Fatalf("unsafe or missing native builder facts: %+v", incident)
						}
					} else if incident.Diagnostics["builder_incident"] != persisted.Build.IncidentID {
						t.Fatalf("quarantine lost builder incident reference: %+v", incident)
					}
				}
				return
			}
			failedStep := "native init failed"
			if phase == "project-create" {
				failedStep = "native project creation failed"
			} else if phase == "project-unavailable" {
				failedStep = "native project inventory unavailable"
			} else if phase == "inventory-unavailable" {
				failedStep = "native instance inventory unavailable"
			}
			if phase == "init-empty" {
				failedStep = "native output withheld"
			}
			if buildErr == nil || !strings.Contains(buildErr.Error(), failedStep) {
				t.Fatalf("native pre-creation/init failure missing: %v", buildErr)
			}
			// Drop all in-memory build state before cleanup.
			restarted := Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: io.Discard, Now: time.Now}
			registry, err = restarted.imageRegistry()
			if err != nil || registry.Build == nil || registry.Build.Failure == nil {
				t.Fatalf("pending native failure lost: %+v %v", registry, err)
			}
			if phase == "init-empty" {
				body, err := os.ReadFile(restarted.imageRegistryPath())
				if err != nil || strings.Contains(string(body), "credential") || strings.Contains(buildErr.Error(), "credential") {
					t.Fatalf("unsafe native failure reached builder state or public error: %v", err)
				}
			}
			err = restarted.cleanupImageBuild(context.Background(), store, &registry)
			uncertain := phase == "init-active" || phase == "project-unavailable" || phase == "inventory-unavailable"
			if uncertain {
				if err == nil || registry.Build == nil || stops != 0 || deletes != 0 {
					t.Fatalf("uncertain native state treated as absent: %v %+v", err, registry.Build)
				}
				return
			}
			if err != nil || registry.Build != nil {
				t.Fatalf("confirmed pre-creation/init failure blocks future work: %v %+v", err, registry.Build)
			}
			batch, err := restarted.eventRecorder().Export()
			if err != nil || len(batch.Incidents) != 1 || len(batch.Events) != 1 || batch.Events[0].Kind != "base_builder.cleaned" || batch.Events[0].IncidentID != batch.Incidents[0].IncidentID {
				t.Fatalf("missing cleanup evidence/receipt: %+v %v", batch, err)
			}
			if phase == "init-empty" {
				want := incidentJSON(&CommandEvidence{Command: "incus init", ExitCode: 1, DurationMS: 188, Error: "native output withheld"})
				if got := batch.Incidents[0].Diagnostics["builder_native_failure"]; got != want {
					t.Fatalf("missing redacted native init evidence: %q, want %q", got, want)
				}
			}
			if phase == "partial-init" {
				if consoles != 1 || stops != 1 || deletes != 1 || batch.Incidents[0].Diagnostics["vm_1_console_log"] != "partial init stopped console" {
					t.Fatal("partial init skipped native capture")
				}
			} else if consoles != 0 || stops != 0 || deletes != 0 || batch.Incidents[0].Diagnostics["builder_inventory"] != "verified_absent" {
				t.Fatal("absent builder probed or destructively touched")
			}
			persisted, err := restarted.imageRegistry()
			if err != nil || persisted.Build != nil {
				t.Fatalf("restart retained cleared builder reservation: %+v %v", persisted.Build, err)
			}
		})
	}
}
