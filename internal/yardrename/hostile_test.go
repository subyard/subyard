package yardrename

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// hostileEdits change what a rename observed, as an operator or another tool
// might while a rename is interrupted. Each acts on whichever yard name the
// interrupted rename left.
var hostileEdits = map[string]func(t *testing.T, f *sourceFixture){
	"symlinked ssh config": func(t *testing.T, f *sourceFixture) {
		path := sshConfigPath(f.operator)
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		real := filepath.Join(f.operator, "dotfiles-ssh-config")
		mustWrite(t, real, content)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, path); err != nil {
			t.Fatal(err)
		}
	},
	"ssh config removed": func(t *testing.T, f *sourceFixture) {
		mustRemove(t, sshConfigPath(f.operator))
	},
	"include lines removed": func(t *testing.T, f *sourceFixture) {
		mustWrite(t, sshConfigPath(f.operator), []byte("Host other\n"))
	},
	"old snippet removed": func(t *testing.T, f *sourceFixture) {
		mustRemove(t, domain.NameArtifacts(f.operator, f.data, "vpn").SSHSnippet)
	},
	"new snippet created": func(t *testing.T, f *sourceFixture) {
		mustWrite(t, domain.NameArtifacts(f.operator, f.data, "work").SSHSnippet, []byte("Host yard-vpn\n"))
	},
	"registration edited": func(t *testing.T, f *sourceFixture) {
		appendCurrent(t, f, "config.env", "# operator edit\n")
	},
	"identity edited": func(t *testing.T, f *sourceFixture) {
		for _, name := range []string{"vpn", "work"} {
			if _, err := os.Lstat(config.YardIdentityPath(f.home, name)); err == nil {
				mustWrite(t, config.YardIdentityPath(f.home, name), []byte(`{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b","formerNames":["older"]}`+"\n"))
			}
		}
	},
	"source HEAD moved": func(t *testing.T, f *sourceFixture) {
		if f.source == "" {
			return
		}
		mustWrite(t, filepath.Join(f.source, "shared", "config.env"), []byte("YARD_IMAGE=images:debian/12\n"))
		git(t, f.source, "add", "-A")
		git(t, f.source, "commit", "-q", "-m", "concurrent")
	},
}

func mustWrite(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func appendCurrent(t *testing.T, f *sourceFixture, name, line string) {
	t.Helper()
	for _, yard := range []string{"vpn", "work"} {
		path := filepath.Join(f.home, "yards", yard, name)
		if content, err := os.ReadFile(path); err == nil {
			mustWrite(t, path, append(content, line...))
		}
	}
}

// failAt fails the rename's nth durable step.
func failAt(n int) (func(string) error, *[]string) {
	var seen []string
	return func(point string) error {
		seen = append(seen, point)
		if len(seen) == n {
			return fmt.Errorf("interrupted at %s", point)
		}
		return nil
	}, &seen
}

// I1: once Prepare passes, nothing after the commit point refuses. Every
// hostile edit, made either before planning or while a rename is interrupted
// at any step, ends with Prepare refusing or Recover removing the journal.
func TestRenameConvergesAcrossInterruptionsAndHostileEdits(t *testing.T) {
	for _, withSource := range []bool{false, true} {
		setup := func(t *testing.T) *sourceFixture {
			if withSource {
				return newSourceFixture(t, true)
			}
			return &sourceFixture{fixture: newFixture(t)}
		}
		prepare := func(t *testing.T, f *sourceFixture) (Plan, error) {
			if !withSource {
				return Prepare(f.facts("work"))
			}
			plan, err := Prepare(f.sourceFacts(t))
			if err == nil {
				err = plan.Source.Finalize()
			}
			return plan, err
		}
		// A clean run names every durable step.
		f := setup(t)
		plan, err := prepare(t, f)
		if err != nil {
			t.Fatal(err)
		}
		engine := f.engine()
		count, seen := failAt(-1)
		engine.failIO = count
		if err := engine.Apply(context.Background(), plan); err != nil {
			t.Fatal(err)
		}
		steps := len(*seen)
		for name, edit := range hostileEdits {
			t.Run(fmt.Sprintf("source=%v/%s/before planning", withSource, name), func(t *testing.T) {
				f := setup(t)
				edit(t, f)
				plan, err := prepare(t, f)
				if err != nil {
					return // Prepare refused.
				}
				if err := f.engine().Apply(context.Background(), plan); err != nil && !errors.Is(err, domain.ErrPlanStale) {
					t.Fatalf("apply after a passed Prepare: %v", err)
				}
				assertNoJournal(t, f)
			})
			for step := 1; step <= steps; step++ {
				t.Run(fmt.Sprintf("source=%v/%s/after step %d", withSource, name, step), func(t *testing.T) {
					f := setup(t)
					plan, err := prepare(t, f)
					if err != nil {
						t.Fatal(err)
					}
					engine := f.engine()
					engine.failIO, _ = failAt(step)
					if err := engine.Apply(context.Background(), plan); err == nil {
						t.Fatal("the interruption did not stop the rename")
					}
					edit(t, f)
					if _, _, err := f.engine().Recover(context.Background(), f.home); err != nil {
						t.Fatalf("Recover: %v", err)
					}
					assertNoJournal(t, f)
				})
			}
		}
	}
}

func assertNoJournal(t *testing.T, f *sourceFixture) {
	t.Helper()
	if _, pending, err := Pending(f.home); err != nil || pending {
		t.Fatalf("journal remains: pending=%v err=%v", pending, err)
	}
}

// A source that moved on after the commit point is a yard check finding until
// the operator moves the subtree there; the rename itself completes.
func TestRenameRecordsADeferredSourceMove(t *testing.T) {
	f := newSourceFixture(t, true)
	plan, err := Prepare(f.sourceFacts(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Source.Finalize(); err != nil {
		t.Fatal(err)
	}
	engine := f.engine()
	engine.failIO = func(point string) error {
		if point == "source-index-lock" {
			return errors.New("interrupted")
		}
		return nil
	}
	if err := engine.Apply(context.Background(), plan); err == nil {
		t.Fatal("the interruption did not stop the rename")
	}
	hostileEdits["source HEAD moved"](t, f)
	if _, committed, err := f.engine().Recover(context.Background(), f.home); err != nil || !committed {
		t.Fatalf("Recover = %v, committed %v", err, committed)
	}
	// The local side is whole: the old name is not registered through the
	// managed cache, and the renamed yard keeps its Git-managed layer.
	if _, err := config.FindYardRegistrationFile(f.home, "vpn"); !errors.Is(err, config.ErrUnknownYard) {
		t.Fatalf("old name still registered: %v", err)
	}
	for relative, content := range sourceSettings {
		if got, err := os.ReadFile(filepath.Join(f.home, config.GitSettingsRelativePath, "yards", "work", relative)); err != nil || string(got) != content {
			t.Fatalf("managed setting %s = %q, %v", relative, got, err)
		}
	}
	findings, err := configsync.YardRenameSourceFindings(f.home)
	if err != nil || len(findings) != 1 || findings[0].OldPath != "hosts/owner-a/yards/vpn" || findings[0].New != "work" {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	git(t, f.source, "mv", "hosts/owner-a/yards/vpn", "hosts/owner-a/yards/work")
	git(t, f.source, "commit", "-q", "-m", "move the renamed yard")
	if findings, err := configsync.YardRenameSourceFindings(f.home); err != nil || len(findings) != 0 {
		t.Fatalf("resolved finding = %+v, %v", findings, err)
	}
}

// A profile service that cannot be applied under a name, after the commit
// point or in rollback, is a finding; the journal still finishes.
func TestRenameRecordsProfileServicesItCouldNotApply(t *testing.T) {
	broken := func(f *fixture) Engine {
		engine := f.engine()
		engine.ApplyProfiles = func(context.Context, string, []string) error { return errors.New("port 8080 is taken") }
		return engine
	}
	f := newFixture(t)
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	if err := broken(f).Apply(context.Background(), plan); err != nil {
		t.Fatalf("apply = %v", err)
	}
	assertNoJournal(t, &sourceFixture{fixture: f})
	findings, err := ProfileFindings(f.home)
	if err != nil || len(findings) != 1 || findings[0].Yard != "work" || findings[0].Profiles[0] != "github" {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if err := ResolveProfileFinding(f.home, "work", "github"); err != nil {
		t.Fatal(err)
	}
	if findings, err := ProfileFindings(f.home); err != nil || len(findings) != 0 {
		t.Fatalf("resolved findings = %+v, %v", findings, err)
	}
	// Rollback re-applies under the old name.
	g := newFixture(t)
	plan, err = Prepare(g.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	engine := g.engine()
	engine.failIO = func(point string) error {
		if point == "commit" {
			return errors.New("interrupted")
		}
		return nil
	}
	if err := engine.Apply(context.Background(), plan); err == nil {
		t.Fatal("the interruption did not stop the rename")
	}
	if _, committed, err := broken(g).Recover(context.Background(), g.home); err != nil || committed {
		t.Fatalf("Recover = %v, committed %v", err, committed)
	}
	assertNoJournal(t, &sourceFixture{fixture: g})
	if findings, err := ProfileFindings(g.home); err != nil || len(findings) != 1 || findings[0].Yard != "vpn" {
		t.Fatalf("rollback findings = %+v, %v", findings, err)
	}
}

// A network policy edited after the commit point to name both yards is a
// finding: the rename finishes and leaves the policy alone.
func TestRenameRecordsANetworkPolicyThatNamesBothYards(t *testing.T) {
	f := newFixture(t)
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	engine := f.engine()
	engine.Network = func(_ context.Context, old, renamed string) error {
		return fmt.Errorf("move: %w", &yardnetwork.RenameConflict{Old: old, Renamed: renamed})
	}
	if err := engine.Apply(context.Background(), plan); err != nil {
		t.Fatalf("apply = %v", err)
	}
	assertNoJournal(t, &sourceFixture{fixture: f})
	if f.services["github"] != "work" {
		t.Fatalf("later steps did not run: %v", f.services)
	}
	findings, err := NetworkFindings(f.home)
	if err != nil || len(findings) != 1 || findings[0].Old != "vpn" || findings[0].New != "work" ||
		findings[0].Reason != "the network policy names both yard vpn and yard work" {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if err := ResolveNetworkFindings(f.home, func(name string) bool { return name == "vpn" }); err != nil {
		t.Fatal(err)
	}
	if findings, err := NetworkFindings(f.home); err != nil || len(findings) != 1 {
		t.Fatalf("finding resolved while the policy still names vpn: %+v, %v", findings, err)
	}
	if err := ResolveNetworkFindings(f.home, func(name string) bool { return name == "work" }); err != nil {
		t.Fatal(err)
	}
	if findings, err := NetworkFindings(f.home); err != nil || len(findings) != 0 {
		t.Fatalf("resolved findings = %+v, %v", findings, err)
	}
	// Any other network failure still holds the journal for a retry.
	g := newFixture(t)
	if plan, err = Prepare(g.facts("work")); err != nil {
		t.Fatal(err)
	}
	engine = g.engine()
	engine.Network = func(context.Context, string, string) error { return errors.New("policy write conflict") }
	if err := engine.Apply(context.Background(), plan); err == nil {
		t.Fatal("a transient network failure finished the rename")
	}
	if _, pending, err := Pending(g.home); err != nil || !pending {
		t.Fatalf("journal pending = %v, %v", pending, err)
	}
}
