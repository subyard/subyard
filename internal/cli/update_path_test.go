package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// The fake hop launcher records how it was started and exits as told.
const updatePathLauncher = `#!/bin/sh
printf '%s\n' "$*" >"$WALK_LOG"
printf '%s %s %s\n' "$SUBYARD_UPDATE_PATH" "${YARD_ENGINE_PATH:-unset}" "$SUBYARD_OPERATION_ID" >>"$WALK_LOG"
printf 'child update\n'
exit "${WALK_EXIT:-0}"
`

func updatePathExecution(t *testing.T, status releasetransition.PublicStatus) (*releaseExecution, string) {
	t.Helper()
	root := testkit.TempDir(t)
	launcher := filepath.Join(root, "runtime", "current", "bin", "yard")
	if err := os.MkdirAll(filepath.Dir(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, launcher, []byte(updatePathLauncher), 0o700)
	return &releaseExecution{
		yard: "default",
		prepared: releaseruntime.Prepared{
			Action: "update.activate", ActiveLauncher: launcher, TargetVersion: "0.40.1",
			UpdatePath: []string{"0.29.0", "0.40.1", "0.45.0"},
		},
		inspection: &releasetransition.Inspection{Outcome: &releasetransition.Outcome{Status: status}},
	}, root
}

func TestUpdatePathContinuesOnlyAfterAReadyHop(t *testing.T) {
	execution, root := updatePathExecution(t, releasetransition.StatusReady)
	got := execution.updatePathContinuation([]string{"--offline", "--version", "0.45.0"}, true)
	want := []string{"-Y", "default", "update", "--version", "0.45.0", "--runtime-root", filepath.Join(root, "runtime"), "--offline", "--yes"}
	if !slices.Equal(got, want) {
		t.Fatalf("continuation = %q, want %q", got, want)
	}
	if got := execution.updatePathContinuation(nil, false); slices.Contains(got, "--offline") || slices.Contains(got, "--yes") {
		t.Fatalf("online interactive continuation = %q", got)
	}
	for name, change := range map[string]func(*releaseExecution){
		"not ready": func(execution *releaseExecution) {
			execution.inspection.Outcome.Status = releasetransition.StatusMigrationRequired
		},
		"unverified":  func(execution *releaseExecution) { execution.inspection = nil },
		"direct":      func(execution *releaseExecution) { execution.prepared.UpdatePath = nil },
		"other hop":   func(execution *releaseExecution) { execution.prepared.TargetVersion = "0.45.0" },
		"rollback":    func(execution *releaseExecution) { execution.prepared.Action = "update.rollback" },
		"repair only": func(execution *releaseExecution) { execution.prepared.Action = "update.check" },
	} {
		execution, _ := updatePathExecution(t, releasetransition.StatusReady)
		change(execution)
		if got := execution.updatePathContinuation(nil, false); got != nil {
			t.Errorf("%s: continued with %q", name, got)
		}
	}
}

func TestUpdatePathContinuationRunsTheHopLauncher(t *testing.T) {
	for _, exit := range []string{"0", "3"} {
		execution, root := updatePathExecution(t, releasetransition.StatusReady)
		log := filepath.Join(root, "walk.log")
		var output bytes.Buffer
		env := map[string]string{"PATH": os.Getenv("PATH"), "WALK_LOG": log, "WALK_EXIT": exit,
			"YARD_ENGINE_PATH": "/stale/engine", "SUBYARD_OPERATION_ID": "op-parent"}
		cli := &CLI{options: Options{Program: "yard", Stdout: &output, Stderr: &output, Stdin: strings.NewReader("")}, env: env, baseEnv: env}
		arguments := execution.updatePathContinuation(nil, true)
		code := cli.continueUpdatePath(execution, arguments)
		recorded, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		wantLog := strings.Join(arguments, " ") + "\n0.29.0,0.40.1,0.45.0 unset "
		if !strings.HasPrefix(string(recorded), wantLog) || strings.Contains(string(recorded), "op-parent") {
			t.Fatalf("hop launcher saw %q, want %q", recorded, wantLog)
		}
		text := output.String()
		if !strings.Contains(text, "Continuing update path v0.29.0 -> v0.40.1 -> v0.45.0, 2 steps with the v0.40.1 launcher.") ||
			!strings.Contains(text, "child update") {
			t.Fatalf("output:\n%s", text)
		}
		if exit == "0" && code != 0 {
			t.Fatalf("successful hop returned %d:\n%s", code, text)
		}
		if exit == "3" && (code != 3 || !strings.Contains(text, "stopped after v0.40.1; next: yard update --version 0.45.0")) {
			t.Fatalf("failed hop returned %d:\n%s", code, text)
		}
	}
}
