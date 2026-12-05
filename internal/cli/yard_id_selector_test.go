package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
)

// Credential calls address a yard assigned by stable ID with -Y ID; the
// command runs for that yard by name.
func TestYardSelectorOfTheIDFormSelectsTheYardWithThatID(t *testing.T) {
	const id = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	fixture := newFixture(t, withCheckoutConfig())
	writeConfigCommandFile(t, filepath.Join(fixture.ConfigHome, "yards", "named", "config.env"), "SSH_PORT=2300\n")
	_, absent, err := config.ReadYardIdentity(fixture.ConfigHome, "named")
	if err == nil {
		err = config.WriteYardIdentity(fixture.ConfigHome, "named", id, absent)
	}
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: fixture.Root, Program: "yard", Arguments: []string{"-Y", id, "config", "show", "YARD_INSTANCE_NAME"},
		Environment: fixture.Environment, WorkingDir: fixture.Root, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 || !strings.Contains(stdout.String(), "effective: yard-named") {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}
