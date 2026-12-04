package yardrename

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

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

func assertNoJournal(t *testing.T, home string) {
	t.Helper()
	if _, pending, err := Pending(home); err != nil || pending {
		t.Fatalf("journal remains: pending=%v err=%v", pending, err)
	}
}

// I1: once Prepare passes, nothing after the commit point refuses. An
// out-of-band edit of the registration, made before planning or while a
// rename is interrupted at any step, ends with Prepare refusing or Recover
// removing the journal.
func TestRenameConvergesAcrossInterruptionsAndAnOutOfBandEdit(t *testing.T) {
	edit := func(t *testing.T, f *fixture) {
		for _, yard := range []string{"vpn", "work"} {
			path := filepath.Join(f.home, "yards", yard, "config.env")
			if content, err := os.ReadFile(path); err == nil {
				if err := os.WriteFile(path, append(content, "# operator edit\n"...), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	f := newFixture(t)
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	engine := f.engine()
	count, seen := failAt(-1)
	engine.failIO = count
	if err := engine.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	t.Run("before planning", func(t *testing.T) {
		f := newFixture(t)
		edit(t, f)
		plan, err := Prepare(f.facts("work"))
		if err != nil {
			return // Prepare refused.
		}
		if err := f.engine().Apply(context.Background(), plan); err != nil && !errors.Is(err, domain.ErrPlanStale) {
			t.Fatalf("apply after a passed Prepare: %v", err)
		}
		assertNoJournal(t, f.home)
	})
	for step := 1; step <= len(*seen); step++ {
		t.Run(fmt.Sprintf("after step %d", step), func(t *testing.T) {
			f := newFixture(t)
			plan, err := Prepare(f.facts("work"))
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
			assertNoJournal(t, f.home)
		})
	}
}

// A profile service that cannot be applied, or a network policy edited to
// name both yards, does not hold the journal: the rename finishes and warns
// with the repair. Any other network failure keeps the journal for a retry.
func TestRenameWarnsAndFinishesWhenAProfileOrThePolicyCannotFollow(t *testing.T) {
	f := newFixture(t)
	plan, err := Prepare(f.facts("work"))
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	engine := f.engine()
	engine.Warn = func(message string) { warnings = append(warnings, message) }
	engine.ApplyProfiles = func(context.Context, string, []string) error { return errors.New("port 8080 is taken") }
	engine.Network = func(_ context.Context, old, renamed string) error {
		return fmt.Errorf("move: %w", &yardnetwork.RenameConflict{Old: old, Renamed: renamed})
	}
	if err := engine.Apply(context.Background(), plan); err != nil {
		t.Fatalf("apply = %v", err)
	}
	assertNoJournal(t, f.home)
	got := strings.Join(warnings, "\n")
	for _, want := range []string{"network policy was left unchanged", "yard network unlink", "profile github service was not applied under yard work: port 8080 is taken", "yard -Y work profile enable github"} {
		if !strings.Contains(got, want) {
			t.Fatalf("warnings %q lack %q", got, want)
		}
	}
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
