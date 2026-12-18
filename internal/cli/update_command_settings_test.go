package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A release transition loads command-only settings from shipped defaults. A
// differing caller value must refuse the update instead of being dropped.
func TestUpdateRefusesDifferingCommandOnlySettings(t *testing.T) {
	fixture, root, environment, runtimeRoot := newUpdateReleaseFixture(t, withCheckoutConfig())
	operatorHome := environmentValue(environment, "SUBYARD_OPERATOR_HOME")
	defaultUnits := filepath.Join(operatorHome, ".config", "systemd", "user")
	run := func(t *testing.T, overrides ...string) (int, string) {
		t.Helper()
		var stderr bytes.Buffer
		program := fixture.New(Options{RepositoryRoot: root, Program: "yard",
			Arguments:   []string{"update", "--check", "--version", "1.2.3", "--runtime-root", runtimeRoot},
			Environment: append(withoutSettings(environment, "SUBYARD_KEYS_SYSTEMD_DIR", "SUBYARD_KEYS_TOOLS_DIR", "SUBYARD_POWER_LIBEXEC_DIR"), overrides...),
			WorkingDir:  root, Stdout: &bytes.Buffer{}, Stderr: &stderr})
		return program.Run(context.Background()), stderr.String()
	}
	t.Run("differing values refuse together", func(t *testing.T) {
		units, tools := filepath.Join(root, "caller-units"), filepath.Join(root, "caller-tools")
		code, stderr := run(t, "SUBYARD_KEYS_SYSTEMD_DIR="+units, "SUBYARD_KEYS_TOOLS_DIR="+tools)
		if code == 0 {
			t.Fatalf("update accepted differing command-only settings: %s", stderr)
		}
		for _, want := range []string{
			"SUBYARD_KEYS_SYSTEMD_DIR=" + units, defaultUnits,
			"SUBYARD_KEYS_TOOLS_DIR=" + tools,
			"remove the command override",
		} {
			if !strings.Contains(stderr, want) {
				t.Fatalf("diagnostic lacks %q: %s", want, stderr)
			}
		}
	})
	t.Run("equal value passes", func(t *testing.T) {
		if code, stderr := run(t, "SUBYARD_KEYS_SYSTEMD_DIR="+defaultUnits); code != 0 {
			t.Fatalf("update refused the value it uses: code=%d %s", code, stderr)
		}
	})
}

func withoutSettings(environment []string, names ...string) []string {
	kept := make([]string, 0, len(environment))
	for _, assignment := range environment {
		name, _, _ := strings.Cut(assignment, "=")
		if !slices.Contains(names, name) {
			kept = append(kept, assignment)
		}
	}
	return kept
}
