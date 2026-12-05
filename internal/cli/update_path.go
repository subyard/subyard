package cli

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// updatePathContinuation is the yard update the activated hop's own launcher
// runs next, or nil when this update completed no hop of a longer path.
func (execution *releaseExecution) updatePathContinuation(arguments []string, assumeYes bool) []string {
	path := execution.prepared.UpdatePath
	if len(path) < 3 || execution.prepared.Action != "update.activate" || execution.prepared.TargetVersion != path[1] ||
		execution.inspection == nil || execution.inspection.Outcome == nil ||
		execution.inspection.Outcome.Status != releasetransition.StatusReady {
		return nil
	}
	launcher := execution.prepared.ActiveLauncher
	continuation := []string{"-Y", execution.yard, "update", "--version", path[len(path)-1],
		"--runtime-root", filepath.Dir(filepath.Dir(filepath.Dir(launcher)))}
	if slices.Contains(arguments, "--offline") {
		continuation = append(continuation, "--offline")
	}
	if assumeYes {
		continuation = append(continuation, "--yes")
	}
	return continuation
}

// continueUpdatePath runs the next hop with the activated release's launcher:
// that release selects the rest of the path from the target's table. The
// walk keeps no state of its own; a rerun recomputes it from the active release.
func (cli *CLI) continueUpdatePath(execution *releaseExecution, arguments []string) int {
	path := execution.prepared.UpdatePath
	launcher := execution.prepared.ActiveLauncher
	fmt.Fprintf(cli.options.Stdout, "\nContinuing update path %s with the v%s launcher.\n",
		releasetransition.RenderUpdatePath(path), path[1])
	environment := cli.freshMigrationEnvironment(cli.baseEnv, filepath.Dir(filepath.Dir(launcher)))
	delete(environment, "YARD_ENGINE_PATH")
	delete(environment, "SUBYARD_OPERATION_ID")
	// Not bound to the parent's context: a terminal interrupt reaches the
	// child update, which owns its interruption recovery.
	command := exec.Command(launcher, arguments...)
	command.Env = environmentList(environment, map[string]string{
		releaseruntime.UpdatePathInput: strings.Join(path, ","),
		"SUBYARD_OPERATION_ID":         newOperationID(),
	})
	command.Stdin, command.Stdout, command.Stderr = cli.options.Stdin, cli.options.Stdout, cli.options.Stderr
	err := command.Run()
	if err == nil {
		return 0
	}
	retry := "yard update --version " + path[len(path)-1]
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		cli.errorf("update path %s stopped after v%s; next: %s", releasetransition.RenderUpdatePath(path), path[1], retry)
		if code := exit.ExitCode(); code > 0 {
			return code
		}
		return 1
	}
	cli.errorf("start the v%s launcher to continue update path %s: %v; next: %s",
		path[1], releasetransition.RenderUpdatePath(path), err, retry)
	return 1
}
