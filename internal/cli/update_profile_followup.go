package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ownerapi"
)

// profileProbeTimeout bounds one yard's read-only profile observation.
const profileProbeTimeout = 2 * time.Minute

// installerRunInput marks a command that the installer runs. Its own later steps
// come after the release, so pending profiles are only named there.
const installerRunInput = "SUBYARD_INSTALLER_RUN"

// pendingProfile is a selected profile whose owning provision check reports
// changes for the installed release.
type pendingProfile struct {
	yard    string
	profile string
}

// offerPendingProfileProvision runs after a successful release activation or
// migration. The installed runtime observes the selected profiles of every
// local yard through its read-only owning checks. Each pending profile goes
// through the ordinary scoped provision plan with its own guards and
// verification: assumeYes passes the consent on, a terminal asks for it, and
// any other run, and every run of the installer, only names the command. It never changes the outcome of the
// completed release operation.
func (cli *CLI) offerPendingProfileProvision(ctx context.Context, execution *releaseExecution, assumeYes bool) {
	launcher := execution.launcher
	if launcher == "" {
		launcher = execution.prepared.ActiveLauncher
	}
	if launcher == "" || execution.configHome == "" || cli.profileOfferSuppressed {
		return
	}
	runtimeRoot := filepath.Dir(filepath.Dir(launcher))
	yards, err := config.YardNames(execution.configHome)
	if err != nil {
		return
	}
	// Children observe persisted settings for an explicit yard, like activation repair.
	environment := cli.freshMigrationEnvironment(cli.baseEnv, runtimeRoot)
	delete(environment, "YARD_ENGINE_PATH")
	delete(environment, "ASSUME_YES")
	delete(environment, installerRunInput)
	pending := []pendingProfile{}
	for _, yard := range yards {
		var output bytes.Buffer
		probe, cancel := context.WithTimeout(ctx, profileProbeTimeout)
		command := exec.CommandContext(probe, launcher, "-Y", yard, "profile", "list", "--json")
		command.Env = environmentList(environment, map[string]string{"SUBYARD_OPERATION_ID": newOperationID()})
		command.Stdin, command.Stdout, command.Stderr = strings.NewReader(""), &output, io.Discard
		err := command.Run()
		cancel()
		if err != nil {
			continue
		}
		var list ownerapi.ProfileList
		if json.Unmarshal(output.Bytes(), &list) != nil {
			continue
		}
		for _, entry := range list.Profiles {
			if entry.ProvisionPending() {
				pending = append(pending, pendingProfile{yard: yard, profile: entry.Name})
			}
		}
	}
	if len(pending) == 0 || ctx.Err() != nil {
		return
	}
	output := cli.options.Stdout
	interactive := cli.promptInputTerminal != nil && cli.promptInputTerminal()
	namedOnly := cli.baseEnv[installerRunInput] == "1" || !assumeYes && !interactive
	for _, item := range pending {
		manual := strings.Join(append([]string{cli.options.Program}, yardArguments(item.yard, "provision", item.profile)...), " ")
		arguments := []string{"-Y", item.yard, "provision", item.profile}
		// The check cannot tell a first provision from files that this release changed.
		state := fmt.Sprintf("Profile %s in yard %s does not match the active release", item.profile, item.yard)
		switch {
		case namedOnly || ctx.Err() != nil:
			fmt.Fprintf(output, "\n%s.\n  Provision it with: %s\n", state, manual)
			continue
		case assumeYes:
			arguments = append(arguments, "--yes")
			fmt.Fprintf(output, "\n%s; provisioning it now.\n", state)
		default:
			fmt.Fprintf(output, "\n%s.\n", state)
		}
		command := exec.Command(launcher, arguments...)
		command.Env = environmentList(environment, map[string]string{"SUBYARD_OPERATION_ID": newOperationID()})
		command.Stdin, command.Stdout, command.Stderr = cli.options.Stdin, cli.options.Stdout, cli.options.Stderr
		if childwork.RunEngine(ctx, command) != nil {
			// A failed run may leave the earlier installation in place; it only did not finish.
			fmt.Fprintf(output, "  Provisioning profile %s did not complete; the release stays active. Repeat with: %s\n", item.profile, manual)
		}
	}
}

func yardArguments(yard string, arguments ...string) []string {
	if yard == "" || yard == "default" {
		return arguments
	}
	return append([]string{"-Y", yard}, arguments...)
}
