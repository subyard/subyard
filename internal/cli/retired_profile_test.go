package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// A yard that still selects a profile this release removed keeps working: every
// command runs with the shipped declaration and the remaining profiles.
func TestCommandsWithAShippedRemovedProfileSelected(t *testing.T) {
	components, err := profile.LoadRetired("../..")
	if err != nil {
		t.Fatal(err)
	}
	var selected []string
	for _, component := range components {
		if component.Kind == "profile" {
			selected = append(selected, component.ID)
		}
	}
	if len(selected) == 0 {
		t.Fatal("no removed profile is declared")
	}
	fixture := newFixture(t, withCheckoutConfig())
	settings := filepath.Join(fixture.ConfigHome, "config.env")
	original := "CODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES='" + strings.Join(selected, " ") + "'\n"
	fixture.Write(settings, original, 0o600)
	run := func(options Options, arguments ...string) (int, string) {
		t.Helper()
		var output bytes.Buffer
		options.Arguments, options.Stdout, options.Stderr = arguments, &output, &output
		return fixture.New(options).Run(t.Context()), output.String()
	}
	platform := newInitPlatformFixture()
	for _, want := range []string{"[apply] init.stage.project:", "Everything is already set up"} {
		code, output := run(Options{InitPlatform: platform}, "init", "--yes")
		if code != 0 || !strings.Contains(output, want) || strings.Count(output, "profile no longer exists; run yard -Y default profile disable") != 1 {
			t.Fatalf("init code=%d want %q:\n%s", code, want, output)
		}
	}
	for _, arguments := range [][]string{{"profile", "list"}, {"config", "validate"}, {"config", "apply", "--all-local", "--yes"}, {"config", "status", "--all-local"}, {"config", "show", "ENVIRONMENT_PROFILES"}, {"provision", "--yes"}} {
		if code, output := run(Options{Incus: lifecycleIncus()}, arguments...); code != 0 {
			t.Fatalf("%v code=%d:\n%s", arguments, code, output)
		}
	}
	for _, id := range selected {
		for _, arguments := range [][]string{{"provision", id, "--yes"}, {"profile", "enable", id, "--yes"}} {
			if code, output := run(Options{Incus: lifecycleIncus()}, arguments...); code == 0 || !strings.Contains(output, id) {
				t.Fatalf("%v code=%d:\n%s", arguments, code, output)
			} else {
				t.Logf("%v: %s", arguments, output)
			}
		}
	}

	installation, err := json.Marshal(uninstall.Installation{Schema: 1, OperatorUID: uint32(os.Getuid()), DataHome: fixture.DataHome,
		ConfigHome: fixture.ConfigHome, RuntimeRoot: filepath.Join(fixture.Home, "runtime"), CacheRoot: filepath.Join(fixture.Home, "cache")})
	if err != nil {
		t.Fatal(err)
	}
	fixture.Write(filepath.Join(fixture.DataHome, uninstall.ManifestName), string(installation), 0o600)
	reached := errors.New("the uninstall reached its owned services")
	if code, output := run(Options{Incus: lifecycleIncus(), NetworkPolicy: allowTestNetworkPolicy(), Prompt: &testkit.Prompt{Answers: []bool{false}},
		ObserveCoreProducers: func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error) {
			return nil, reached
		}}, "teardown", "--full"); code == 0 || !strings.Contains(output, reached.Error()) {
		t.Fatalf("full uninstall code=%d:\n%s", code, output)
	}
	if content, err := os.ReadFile(settings); err != nil || string(content) != original {
		t.Fatalf("a command rewrote the selection: %s %v", content, err)
	}

	for _, id := range selected {
		if code, output := run(Options{Incus: lifecycleIncus()}, "profile", "disable", id, "--yes"); code != 0 {
			t.Fatalf("disable code=%d:\n%s", code, output)
		}
	}
	loaded, err := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard}).loadContext("default")
	if err != nil || len(loaded.EnvironmentProfiles.Requested) != 0 {
		t.Fatalf("still selected: %v %v", loaded.EnvironmentProfiles.Requested, err)
	}
}
