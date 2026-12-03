package yardrename

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

type sourceFixture struct {
	*fixture
	source string
}

var sourceSettings = map[string]string{
	"config.env": "SSH_PORT=2234\n",
	"overrides/agents/codex/rules/repo.rules": "allow\n",
}

func git(t *testing.T, directory string, arguments ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

// newSourceFixture registers yard vpn's settings in an applied Git source of
// owner-a. Without local, vpn is registered only by the source. Fixed Git
// dates keep every commit, and so every sweep run, identical.
func newSourceFixture(t *testing.T, local bool) *sourceFixture {
	t.Helper()
	t.Setenv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	f := &sourceFixture{fixture: newFixture(t), source: testkit.TempDir(t)}
	if !local {
		if err := os.RemoveAll(filepath.Join(f.home, "yards", "vpn")); err != nil {
			t.Fatal(err)
		}
	}
	git(t, f.source, "init", "-q", "-b", "main")
	git(t, f.source, "config", "user.name", "Subyard Test")
	git(t, f.source, "config", "user.email", "test@invalid")
	testkit.WriteFile(t, filepath.Join(f.source, "subyard-config.json"), []byte(`{"schemaVersion":1}`+"\n"), 0o644)
	manifest := map[string]any{"schemaVersion": 2, "generation": 1, "sourceId": strings.Repeat("a", 64), "hostId": "owner-a", "sourceSchema": 1, "sourceDigest": strings.Repeat("b", 64)}
	var files []map[string]any
	for _, relative := range slices.Sorted(maps.Keys(sourceSettings)) {
		content := sourceSettings[relative]
		path := filepath.Join(f.source, "hosts", "owner-a", "yards", "vpn", relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(content), 0o644)
		cache := filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "vpn", relative)
		if err := os.MkdirAll(filepath.Dir(cache), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, cache, []byte(content), 0o600)
		sum := sha256.Sum256([]byte(content))
		files = append(files, map[string]any{"path": filepath.ToSlash(filepath.Join(config.GitSettingsRelativePath, "yards", "vpn", relative)),
			"digest": hex.EncodeToString(sum[:]), "mode": 0o600, "generation": 1})
	}
	git(t, f.source, "add", "-A")
	git(t, f.source, "commit", "-q", "-m", "initial")
	manifest["sourceCommit"], manifest["files"] = git(t, f.source, "rev-parse", "HEAD"), files
	payload, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, configsync.ManifestPath(f.home), append(payload, '\n'), 0o600)
	if err := configsync.RegisterSource(f.home, f.source); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *sourceFixture) sourceFacts(t *testing.T) Facts {
	t.Helper()
	facts := f.facts("work")
	facts.MintID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	facts.Source, facts.SourceRefusal = configsync.PrepareYardSourceRename(configsync.Options{ConfigHome: f.home}, "vpn", "work")
	return facts
}

func (f *sourceFixture) apply(t *testing.T, in *interrupt.Injector) error {
	t.Helper()
	plan, err := Prepare(f.sourceFacts(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Source.Finalize(); err != nil {
		t.Fatal(err)
	}
	engine := f.engine()
	if in != nil {
		engine.failIO = in.Hook("rename")
	}
	return engine.Apply(context.Background(), plan)
}

func (f *sourceFixture) assertSourceRenamed(t *testing.T) {
	t.Helper()
	for relative, content := range sourceSettings {
		for _, path := range []string{filepath.Join(f.source, "hosts", "owner-a", "yards", "work", relative), filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "work", relative)} {
			if got, err := os.ReadFile(path); err != nil || string(got) != content {
				t.Fatalf("%s = %q, %v", path, got, err)
			}
		}
	}
	if status := git(t, f.source, "status", "--porcelain"); status != "" {
		t.Fatalf("source is not clean: %s", status)
	}
	if subject := git(t, f.source, "log", "-1", "--format=%s"); subject != "Rename yard settings vpn to work" {
		t.Fatalf("source commit = %q", subject)
	}
	manifest, err := os.ReadFile(configsync.ManifestPath(f.home))
	if err != nil || strings.Contains(string(manifest), "/yards/vpn/") || !strings.Contains(string(manifest), git(t, f.source, "rev-parse", "HEAD")) {
		t.Fatalf("manifest = %s, %v", manifest, err)
	}
}

func TestRenameMovesSourceManagedYardSettings(t *testing.T) {
	for _, local := range []bool{true, false} {
		f := newSourceFixture(t, local)
		plan, err := Prepare(f.sourceFacts(t))
		if err != nil {
			t.Fatal(err)
		}
		if plan.CreatedDirectory == local {
			t.Fatalf("local=%v: created directory = %v", local, plan.CreatedDirectory)
		}
		if got := strings.Join(plan.Consequences(), "\n"); !strings.Contains(got, "local Git commit") || !strings.Contains(got, "managed settings cache") {
			t.Fatalf("consequences = %s", got)
		}
		if err := f.apply(t, nil); err != nil {
			t.Fatal(err)
		}
		f.assertSourceRenamed(t)
		if _, err := os.Lstat(filepath.Join(f.home, "yards", "vpn")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("local=%v: yards/vpn survived", local)
		}
	}
}

func TestRenameRollsBackWhenTheSourceMovedAfterConfirmation(t *testing.T) {
	for _, local := range []bool{true, false} {
		f := newSourceFixture(t, local)
		before := interrupt.Tree(t, f.home)
		plan, err := Prepare(f.sourceFacts(t))
		if err != nil {
			t.Fatal(err)
		}
		if err := plan.Source.Finalize(); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(f.source, "notes.txt"), []byte("x\n"), 0o644)
		git(t, f.source, "add", "notes.txt")
		git(t, f.source, "commit", "-q", "-m", "concurrent")
		if err := f.engine().Apply(context.Background(), plan); !errors.Is(err, domain.ErrPlanStale) {
			t.Fatalf("local=%v: apply = %v, want a stale plan", local, err)
		}
		if after := interrupt.Tree(t, f.home); !mapsEqual(before, after) {
			t.Fatalf("local=%v: refused rename changed the configuration root", local)
		}
		if f.services["github"] != "vpn" {
			t.Fatalf("local=%v: profile service not restored: %q", local, f.services["github"])
		}
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if b[key] != value {
			return false
		}
	}
	return true
}

func TestSourceManagedRenameRecoversFromEveryInterruption(t *testing.T) {
	for _, local := range []bool{true, false} {
		// The commit point is the yards/OLD rename; a source-only yard first
		// creates its local directory.
		commit := 7
		require := []string{"journal-write", "registration-write", "identity-write", "ssh-include-add", "agent-lock", "profiles-remove", "commit",
			"source-index-lock", "source-tree", "source-head", "source-index", "source-cache", "source-manifest", "markers", "journal-cleanup"}
		if !local {
			commit = 8
			require = append(require, "directory-create")
		}
		t.Run(map[bool]string{true: "local registration", false: "source registration"}[local], func(t *testing.T) {
			type state struct{ f *sourceFixture }
			interrupt.Sweep(t, interrupt.Case[state]{
				Setup: func(t *testing.T) state { return state{newSourceFixture(t, local)} },
				Run: func(t *testing.T, s state, in *interrupt.Injector) interrupt.Outcome {
					return interrupt.Outcome{Err: s.f.apply(t, in)}
				},
				Resume: func(t *testing.T, s state) interrupt.Outcome {
					_, _, err := s.f.engine().Recover(context.Background(), s.f.home)
					return interrupt.Outcome{Err: err}
				},
				Signature: func(t *testing.T, s state) any {
					// The source registration records the per-run checkout path.
					tree := interrupt.Tree(t, filepath.Dir(s.f.home), "config/.sync/source.json", "operator/.ssh/.subyard-config.lock")
					for path, entry := range interrupt.Tree(t, s.f.source, ".git") {
						tree["source/"+path] = entry
					}
					tree["head"] = git(t, s.f.source, "rev-parse", "HEAD")
					tree["index"] = git(t, s.f.source, "ls-files", "-s")
					leftovers, _ := filepath.Glob(filepath.Join(s.f.source, ".git", "*index*"))
					for index, path := range leftovers {
						leftovers[index] = filepath.Base(path)
					}
					tree["git"] = strings.Join(leftovers, ",")
					tree["marker"] = s.f.markers["subyard-vpn/yard-vpn"]
					tree["service"] = s.f.services["github"]
					tree["credential"] = s.f.credentials["cred-1"]
					return tree
				},
				Completed: func(t *testing.T, s state, o interrupt.Outcome) {
					if o.Err != nil {
						t.Fatal(o.Err)
					}
					s.f.assertSourceRenamed(t)
				},
				Interrupted: func(t *testing.T, _ state, p interrupt.Point, o interrupt.Outcome) {
					if !errors.Is(o.Err, interrupt.ErrInjected) {
						t.Fatalf("error = %v, want the injected failure at %s", o.Err, p)
					}
				},
				Resumed: func(t *testing.T, _ state, p interrupt.Point, o interrupt.Outcome) {
					if o.Err != nil {
						t.Fatalf("Recover after %s: %v", p, o.Err)
					}
				},
				Committed: func(p interrupt.Point) bool { return p.Ordinal > commit },
				MinPoints: len(require),
				Require:   require,
			})
		})
	}
}
