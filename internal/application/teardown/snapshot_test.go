package teardown

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

func TestTeardownSnapshotRejectsNewResourceAndArtifactChanges(t *testing.T) {
	resource := ports.TeardownResource{Kind: "instance", Name: "approved", Binding: strings.Repeat("a", 64)}
	approved := &uninstall.TeardownSnapshot{Resources: []ports.TeardownResource{resource}, Artifacts: []ports.TeardownArtifact{{Path: "owned", Binding: "before"}}}
	converged := &uninstall.TeardownSnapshot{Artifacts: []ports.TeardownArtifact{{Path: "owned"}}}
	if err := checkSnapshot(approved, converged); err != nil {
		t.Fatal(err)
	}
	newTarget := &uninstall.TeardownSnapshot{Resources: []ports.TeardownResource{resource, {Kind: "instance", Name: "new", Binding: strings.Repeat("b", 64)}}, Artifacts: approved.Artifacts}
	if err := checkSnapshot(approved, newTarget); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("new resource accepted: %v", err)
	}
	altered := &uninstall.TeardownSnapshot{Resources: approved.Resources, Artifacts: []ports.TeardownArtifact{{Path: "owned", Binding: "after"}}}
	if err := checkSnapshot(approved, altered); !errors.Is(err, domain.ErrPlanStale) {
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
			approved := &uninstall.TeardownSnapshot{Artifacts: []ports.TeardownArtifact{{Path: path, Binding: before}}}
			current := &uninstall.TeardownSnapshot{Artifacts: []ports.TeardownArtifact{{Path: path, Binding: after}}}
			if err := checkSnapshot(approved, current); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("%s drift with preserved size and permissions accepted: %v", kind, err)
			}
		})
	}
}

func TestTeardownArtifactBindingIncludesOwnership(t *testing.T) {
	path := filepath.Join(testkit.TempDir(t), "owned")
	testkit.WriteFile(t, path, []byte("protected"), 0600)
	current, err := uninstall.ArtifactBinding(path)
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := uninstall.CaptureArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"UID", "GID"} {
		entries := slices.Clone(artifact.Entries)
		if field == "UID" {
			entries[0].UID++
		} else {
			entries[0].GID++
		}
		body, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		output := hex.EncodeToString(sum[:])
		approved := &uninstall.TeardownSnapshot{Artifacts: []ports.TeardownArtifact{{Path: path, Binding: output}}}
		after := &uninstall.TeardownSnapshot{Artifacts: []ports.TeardownArtifact{{Path: path, Binding: current}}}
		if err := checkSnapshot(approved, after); !errors.Is(err, domain.ErrPlanStale) {
			t.Fatalf("%s drift accepted: %v", field, err)
		}
	}
}

func TestFullTeardownSnapshotCanonicalizesNativePartialPeers(t *testing.T) {
	service, _ := newTestService(t)
	loaded := testYard(t, service, "default")
	execution := &Execution{}
	order := []string{"default", "neighbor", "stopped", "partial"}
	for _, name := range order {
		execution.Yards = append(execution.Yards, uninstall.RecoveryYard{Context: domain.Context{YardName: name}})
	}
	fresh, err := service.captureSnapshot(context.Background(), loaded, ports.ReconcileState{}, nil, execution.contexts())
	if err != nil {
		t.Fatal(err)
	}
	approved := *fresh
	approved.Registered = execution.contexts()
	if err := checkSnapshot(&approved, fresh); err != nil {
		t.Fatal("unchanged native-only partial peer rejected", err)
	}
	for index, yard := range execution.Yards {
		if yard.Context.YardName != order[index] {
			t.Fatal("canonical peer projection changed execution order")
		}
	}
	fresh.Registered[1].SSHPort++
	if err := checkSnapshot(&approved, fresh); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatal("changed peer fact was admitted", err)
	}
}

// The network policy of a full teardown loads its yards from the retained
// runtime, not from the original repository root, which may be gone.
func TestFullTeardownLoadsNetworkContextsFromItsRuntime(t *testing.T) {
	service := &Service{RepositoryRoot: "/retained"}
	original := domain.Context{Paths: domain.RuntimePaths{RepositoryRoot: "/missing-original-runtime", ConfigDir: "/missing-original-runtime/config"}}
	execution := &Execution{Full: true, RecoveryPlan: uninstall.RecoveryPlan{Yards: []uninstall.RecoveryYard{{Context: original}}}}
	contexts := service.networkContexts(execution)
	if len(contexts) != 1 || contexts[0].Paths.ConfigDir != "/retained/config" || contexts[0].Paths.RepositoryRoot != "/retained" {
		t.Fatalf("full teardown network contexts = %+v", contexts)
	}
}
