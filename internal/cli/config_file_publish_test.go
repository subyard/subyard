package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/application/cleanup"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestCleanupJournalDirectoryFinishesNarrowAndBroad(t *testing.T) {
	root := testkit.TempDir(t)
	parent := filepath.Join(root, "cleanup", "yard")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "journal.json")
	journal := &cleanup.Journal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "recreate"}
	if err := cleanup.SaveJournal(path, journal); err != nil {
		t.Fatalf("narrow owned journal directory: %v", err)
	}
	if info, err := os.Stat(parent); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("narrow journal directory not finished: %v %v", info, err)
	}
	if err := os.Chmod(parent, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := cleanup.SaveJournal(path, journal); err != nil {
		t.Fatalf("broad owned journal directory: %v", err)
	}
	if info, err := os.Stat(parent); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("broad journal directory not narrowed: %v %v", info, err)
	}
}

func TestCleanupJournalFinishesOuterDirectoryWithoutSearchPermission(t *testing.T) {
	root := testkit.TempDir(t)
	outer := filepath.Join(root, "cleanup")
	parent := filepath.Join(outer, "yard")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outer, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outer, 0o700) })
	path := filepath.Join(parent, "journal.json")
	journal := &cleanup.Journal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "recreate"}
	if err := cleanup.SaveJournal(path, journal); err != nil {
		t.Fatalf("outer journal directory without search permission: %v", err)
	}
	for _, directory := range []string{outer, parent} {
		if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("journal directory %s not finished: %v %v", directory, info, err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupJournalNarrowsBroadOuterBeforeFinishingInner(t *testing.T) {
	root := testkit.TempDir(t)
	outer := filepath.Join(root, "cleanup")
	parent := filepath.Join(outer, "yard")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if err := os.Chmod(outer, 0o750); err != nil {
		t.Fatal(err)
	}
	journal := &cleanup.Journal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "recreate"}
	if err := cleanup.SaveJournal(filepath.Join(parent, "journal.json"), journal); err != nil {
		t.Fatalf("broad outer journal directory: %v", err)
	}
	for directory, want := range map[string]os.FileMode{outer: 0o700, parent: 0o700} {
		if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != want {
			t.Fatalf("journal directory %s changed: %v %v", directory, info, err)
		}
	}
}

func TestCleanupJournalKeepsAncestorRefusalText(t *testing.T) {
	dataHome := filepath.Join(testkit.TempDir(t), "data")
	testkit.WriteFile(t, dataHome, nil, 0o600)
	journal := &cleanup.Journal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "recreate"}
	err := cleanup.SaveJournal(filepath.Join(dataHome, "cleanup", "yard", "journal.json"), journal)
	if want := "lstat " + filepath.Join(dataHome, "cleanup", "yard") + ": not a directory"; err == nil || err.Error() != want {
		t.Fatalf("regular data home: %v, want %q", err, want)
	}
}
