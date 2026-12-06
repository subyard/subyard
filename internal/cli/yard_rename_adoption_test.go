package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/testkit"
)

// Adoption of an owner yard rename rewrites a local alias registration and
// leaves an alias from the Git settings source as the source has it, with a
// notice naming the edit: Subyard never writes that source, and the next
// config sync would restore the old name.
func TestYardRenameAdoptionMovesLocalAliasesAndReportsGitSourceAliases(t *testing.T) {
	fixture := newFixture(t, withYards("local"))
	home := fixture.ConfigHome
	local := filepath.Join(home, "yards", "local", "config.env")
	testkit.WriteFile(t, local, []byte("ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner.example\nOWNER_YARD_NAME=vpn\n"), 0o640)
	synced := filepath.Join(home, config.GitSettingsRelativePath, "yards", "synced", "config.env")
	if err := os.MkdirAll(filepath.Dir(synced), 0o700); err != nil {
		t.Fatal(err)
	}
	syncedContent := []byte("ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner.example\nOWNER_YARD_NAME=vpn\n")
	testkit.WriteFile(t, synced, syncedContent, 0o600)
	program := fixture.New(Options{})
	loaded, err := program.loadContext("local")
	if err != nil {
		t.Fatal(err)
	}
	aliases := program.aliasRegistrations(context.Background(), loaded)
	if yards, err := aliases.Yards("dev@owner.example"); err != nil || !slices.Equal(yards, []string{"vpn", "vpn"}) {
		t.Fatalf("alias yards = %v, %v", yards, err)
	}
	for range 2 {
		notices, err := aliases.Move("dev@owner.example", "vpn", "work")
		if err != nil {
			t.Fatal(err)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "alias synced addresses yard vpn") ||
			!strings.Contains(notices[0], "set OWNER_YARD_NAME=work in .sync/settings/yards/synced/config.env in the Git settings source") {
			t.Fatalf("notices = %q", notices)
		}
	}
	if content, err := os.ReadFile(local); err != nil || !strings.Contains(string(content), "OWNER_YARD_NAME='work'\n") {
		t.Fatalf("local alias = %q, %v", content, err)
	}
	if info, err := os.Stat(local); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("local alias mode changed: %v, %v", info, err)
	}
	if content, err := os.ReadFile(synced); err != nil || string(content) != string(syncedContent) {
		t.Fatalf("Git source alias was written: %q, %v", content, err)
	}
}
