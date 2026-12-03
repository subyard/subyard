package configsync

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

// commitYardDirectory stands in for the yard rename's own commit point.
func commitYardDirectory(t *testing.T, fixture *syncFixture, old, renamed string) {
	t.Helper()
	if err := os.Rename(filepath.Join(fixture.configHome, "yards", old), filepath.Join(fixture.configHome, "yards", renamed)); err != nil {
		t.Fatal(err)
	}
}

func preparedYardSourceRename(t *testing.T, fixture *syncFixture) *YardSourceRename {
	t.Helper()
	rename, err := PrepareYardSourceRename(fixture.options(false), "demo", "work")
	if err != nil || rename == nil {
		t.Fatalf("prepare = %v, %v", rename, err)
	}
	if err := rename.Finalize(); err != nil {
		t.Fatal(err)
	}
	return rename
}

func TestYardSourceRenameMovesSubtreeCacheAndManifest(t *testing.T) {
	fixture := renameSourceFixture(t)
	before := strings.TrimSpace(mustGit(t, fixture.source, "rev-parse", "HEAD"))
	objects := mustGit(t, fixture.source, "count-objects", "-v")
	rename, err := PrepareYardSourceRename(fixture.options(false), "demo", "work")
	if err != nil {
		t.Fatal(err)
	}
	if mustGit(t, fixture.source, "count-objects", "-v") != objects {
		t.Fatal("planning wrote source Git objects")
	}
	if got := strings.Join(rename.Consequences(), "\n"); !strings.Contains(got, "hosts/owner-a/yards/demo to hosts/owner-a/yards/work; no push") {
		t.Fatalf("consequences = %s", got)
	}
	if err := rename.Finalize(); err != nil {
		t.Fatal(err)
	}
	if err := rename.Verify(fixture.configHome); err != nil {
		t.Fatal(err)
	}
	commitYardDirectory(t, fixture, "demo", "work")
	if err := rename.Publish(fixture.configHome, nil); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, filepath.Join(fixture.source, "hosts/owner-a/yards/work/config.env"), "SSH_PORT=2234\n", 0o600)
	assertSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/work/overrides/agents/codex/rules/repo.rules"), "allow\n", 0o644)
	for _, gone := range []string{filepath.Join(fixture.source, "hosts/owner-a/yards/demo"), filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/demo")} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived", gone)
		}
	}
	diff := mustGit(t, fixture.source, "diff", "--name-status", "-M100%", before, "HEAD")
	for _, line := range strings.Split(strings.TrimSpace(diff), "\n") {
		if !strings.HasPrefix(line, "R100\t") || !strings.Contains(line, "/yards/work/") {
			t.Fatalf("non-content-preserving commit: %s", diff)
		}
	}
	if status := mustGit(t, fixture.source, "status", "--porcelain"); status != "" {
		t.Fatalf("source not clean after publication: %s", status)
	}
	next, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if next.NeedsApply() {
		t.Fatalf("rename did not converge with config sync: %+v", next)
	}
	if err := rename.Publish(fixture.configHome, nil); err != nil {
		t.Fatalf("repeat = %v", err)
	}
}

// The deferred index.lock release runs on the injected error path, which a
// crash skips; adopting a leftover owned lock is lockRenameIndex's shared
// behaviour with host rename, covered by its index lock tests.
func TestYardSourceRenamePublicationResumesAtEveryInterruption(t *testing.T) {
	type state struct {
		fixture *syncFixture
		rename  *YardSourceRename
	}
	interrupt.Sweep(t, interrupt.Case[state]{
		Setup: func(t *testing.T) state {
			fixture := renameSourceFixture(t)
			rename := preparedYardSourceRename(t, fixture)
			commitYardDirectory(t, fixture, "demo", "work")
			return state{fixture, rename}
		},
		Run: func(t *testing.T, s state, in *interrupt.Injector) interrupt.Outcome {
			return interrupt.Outcome{Err: s.rename.Publish(s.fixture.configHome, in.Hook("source"))}
		},
		Signature: func(t *testing.T, s state) any {
			// Commit IDs and the source record differ per fixture; the
			// signature records which planned state each one is in.
			tree := interrupt.Tree(t, s.fixture.configHome, ".sync/manifest.json", ".sync/source.json")
			state := func(current string, before, after []byte) string {
				switch current {
				case string(before):
					return "before"
				case string(after):
					return "after"
				}
				return "other: " + current
			}
			tree["head"] = state(strings.TrimSpace(mustGit(t, s.fixture.source, "rev-parse", "HEAD")), []byte(s.rename.BeforeCommit), []byte(s.rename.AfterCommit))
			manifest, _ := os.ReadFile(ManifestPath(s.fixture.configHome))
			tree["manifest"] = state(string(manifest), s.rename.ManifestBefore, s.rename.ManifestAfter)
			leftovers, _ := filepath.Glob(filepath.Join(s.fixture.source, ".git", "*index*"))
			for index, path := range leftovers {
				leftovers[index] = filepath.Base(path)
			}
			tree["git"] = strings.Join(leftovers, ",")
			tree["index"] = mustGit(t, s.fixture.source, "ls-files", "-s")
			tree["status"] = mustGit(t, s.fixture.source, "status", "--porcelain")
			for path, entry := range interrupt.Tree(t, filepath.Join(s.fixture.source, "hosts")) {
				tree["source/"+path] = entry
			}
			return tree
		},
		Completed: func(t *testing.T, s state, o interrupt.Outcome) {
			if o.Err != nil {
				t.Fatal(o.Err)
			}
			if strings.TrimSpace(mustGit(t, s.fixture.source, "rev-parse", "HEAD")) != s.rename.AfterCommit {
				t.Fatal("HEAD did not move to the rename commit")
			}
		},
		Interrupted: func(t *testing.T, _ state, p interrupt.Point, o interrupt.Outcome) {
			if !errors.Is(o.Err, interrupt.ErrInjected) {
				t.Fatalf("error = %v, want the injected failure at %s", o.Err, p)
			}
		},
		Resumed: func(t *testing.T, _ state, p interrupt.Point, o interrupt.Outcome) {
			if o.Err != nil {
				t.Fatalf("Publish after %s: %v", p, o.Err)
			}
		},
		MinPoints: 6,
		Require:   []string{"source-index-lock", "source-tree", "source-head", "source-index", "source-cache", "source-manifest"},
	})
}

func TestYardSourceRenameRefusesUnsafeSourcesWithoutChanges(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, fixture *syncFixture) string{
		"dirty source": func(t *testing.T, fixture *syncFixture) string {
			writeSyncTestFile(t, filepath.Join(fixture.source, "hosts/owner-a/yards/demo/config.env"), "SSH_PORT=2299\n", 0o600)
			return "tracked or untracked changes"
		},
		"source ahead of the applied commit": func(t *testing.T, fixture *syncFixture) string {
			fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/12\n")
			fixture.commit("unsynced")
			return "run yard config sync"
		},
		"cache restore drift": func(t *testing.T, fixture *syncFixture) string {
			writeSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/demo/overrides/agents/codex/rules/repo.rules"), "deny\n", 0o644)
			return "differs from the applied source"
		},
		"occupied source destination": func(t *testing.T, fixture *syncFixture) string {
			fixture.writeSource("hosts/owner-a/yards/work/config.env", "SSH_PORT=2235\n")
			fixture.commit("work")
			plan, err := BuildPlan(fixture.options(false))
			if err != nil {
				t.Fatal(err)
			}
			if err := Apply(plan); err != nil {
				t.Fatal(err)
			}
			return "already exists"
		},
		"unregistered source": func(t *testing.T, fixture *syncFixture) string {
			if err := os.Remove(SourceRecordPath(fixture.configHome)); err != nil {
				t.Fatal(err)
			}
			return "no registered configuration source"
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := renameSourceFixture(t)
			want := setup(t, fixture)
			head := mustGit(t, fixture.source, "rev-parse", "HEAD")
			objects := mustGit(t, fixture.source, "count-objects", "-v")
			tree := interrupt.Tree(t, fixture.configHome)
			if _, err := PrepareYardSourceRename(fixture.options(false), "demo", "work"); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("prepare = %v, want %q", err, want)
			}
			if mustGit(t, fixture.source, "rev-parse", "HEAD") != head || mustGit(t, fixture.source, "count-objects", "-v") != objects {
				t.Fatal("refusal changed the source")
			}
			if !maps.Equal(tree, interrupt.Tree(t, fixture.configHome)) {
				t.Fatal("refusal changed the configuration root")
			}
		})
	}
}

func TestYardSourceRenameVerifyRefusesSourceChangedAfterPlanning(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, fixture *syncFixture){
		"new commit": func(t *testing.T, fixture *syncFixture) {
			fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/12\n")
			fixture.commit("concurrent")
		},
		"dirty worktree": func(t *testing.T, fixture *syncFixture) {
			writeSyncTestFile(t, filepath.Join(fixture.source, "notes.txt"), "x\n", 0o600)
		},
		"manifest": func(t *testing.T, fixture *syncFixture) {
			content, err := os.ReadFile(ManifestPath(fixture.configHome))
			if err != nil {
				t.Fatal(err)
			}
			writeSyncTestFile(t, ManifestPath(fixture.configHome), string(content)+" ", 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := renameSourceFixture(t)
			rename := preparedYardSourceRename(t, fixture)
			change(t, fixture)
			if err := rename.Verify(fixture.configHome); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("verify = %v, want a stale plan", err)
			}
		})
	}
}

// A source that moved on after the commit point is not the rename's to
// change: Publish changes nothing and defers it to a yard check finding.
func TestYardSourceRenamePublicationDefersWhenHeadMoved(t *testing.T) {
	fixture := renameSourceFixture(t)
	rename := preparedYardSourceRename(t, fixture)
	commitYardDirectory(t, fixture, "demo", "work")
	fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/12\n")
	fixture.commit("concurrent")
	head := mustGit(t, fixture.source, "rev-parse", "HEAD")
	var deferred *SourceDeferred
	for range 2 {
		if err := rename.Publish(fixture.configHome, nil); !errors.As(err, &deferred) || deferred.OldPath != "hosts/owner-a/yards/demo" {
			t.Fatalf("publish = %v", err)
		}
	}
	// The managed cache and manifest paths are local and follow the rename.
	if _, err := os.Lstat(filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deferred publication left the old cache: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/work")); err != nil {
		t.Fatalf("deferred publication did not move the cache: %v", err)
	}
	manifest, err := os.ReadFile(ManifestPath(fixture.configHome))
	if err != nil || strings.Contains(string(manifest), "yards/demo/") || !strings.Contains(string(manifest), "yards/work/") || !strings.Contains(string(manifest), rename.BeforeCommit) {
		t.Fatalf("deferred manifest = %s, %v", manifest, err)
	}
	if mustGit(t, fixture.source, "rev-parse", "HEAD") != head {
		t.Fatal("deferred publication moved the source HEAD")
	}
}

func mustGit(t *testing.T, directory string, arguments ...string) string {
	t.Helper()
	output, err := gitOutput(directory, arguments...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(arguments, " "), err)
	}
	return output
}

// While a renamed yard's source still has the old subtree, config sync
// refuses instead of registering the old yard again.
func TestConfigSyncRefusesWhileADeferredYardSourceMoveIsOpen(t *testing.T) {
	fixture := renameSourceFixture(t)
	rename := preparedYardSourceRename(t, fixture)
	commitYardDirectory(t, fixture, "demo", "work")
	fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/12\n")
	fixture.commit("concurrent")
	var deferred *SourceDeferred
	if err := rename.Publish(fixture.configHome, nil); !errors.As(err, &deferred) {
		t.Fatalf("publish = %v", err)
	}
	if err := RecordYardRenameSourceFinding(fixture.configHome, "demo", "work", deferred); err != nil {
		t.Fatal(err)
	}
	_, err := BuildPlan(fixture.options(false))
	if err == nil || !strings.Contains(err.Error(), "still has hosts/owner-a/yards/demo; move it to hosts/owner-a/yards/work") {
		t.Fatalf("config sync with an open source move = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused sync brought the old yard back: %v", err)
	}
	mustGit(t, fixture.source, "mv", "hosts/owner-a/yards/demo", "hosts/owner-a/yards/work")
	// An uncommitted move is not what config sync applies.
	if _, err := BuildPlan(fixture.options(false)); err == nil || !strings.Contains(err.Error(), "still has hosts/owner-a/yards/demo") {
		t.Fatalf("config sync after an uncommitted move = %v", err)
	}
	fixture.commit("move the renamed yard")
	if _, err := BuildPlan(fixture.options(false)); err != nil && strings.Contains(err.Error(), "still has hosts/owner-a/yards/demo") {
		t.Fatalf("sync still refused after the source move: %v", err)
	}
}

// Once the operator commits the move, the finding is resolved for good: a
// later new yard that reuses the old name is not the renamed one.
func TestResolvedYardSourceFindingIgnoresALaterYardWithTheOldName(t *testing.T) {
	fixture := renameSourceFixture(t)
	rename := preparedYardSourceRename(t, fixture)
	commitYardDirectory(t, fixture, "demo", "work")
	fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/12\n")
	fixture.commit("concurrent")
	var deferred *SourceDeferred
	if err := rename.Publish(fixture.configHome, nil); !errors.As(err, &deferred) {
		t.Fatalf("publish = %v", err)
	}
	if err := RecordYardRenameSourceFinding(fixture.configHome, "demo", "work", deferred); err != nil {
		t.Fatal(err)
	}
	mustGit(t, fixture.source, "mv", "hosts/owner-a/yards/demo", "hosts/owner-a/yards/work")
	fixture.commit("move the renamed yard")
	if output, err := exec.Command("cp", "-a", filepath.Join(fixture.source, "hosts/owner-a/yards/work"),
		filepath.Join(fixture.source, "hosts/owner-a/yards/demo")).CombinedOutput(); err != nil {
		t.Fatalf("copy yard: %v %s", err, output)
	}
	mustGit(t, fixture.source, "add", "-A")
	fixture.commit("add a new yard named demo")
	findings, err := YardRenameSourceFindings(fixture.configHome)
	if err != nil || len(findings) != 0 {
		t.Fatalf("findings after a later yard demo = %+v, %v", findings, err)
	}
	if _, err := BuildPlan(fixture.options(false)); err != nil && strings.Contains(err.Error(), "still has hosts/owner-a/yards/demo") {
		t.Fatalf("a later yard demo revived the finding: %v", err)
	}
}

// With the managed cache under both names, the new name's copy wins, so the
// old name does not stay registered through the cache.
func TestDeferredYardSourceRenameKeepsOnlyTheNewCache(t *testing.T) {
	fixture := renameSourceFixture(t)
	rename := preparedYardSourceRename(t, fixture)
	commitYardDirectory(t, fixture, "demo", "work")
	oldCache := filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/demo")
	newCache := filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/work")
	if output, err := exec.Command("cp", "-a", oldCache, newCache).CombinedOutput(); err != nil {
		t.Fatalf("copy cache: %v %s", err, output)
	}
	fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/12\n")
	fixture.commit("concurrent")
	var deferred *SourceDeferred
	if err := rename.Publish(fixture.configHome, nil); !errors.As(err, &deferred) {
		t.Fatalf("publish = %v", err)
	}
	if _, err := os.Lstat(oldCache); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old cache survived: %v", err)
	}
	if err := RecordYardRenameSourceFinding(fixture.configHome, "demo", "work", deferred); err != nil {
		t.Fatal(err)
	}
	findings, err := YardRenameSourceFindings(fixture.configHome)
	if err != nil || len(findings) != 1 || !strings.Contains(findings[0].Message(), "cached settings of yard demo were discarded") {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if _, err := config.FindYardRegistrationFile(fixture.configHome, "demo"); !errors.Is(err, config.ErrUnknownYard) {
		t.Fatalf("old name still registered: %v", err)
	}
}
