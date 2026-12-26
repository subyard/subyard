package settings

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

type PreparedPull struct {
	Checkout          string
	ExpectedHead      string
	ExpectedRemote    string
	Remote            string
	RemoteURL         string
	Preview           configsync.Plan
	options           configsync.Options
	candidate         *GitCandidate
	FastForward       bool
	State             GitState
	hostID            string
	SetAside          string // the name of the stored local state, if there is any
	RepairPermissions bool
}

func (service *Service) PreparePull(
	ctx context.Context,
	loaded config.Loaded,
	setAside bool,
) (*PreparedPull, error) {
	record, exists, err := configsync.ReadSourceRecord(
		loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf(
			"no source is registered; run %s config sync connect <git-url>",
			service.Program,
		)
	}
	state := service.InspectGit(ctx, record.Checkout)
	// Without an upstream there is no origin to verify; that refusal follows.
	if !setAside || state.RemoteName != "" {
		VerifyGitRegistration(record, &state)
	}
	if state.Problem != nil {
		return nil, state.Problem
	}
	status, err := configsync.ReadStatus(loaded.Context.Paths.ConfigHome, service.Environment)
	if err != nil {
		return nil, err
	}
	// With --set-aside every independent refusal is reported together.
	var refusals []error
	if setAside {
		refusals = service.setAsideRefusals(ctx, state)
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
		return nil, checkoutDirty(state)
	}
	candidate, err := service.prepareGitCandidate(ctx, record.Checkout, state)
	if err != nil {
		return nil, domain.CollectRefusals(append(refusals, err)...)
	}
	setAside = setAside && (state.Worktree != "clean" || candidate.ahead != 0)
	if setAside {
		refusals = append(refusals, service.ignoredRefusal(ctx, record.Checkout, status.HostID, candidate))
	} else if candidate.ahead != 0 && candidate.behind != 0 {
		candidate.cleanup()
		return nil, checkoutDiverged("branch has diverged from upstream; Subyard will not merge or rebase it")
	}
	options := configsync.Options{
		SourceRoot:     record.Checkout,
		ConfigHome:     loaded.Context.Paths.ConfigHome,
		RepositoryRoot: service.RepositoryRoot,
		OperatorHome:   loaded.Context.Paths.OperatorHome,
		Environment:    service.Environment,
		FileSettings:   config.SyncableFileMappings(loaded),
		YardInUse:      service.YardInUse(loaded),
	}
	prepared := &PreparedPull{
		Checkout: record.Checkout, ExpectedHead: state.Head,
		ExpectedRemote: candidate.remoteCommit, Remote: state.RemoteName,
		RemoteURL: state.RemoteRaw, options: options, candidate: candidate,
		FastForward: candidate.behind > 0 && !setAside,
		State:       state, hostID: status.HostID,
	}
	if setAside {
		if prepared.SetAside, err = service.freeSetAsideName(ctx, record.Checkout); err != nil {
			prepared.Cleanup()
			return nil, err
		}
	}
	if prepared.FastForward || setAside {
		if err := service.checkoutUpstream(ctx, candidate); err != nil {
			prepared.Cleanup()
			return nil, err
		}
	}
	if err := hardenCandidate(candidate.Checkout); err != nil {
		prepared.Cleanup()
		return nil, fmt.Errorf("protect upstream candidate: %w", err)
	}
	candidateOptions := options
	candidateOptions.SourceRoot = candidate.Checkout
	candidateOptions.SourceIdentityRoot = record.Checkout
	prepared.Preview, err = configsync.BuildPlan(candidateOptions)
	if err != nil && !slices.Contains(refusals, configsync.ErrRecoveryPending) {
		refusals = append(refusals, fmt.Errorf("validate upstream candidate: %w", err))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		prepared.Cleanup()
		return nil, err
	}
	prepared.RepairPermissions, err = CheckoutPermissions(record.Checkout, false)
	if err != nil {
		prepared.Cleanup()
		return nil, fmt.Errorf("inspect checkout permissions: %w", err)
	}
	return prepared, nil
}

func (prepared *PreparedPull) Cleanup() {
	if prepared == nil || prepared.candidate == nil {
		return
	}
	prepared.candidate.cleanup()
	prepared.candidate = nil
}

// Pull moves the registered checkout to the approved upstream
// and applies its settings.
func (service *Service) Pull(ctx context.Context, prepared *PreparedPull) (configsync.Plan, error) {
	head, err := service.GitOutput(
		ctx, prepared.Checkout, "rev-parse", "--verify", "HEAD",
	)
	if err != nil || strings.TrimSpace(head) != prepared.ExpectedHead {
		return configsync.Plan{}, errors.New(
			"checkout HEAD changed after preview; rerun pull",
		)
	}
	if err := service.fetchRegisteredUpstream(
		ctx, prepared.Checkout, prepared.Remote, prepared.RemoteURL,
		prepared.ExpectedRemote,
	); err != nil {
		return configsync.Plan{}, err
	}
	if prepared.SetAside != "" {
		if err := service.moveCheckoutAside(ctx, prepared); err != nil {
			return configsync.Plan{}, err
		}
		fmt.Fprintf(service.Stdout, "config sync pull: %s\n", prepared.SetAsideText())
	}
	if prepared.FastForward {
		if err := service.GitRun(
			ctx, prepared.Checkout, "merge", "--ff-only", "--no-edit",
			prepared.ExpectedRemote,
		); err != nil {
			return configsync.Plan{}, fmt.Errorf(
				"fast-forward checkout: %w", err,
			)
		}
	}
	if err := hardenCheckout(prepared.Checkout); err != nil {
		return configsync.Plan{}, fmt.Errorf(
			"protect pulled configuration checkout: %w", err,
		)
	}
	options := prepared.options
	options.SourceRoot = prepared.Checkout
	options.SourceIdentityRoot = prepared.Checkout
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		return configsync.Plan{}, fmt.Errorf(
			"revalidate pulled configuration: %w", err,
		)
	}
	if plan.Digest != prepared.Preview.Digest {
		return configsync.Plan{}, errors.New(
			"configuration source or live settings changed after preview; rerun pull",
		)
	}
	if err := configsync.Apply(plan); err != nil {
		return configsync.Plan{}, err
	}
	return plan, nil
}

func (prepared *PreparedPull) SetAsideText() string {
	parts := []string{}
	if commits := prepared.candidate.ahead; commits != 0 {
		parts = append(parts, strings.Replace(CommitCount(commits), " ", " local ", 1))
	}
	switch files := len(prepared.State.Paths); files {
	case 0:
	case 1:
		parts = append(parts, "1 uncommitted file")
	default:
		parts = append(parts, fmt.Sprintf("%d uncommitted files", files))
	}
	return "set aside " + strings.Join(parts, " and ") + " as set-aside/" + prepared.SetAside
}
