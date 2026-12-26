package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
)

type preparedConfigSyncPull struct {
	checkout          string
	expectedHead      string
	expectedRemote    string
	remote            string
	remoteURL         string
	preview           configsync.Plan
	options           configsync.Options
	candidate         *configGitCandidate
	fastForward       bool
	state             configGitState
	hostID            string
	setAside          string // the name of the stored local state, if there is any
	repairPermissions bool
}

func (cli *CLI) prepareConfigSyncPull(
	ctx context.Context,
	loaded config.Loaded,
	setAside bool,
) (*preparedConfigSyncPull, error) {
	record, exists, err := configsync.ReadSourceRecord(
		loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf(
			"no source is registered; run %s config sync connect <git-url>",
			cli.options.Program,
		)
	}
	state := cli.inspectConfigGit(ctx, record.Checkout)
	// Without an upstream there is no origin to verify; that refusal follows.
	if !setAside || state.RemoteName != "" {
		verifyConfigGitRegistration(record, &state)
	}
	if state.Problem != nil {
		return nil, state.Problem
	}
	status, err := configsync.ReadStatus(loaded.Context.Paths.ConfigHome, cli.baseEnv)
	if err != nil {
		return nil, err
	}
	// With --set-aside every independent refusal is reported together.
	var refusals []error
	if setAside {
		refusals = cli.configSetAsideRefusals(ctx, state)
		if status.RecoveryRequired {
			refusals = append(refusals, configsync.ErrRecoveryPending)
		}
	}
	var branch error
	if state.Branch == "detached" || state.Branch == "" {
		branch = errors.New("registered checkout has detached HEAD")
	} else if state.Upstream == "" || state.Upstream == "not configured" {
		branch = errors.New(
			"current branch has no upstream; configure one with git push -u",
		)
	}
	if branch != nil {
		return nil, domain.CollectRefusals(append(refusals, branch)...)
	}
	if state.Worktree != "clean" && !setAside {
		return nil, configCheckoutDirty(state)
	}
	candidate, err := cli.prepareConfigGitCandidate(ctx, record.Checkout, state)
	if err != nil {
		return nil, domain.CollectRefusals(append(refusals, err)...)
	}
	setAside = setAside && (state.Worktree != "clean" || candidate.ahead != 0)
	if setAside {
		refusals = append(refusals, cli.configIgnoredRefusal(ctx, record.Checkout, status.HostID, candidate))
	} else if candidate.ahead != 0 && candidate.behind != 0 {
		candidate.cleanup()
		return nil, configCheckoutDiverged("branch has diverged from upstream; Subyard will not merge or rebase it")
	}
	options := configsync.Options{
		SourceRoot:     record.Checkout,
		ConfigHome:     loaded.Context.Paths.ConfigHome,
		RepositoryRoot: cli.options.RepositoryRoot,
		OperatorHome:   loaded.Context.Paths.OperatorHome,
		Environment:    cli.baseEnv,
		FileSettings:   config.SyncableFileMappings(loaded),
		YardInUse:      cli.configSyncYardInUse(loaded),
	}
	prepared := &preparedConfigSyncPull{
		checkout: record.Checkout, expectedHead: state.Head,
		expectedRemote: candidate.remoteCommit, remote: state.RemoteName,
		remoteURL: state.RemoteRaw, options: options, candidate: candidate,
		fastForward: candidate.behind > 0 && !setAside,
		state:       state, hostID: status.HostID,
	}
	if setAside {
		if prepared.setAside, err = cli.freeConfigSetAsideName(ctx, record.Checkout); err != nil {
			prepared.cleanup()
			return nil, err
		}
	}
	if prepared.fastForward || setAside {
		if err := cli.checkoutConfigUpstream(ctx, candidate); err != nil {
			prepared.cleanup()
			return nil, err
		}
	}
	if err := hardenConfigCandidate(candidate.checkout); err != nil {
		prepared.cleanup()
		return nil, fmt.Errorf("protect upstream candidate: %w", err)
	}
	candidateOptions := options
	candidateOptions.SourceRoot = candidate.checkout
	candidateOptions.SourceIdentityRoot = record.Checkout
	prepared.preview, err = configsync.BuildPlan(candidateOptions)
	if err != nil && !slices.Contains(refusals, configsync.ErrRecoveryPending) {
		refusals = append(refusals, fmt.Errorf("validate upstream candidate: %w", err))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		prepared.cleanup()
		return nil, err
	}
	prepared.repairPermissions, err = clonedConfigSourcePermissions(record.Checkout, false)
	if err != nil {
		prepared.cleanup()
		return nil, fmt.Errorf("inspect checkout permissions: %w", err)
	}
	return prepared, nil
}

func (prepared *preparedConfigSyncPull) cleanup() {
	if prepared == nil || prepared.candidate == nil {
		return
	}
	prepared.candidate.cleanup()
	prepared.candidate = nil
}

// applyConfigSyncPull moves the registered checkout to the approved upstream
// and applies its settings.
func (cli *CLI) applyConfigSyncPull(ctx context.Context, prepared *preparedConfigSyncPull) (configsync.Plan, error) {
	head, err := cli.configGitOutput(
		ctx, prepared.checkout, "rev-parse", "--verify", "HEAD",
	)
	if err != nil || strings.TrimSpace(head) != prepared.expectedHead {
		return configsync.Plan{}, errors.New(
			"checkout HEAD changed after preview; rerun pull",
		)
	}
	if err := cli.fetchRegisteredConfigUpstream(
		ctx, prepared.checkout, prepared.remote, prepared.remoteURL,
		prepared.expectedRemote,
	); err != nil {
		return configsync.Plan{}, err
	}
	if prepared.setAside != "" {
		if err := cli.moveConfigCheckoutAside(ctx, prepared); err != nil {
			return configsync.Plan{}, err
		}
		fmt.Fprintf(cli.options.Stdout, "config sync pull: %s\n", prepared.setAsideText())
	}
	if prepared.fastForward {
		if err := cli.configGitRun(
			ctx, prepared.checkout, "merge", "--ff-only", "--no-edit",
			prepared.expectedRemote,
		); err != nil {
			return configsync.Plan{}, fmt.Errorf(
				"fast-forward checkout: %w", err,
			)
		}
	}
	if err := hardenClonedConfigSource(prepared.checkout); err != nil {
		return configsync.Plan{}, fmt.Errorf(
			"protect pulled configuration checkout: %w", err,
		)
	}
	options := prepared.options
	options.SourceRoot = prepared.checkout
	options.SourceIdentityRoot = prepared.checkout
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		return configsync.Plan{}, fmt.Errorf(
			"revalidate pulled configuration: %w", err,
		)
	}
	if plan.Digest != prepared.preview.Digest {
		return configsync.Plan{}, errors.New(
			"configuration source or live settings changed after preview; rerun pull",
		)
	}
	if err := configsync.Apply(plan); err != nil {
		return configsync.Plan{}, err
	}
	return plan, nil
}
