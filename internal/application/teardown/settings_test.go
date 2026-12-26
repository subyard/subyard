package teardown

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

func TestTeardownResetConfigPreservesNeighborsAndRegistrationOnConfigFailure(t *testing.T) {
	service, _ := newTestService(t)
	loaded := testYard(t, service, "default")
	path := writeRegistration(t, loaded)
	root := loaded.Context.Paths.ConfigHome
	neighbor := filepath.Join(root, "yards", "neighbor", "config.env")
	if err := os.MkdirAll(filepath.Dir(neighbor), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, neighbor, []byte("SSH_PORT=4444\n"), 0600)
	for _, relative := range []string{"host-id", "config.env", "credentials/sentinel", "overrides/shared/sentinel"} {
		p := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, p, []byte(""), 0600)
	}
	override := filepath.Join(filepath.Dir(path), "overrides", "sentinel")
	if err := os.MkdirAll(filepath.Dir(override), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, override, []byte("before"), 0600)
	execution := &Execution{RevokeAgent: true, ResetConfig: true}
	if err := service.Observe(context.Background(), loaded, execution); err != nil {
		t.Fatal(err)
	}
	// Cancellation interrupts local removal while retaining the registration/fallback.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := execution.resetSettings(cancelled, loaded.Context); err == nil {
		t.Fatal("cancelled removal succeeded")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("registration removed before override cleanup succeeded")
	}
	reset, err := config.YardFallbackReset(root, "default")
	if err != nil || reset {
		t.Fatalf("marker published before override cleanup: %v", err)
	}
	if err := execution.resetSettings(context.Background(), loaded.Context); err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{"yards/neighbor/config.env", "host-id", "config.env", "credentials/sentinel", "overrides/shared/sentinel"} {
		if _, err := os.Stat(filepath.Join(root, relative)); err != nil {
			t.Fatalf("protected %s removed: %v", relative, err)
		}
	}
}

func TestTeardownConfigArtifactRemovalKeepsTypedStaleOutcome(t *testing.T) {
	service, _ := newTestService(t)
	path := writeRegistration(t, testYard(t, service, "default"))
	binding, err := uninstall.ArtifactBinding(path)
	if err != nil {
		t.Fatal(err)
	}
	payload := []ports.TeardownArtifactBinding{{Path: path, Binding: binding}}
	// A size change is observable within one coarse filesystem timestamp tick.
	testkit.WriteFile(t, path, []byte("SSH_PORT=44444\n"), 0600)
	if err := removeSettings(context.Background(), payload, path); err != domain.ErrPlanStale {
		t.Fatalf("changed settings removal outcome changed: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("changed settings were removed", err)
	}
	binding, err = uninstall.ArtifactBinding(path)
	if err != nil {
		t.Fatal(err)
	}
	payload = []ports.TeardownArtifactBinding{{Path: path, Binding: binding}}
	if err := removeSettings(context.Background(), payload, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("approved settings remain", err)
	}
}

func writeRegistration(t *testing.T, loaded config.Loaded) string {
	t.Helper()
	path := filepath.Join(loaded.Context.Paths.ConfigHome, "yards", loaded.Context.YardName, "config.env")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte("SSH_PORT=3333\n"), 0o600)
	return path
}
