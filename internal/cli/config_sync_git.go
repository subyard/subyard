package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
)

func (cli *CLI) runConfigSyncStatus(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) int {
	offline := false
	for _, argument := range arguments {
		switch argument {
		case "--offline":
			offline = true
		default:
			cli.errorf("config sync status: unknown option %q", argument)
			return 2
		}
	}
	syncStatus, statusErr := configsync.ReadStatus(
		loaded.Context.Paths.ConfigHome, cli.baseEnv,
	)
	if statusErr != nil {
		cli.errorf("config sync status: %v", statusErr)
		return 1
	}
	record, exists, recordErr := configsync.ReadSourceRecord(
		loaded.Context.Paths.ConfigHome,
	)
	fmt.Fprintln(cli.options.Stdout, "Versioned configuration sync status")
	fmt.Fprintln(cli.options.Stdout, "  automation: manual")
	fmt.Fprintf(cli.options.Stdout, "  owner-host: %s\n", syncStatus.HostID)
	if syncStatus.HostIDPending {
		fmt.Fprintln(cli.options.Stdout, "  owner-host-state: pending initialization")
	}
	if recordErr != nil {
		fmt.Fprintln(cli.options.Stdout, "  versioned: unknown")
		fmt.Fprintf(cli.options.Stdout, "  registration: broken (%s)\n",
			settings.BoundedGitText(recordErr.Error()))
		fmt.Fprintf(cli.options.Stdout, "  next: repair %s\n",
			configsync.SourceRecordPath(loaded.Context.Paths.ConfigHome))
		return 1
	}
	if !exists {
		fmt.Fprintln(cli.options.Stdout, "  versioned: no")
		fmt.Fprintln(cli.options.Stdout, "  registration: not configured")
		fmt.Fprintf(cli.options.Stdout, "  next: %s config sync connect <git-url>\n",
			cli.options.Program)
		return 1
	}
	fmt.Fprintln(cli.options.Stdout, "  versioned: yes")
	fmt.Fprintln(cli.options.Stdout, "  registration: configured")
	fmt.Fprintf(cli.options.Stdout, "  checkout: %s\n", record.Checkout)

	gitState := cli.settingsService().InspectGit(ctx, record.Checkout)
	settings.VerifyGitRegistration(record, &gitState)
	if !offline {
		cli.settingsService().RefreshGitStatus(ctx, &gitState)
	}
	writeConfigGitState(cli.options.Stdout, gitState)
	if names, err := cli.settingsService().SetAsideNames(ctx, record.Checkout); err == nil && len(names) != 0 {
		fmt.Fprintf(cli.options.Stdout, "  set-aside: %s\n", strings.Join(names, ", "))
	}

	recovery := "none"
	if syncStatus.RecoveryRequired {
		recovery = "required"
	}
	fmt.Fprintf(cli.options.Stdout, "  recovery: %s\n", recovery)
	if renames, err := configsync.PendingYardSourceRenames(loaded.Context.Paths.ConfigHome); err == nil {
		for _, rename := range renames {
			fmt.Fprintf(cli.options.Stdout, "  pending-yard-rename: %s -> %s; next: %s -Y %s rename %s\n",
				rename.Old, rename.New, cli.options.Program, rename.Old, rename.New)
		}
	}
	applied := "none"
	if syncStatus.ManifestPresent {
		applied = syncStatus.SourceCommit
	}
	fmt.Fprintf(cli.options.Stdout, "  applied-commit: %s\n", applied)
	fmt.Fprintf(cli.options.Stdout, "  generation: %d\n", syncStatus.Generation)

	liveState := "blocked"
	var plan configsync.Plan
	var planErr error
	if !syncStatus.RecoveryRequired && gitState.Problem == nil &&
		gitState.Conflicts == 0 && gitState.Worktree == "clean" {
		plan, planErr = configsync.BuildPlan(configsync.Options{
			SourceRoot:     record.Checkout,
			ConfigHome:     loaded.Context.Paths.ConfigHome,
			RepositoryRoot: cli.options.RepositoryRoot,
			OperatorHome:   loaded.Context.Paths.OperatorHome,
			Environment:    cli.baseEnv,
			FileSettings:   config.SyncableFileMappings(loaded),
			YardInUse:      cli.settingsService().YardInUse(loaded),
		})
		if planErr == nil {
			if plan.NeedsApply() {
				liveState = "changes-required"
			} else {
				liveState = "converged"
			}
		}
	}
	fmt.Fprintf(cli.options.Stdout, "  live: %s\n", liveState)
	if planErr != nil {
		fmt.Fprintf(cli.options.Stdout, "  live-detail: %s\n",
			settings.RedactGitDiagnostic(planErr.Error(), gitState))
	}
	writeConfigSyncStatusNext(cli.options.Stdout, cli.options.Program, gitState, liveState)

	healthy := !syncStatus.RecoveryRequired && gitState.Problem == nil &&
		gitState.Worktree == "clean" && gitState.Relation == "up-to-date" &&
		liveState == "converged"
	if healthy {
		return 0
	}
	return 1
}

func (cli *CLI) runPendingConfigSyncStatus(
	ctx context.Context,
	configHome string,
	arguments []string,
) int {
	offline := false
	for _, argument := range arguments {
		switch argument {
		case "--offline":
			offline = true
		default:
			cli.errorf("config sync status: unknown option %q", argument)
			return 2
		}
	}
	status, err := configsync.ReadStatus(configHome, cli.baseEnv)
	if err != nil {
		cli.errorf("config sync status: %v", err)
		return 1
	}
	fmt.Fprintln(cli.options.Stdout, "Versioned configuration sync status")
	fmt.Fprintln(cli.options.Stdout, "  automation: manual")
	fmt.Fprintf(cli.options.Stdout, "  owner-host: %s\n", status.HostID)
	record, exists, err := configsync.ReadSourceRecord(configHome)
	if err != nil {
		fmt.Fprintln(cli.options.Stdout, "  versioned: unknown")
		fmt.Fprintf(cli.options.Stdout, "  registration: broken (%s)\n",
			settings.BoundedGitText(err.Error()))
	} else if !exists {
		fmt.Fprintln(cli.options.Stdout, "  versioned: no")
		fmt.Fprintln(cli.options.Stdout, "  registration: not configured")
	} else {
		fmt.Fprintln(cli.options.Stdout, "  versioned: yes")
		fmt.Fprintln(cli.options.Stdout, "  registration: configured")
		fmt.Fprintf(cli.options.Stdout, "  checkout: %s\n", record.Checkout)
		state := cli.settingsService().InspectGit(ctx, record.Checkout)
		settings.VerifyGitRegistration(record, &state)
		if !offline {
			cli.settingsService().RefreshGitStatus(ctx, &state)
		}
		writeConfigGitState(cli.options.Stdout, state)
	}
	fmt.Fprintln(cli.options.Stdout, "  recovery: required")
	fmt.Fprintf(cli.options.Stdout, "  applied-commit: %s\n",
		emptyConfigGitValue(status.SourceCommit))
	fmt.Fprintf(cli.options.Stdout, "  generation: %d\n", status.Generation)
	fmt.Fprintln(cli.options.Stdout, "  live: blocked")
	fmt.Fprintf(cli.options.Stdout,
		"  next: %s config sync\n", cli.options.Program)
	return 1
}

func writeConfigGitState(output io.Writer, state settings.GitState) {
	remote := state.RemoteURL
	if remote == "" {
		remote = "not configured"
	}
	fmt.Fprintf(output, "  remote: %s\n", remote)
	fmt.Fprintf(output, "  branch: %s\n", emptyConfigGitValue(state.Branch))
	fmt.Fprintf(output, "  upstream: %s\n", emptyConfigGitValue(state.Upstream))
	fmt.Fprintf(output, "  head: %s\n", emptyConfigGitValue(state.Head))
	fmt.Fprintf(output, "  fetch: %s\n", state.FetchState)
	fmt.Fprintf(output, "  last-fetch: %s\n", emptyConfigGitValue(state.LastFetch))
	fmt.Fprintf(output, "  fetched-upstream: %s\n",
		emptyConfigGitValue(state.UpstreamCommit))
	fmt.Fprintf(output, "  worktree: %s (staged=%d unstaged=%d untracked=%d conflicts=%d)\n",
		state.Worktree, state.Staged, state.Unstaged, state.Untracked, state.Conflicts)
	relation := state.Relation
	switch state.Relation {
	case "ahead":
		relation = fmt.Sprintf("ahead %d", state.Ahead)
	case "behind":
		relation = fmt.Sprintf("behind %d", state.Behind)
	case "diverged":
		relation = fmt.Sprintf("diverged %d/%d", state.Ahead, state.Behind)
	}
	fmt.Fprintf(output, "  relation: %s\n", relation)
	if state.Problem != nil {
		fmt.Fprintf(output, "  git-detail: %s\n",
			settings.RedactGitDiagnostic(state.Problem.Error(), state))
	}
}

func writeConfigSyncStatusNext(
	output io.Writer,
	program string,
	state settings.GitState,
	live string,
) {
	switch {
	case state.Conflicts != 0:
		fmt.Fprintln(output,
			"  next: resolve the Git conflict in the checkout, commit it, then rerun status")
	case state.Worktree == "dirty":
		fmt.Fprintf(output,
			"  next: review the checkout with git -C %q status --short\n", state.Checkout)
	case state.Branch == "detached":
		fmt.Fprintln(output,
			"  next: attach the checkout to the intended branch; Subyard will not choose one")
	case state.Upstream == "not configured":
		fmt.Fprintln(output,
			"  next: configure the exact upstream with git push -u")
	case state.Relation == "behind":
		fmt.Fprintf(output, "  next: %s config sync pull --apply\n", program)
	case state.Relation == "ahead":
		fmt.Fprintf(output, "  next: %s config sync push\n", program)
	case state.Relation == "diverged":
		fmt.Fprintf(output, "  next: reconcile the diverged branch with Git, or keep the local state under a name and take the shared version with "+
			"%s config sync pull --set-aside; Subyard will not merge, rebase or force\n", program)
	case live == "changes-required":
		fmt.Fprintf(output, "  next: %s config sync --apply\n", program)
	case state.Problem != nil:
		fmt.Fprintln(output, "  next: repair Git authentication or checkout configuration")
	default:
		fmt.Fprintln(output, "  next: none")
	}
}

func emptyConfigGitValue(value string) string {
	if strings.TrimSpace(value) == "" {
		return "unknown"
	}
	return value
}
