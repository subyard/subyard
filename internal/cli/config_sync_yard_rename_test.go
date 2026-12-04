package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A yard defined only by the Git source keeps its state when the operator
// renames its directory in the source: config sync moves the synced settings,
// keeps the yard registered under its old name and names yard rename, not an
// init of the new name, as the next action.
func TestConfigSyncKeepsASourceRenamedYardPendingAndNamesTheRename(t *testing.T) {
	author := newConfigGitAuthoringFixture(t)
	write := func(path string, content []byte, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, content, mode)
	}
	checkout := filepath.Join(author.home, ".local", "share", "subyard-config")
	// The default yard moves off the default SSH port, which yard old takes.
	write(filepath.Join(author.configHome, "yards", "default", "config.env"), []byte("SSH_PORT=2299\n"), 0o600)
	write(filepath.Join(checkout, "hosts", "owner-a", "yards", "old", "config.env"), []byte("DEV_SUDO=no\n"), 0o600)
	commitConfigSource(t, checkout, "Add yard old")
	author.run(0, "config", "sync", "--yes")
	// Project state makes the old yard authoritative without a local registration.
	write(filepath.Join(author.configHome, "yards", "old", "projects", "state"), []byte("kept\n"), 0o600)
	if _, err := os.Lstat(filepath.Join(author.configHome, "yards", "old", "config.env")); err == nil {
		t.Fatal("the fixture gave yard old a local registration")
	}

	runConfigSyncGit(t, checkout, "mv", "hosts/owner-a/yards/old", "hosts/owner-a/yards/new")
	commitConfigSource(t, checkout, "Rename yard old")
	author.run(0, "config", "sync", "--yes")
	output := author.stdout.String()
	if !strings.Contains(output, "\n  yard rename: yard -Y old rename new (the source renamed the yard's settings)\n") ||
		strings.Contains(output, "-Y new init") {
		t.Fatalf("config sync next actions:\n%s", output)
	}
	for path, want := range map[string]bool{
		filepath.Join(author.configHome, "yards", "old", "config.env"):                                 true,
		filepath.Join(author.configHome, "yards", "new"):                                               false,
		filepath.Join(author.configHome, config.GitSettingsRelativePath, "yards", "new", "config.env"): true,
		filepath.Join(author.configHome, config.GitSettingsRelativePath, "yards", "old", "config.env"): false,
	} {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", path, err == nil, want)
		}
	}

	// The pending rename is read from what the sync kept, so a later sync and
	// the status still name it.
	author.run(0, "config", "sync", "--yes")
	if !strings.Contains(author.stdout.String(), "\n  yard rename: yard -Y old rename new (the source renamed the yard's settings)\n") {
		t.Fatalf("repeated config sync next actions:\n%s", author.stdout.String())
	}
	// Status exits 1 while the checkout is ahead of its upstream.
	author.run(1, "config", "sync", "status", "--offline")
	if !strings.Contains(author.stdout.String(), "  pending-yard-rename: old -> new; next: yard -Y old rename new\n") {
		t.Fatalf("config sync status:\n%s", author.stdout.String())
	}

	// Without a single added definition the source deletes the yard, which
	// its state still refuses.
	runConfigSyncGit(t, checkout, "rm", "-q", "-r", "hosts/owner-a/yards/new")
	commitConfigSource(t, checkout, "Remove yard new")
	write(filepath.Join(author.configHome, "yards", "new", "projects", "state"), []byte("kept\n"), 0o600)
	author.run(1, "config", "sync", "--yes")
	if !strings.Contains(author.stderr.String(), "cannot delete yard new definition while authoritative state exists") {
		t.Fatalf("deletion refusal = %s", author.stderr.String())
	}
}
