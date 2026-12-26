package settings

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
)

type PushRequest struct {
	Message     string
	Materialize bool
	Authoring   []Request
	Content     []byte
}

type PreparedPush struct {
	Checkout          string
	Branch            string
	Upstream          string
	Remote            string
	remoteBranch      string
	ExpectedHead      string
	ExpectedRemote    string
	RemoteURL         string
	Candidate         string
	Preview           configsync.Plan
	options           configsync.Options
	Repository        *gitCandidate
	CreatedCommit     bool
	Received          int // commits of the upstream that the checkout gets first
	pushRequired      bool
	repairPermissions bool
	sshCleanupPaths   []string
}

func (service *Service) PreparePush(
	ctx context.Context,
	loaded config.Loaded,
	request PushRequest,
) (*PreparedPush, error) {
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
	VerifyGitRegistration(record, &state)
	if state.Problem != nil {
		return nil, state.Problem
	}
	if state.Branch == "" || state.Branch == "detached" {
		return nil, errors.New("registered checkout has detached HEAD")
	}
	if state.Upstream == "" || state.Upstream == "not configured" ||
		state.RemoteName == "" {
		return nil, errors.New(
			"current branch has no exact upstream; configure one with git push -u",
		)
	}
	if state.Worktree != "clean" {
		return nil, checkoutDirty(state)
	}
	if err := service.checkPushTarget(ctx, record.Checkout, state.RemoteName, state.RemoteRaw); err != nil {
		return nil, err
	}
	remoteBranch := strings.TrimPrefix(
		state.Upstream, state.RemoteName+"/",
	)
	if remoteBranch == state.Upstream || remoteBranch == "" ||
		strings.HasPrefix(remoteBranch, "refs/") {
		return nil, errors.New("upstream branch cannot be mapped to an exact remote branch")
	}
	syncState, err := configsync.ReadStatus(
		loaded.Context.Paths.ConfigHome, service.Environment,
	)
	if err != nil {
		return nil, err
	}
	if syncState.RecoveryRequired {
		return nil, errors.New(
			"an interrupted configuration transaction requires recovery with a normal config sync",
		)
	}
	repository, err := service.prepareGitCandidate(ctx, record.Checkout, state)
	if err != nil {
		return nil, err
	}
	receive := repository.behind != 0 && repository.ahead == 0 && len(request.Authoring) != 0 && request.Authoring[0].Pull
	if repository.behind != 0 && !receive {
		repository.cleanup()
		if repository.ahead != 0 {
			return nil, checkoutDiverged("upstream is diverged; reconcile the branch with git before pushing")
		}
		return nil, fmt.Errorf(
			"upstream is behind; run %s config sync pull before pushing",
			service.Program,
		)
	}
	scalarEdit := len(request.Authoring) != 0 && (request.Authoring[0].Action == "set" || request.Authoring[0].Action == "unset")
	if scalarEdit && repository.ahead != 0 {
		repository.cleanup()
		return nil, errors.New("checkout contains unpublished commits; publish or reconcile them separately before editing a Git setting")
	}
	options := configsync.Options{
		SourceRoot:     record.Checkout,
		ConfigHome:     loaded.Context.Paths.ConfigHome,
		RepositoryRoot: service.RepositoryRoot,
		OperatorHome:   loaded.Context.Paths.OperatorHome,
		Environment:    service.Environment,
		FileSettings:   config.SyncableFileMappings(loaded),
		Adopt:          !receive, // as sync pull, which adopts nothing
		YardInUse:      service.YardInUse(loaded),
	}
	prepared := &PreparedPush{
		Checkout: record.Checkout, Branch: state.Branch,
		Upstream: state.Upstream, Remote: state.RemoteName,
		remoteBranch: remoteBranch, ExpectedHead: state.Head,
		ExpectedRemote: repository.remoteCommit, RemoteURL: state.RemoteRaw,
		options: options, Repository: repository,
		pushRequired: repository.ahead != 0,
	}
	if receive {
		prepared.Received = repository.behind
	}
	if err := hardenCandidate(repository.Checkout); err != nil {
		prepared.Cleanup()
		return nil, fmt.Errorf("protect export candidate: %w", err)
	}
	candidateOptions := options
	candidateOptions.SourceRoot = repository.Checkout
	candidateOptions.SourceIdentityRoot = record.Checkout
	// Validate every source boundary before a writer touches the isolated candidate.
	current, err := configsync.BuildPlan(candidateOptions)
	if err != nil {
		prepared.Cleanup()
		return nil, fmt.Errorf("validate configuration before source change: %w", err)
	}
	if receive {
		if err := service.receiveCandidate(ctx, prepared, current, candidateOptions); err != nil {
			prepared.Cleanup()
			return nil, err
		}
	}
	var paths []string
	if !scalarEdit {
		paths, err = sanitizeLegacySSH(repository.Checkout, syncState.HostID, service.Catalog)
		if err != nil {
			prepared.Cleanup()
			return nil, fmt.Errorf("prepare legacy SSH source cleanup: %w", err)
		}
		prepared.sshCleanupPaths = slices.Clone(paths)
	}
	if len(request.Authoring) != 0 {
		selected, err := service.exportSelected(loaded, repository.Checkout, syncState.HostID, request.Authoring, request.Content)
		if err != nil {
			prepared.Cleanup()
			return nil, fmt.Errorf("prepare selected configuration change: %w", err)
		}
		paths = append(paths, selected...)
	}
	if err := hardenCandidate(repository.Checkout); err != nil {
		prepared.Cleanup()
		return nil, err
	}
	if len(paths) != 0 {
		if err := service.gitRun(ctx, repository.Checkout, append([]string{"add", "--all", "--"}, paths...)...); err != nil {
			prepared.Cleanup()
			return nil, fmt.Errorf("stage configuration change: %w", err)
		}
	}
	staged, err := service.gitOutput(ctx, repository.Checkout, "diff", "--cached", "--name-only")
	if err != nil {
		prepared.Cleanup()
		return nil, err
	}
	if strings.TrimSpace(staged) != "" {
		if _, err := service.gitInspect(ctx, record.Checkout, "var", "GIT_AUTHOR_IDENT"); err != nil {
			prepared.Cleanup()
			return nil, errors.New("Git author identity is not configured; set user.name and user.email for the operator account")
		}
		message := request.Message
		if message == "" {
			message = "Remove owner-local SSH ports from versioned settings"
		}
		if err := service.gitRun(ctx, repository.Checkout, "commit", "--quiet", "-m", message, "-m", configsync.WriterTrailer+": "+syncState.HostID); err != nil {
			prepared.Cleanup()
			return nil, fmt.Errorf("create configuration commit: %w", err)
		}
		prepared.CreatedCommit, prepared.pushRequired = true, true
	}
	prepared.Candidate, err = service.gitOutput(
		ctx, repository.Checkout, "rev-parse", "--verify", "HEAD",
	)
	if err != nil {
		prepared.Cleanup()
		return nil, err
	}
	prepared.Candidate = strings.TrimSpace(prepared.Candidate)
	prepared.Preview, err = configsync.BuildPlan(candidateOptions)
	if err != nil {
		prepared.Cleanup()
		return nil, fmt.Errorf("validate exported candidate: %w", err)
	}
	if scalarEdit && migratesLegacy(prepared.Preview) {
		prepared.Cleanup()
		return nil, config.ErrLegacyGitSettingsMigration
	}
	// A receiving edit starts from a cache without differences; the rest of its
	// changes are the received ones.
	if scalarEdit && !receive {
		target := "config.env"
		switch request.Authoring[0].Scope {
		case config.ScopeShared:
			target = "overrides/shared/config.env"
		case config.ScopeYard:
			target = filepath.ToSlash(filepath.Join("yards", loaded.Context.YardName, "config.env"))
		}
		if err := prepared.Preview.CheckScalarPublication(target, func(path string, content []byte) ([]byte, error) {
			return service.editGitScalars(path, content, request.Authoring)
		}); err != nil {
			prepared.Cleanup()
			return nil, err
		}
	}
	prepared.repairPermissions, err = CheckoutPermissions(record.Checkout, false)
	if err != nil {
		prepared.Cleanup()
		return nil, fmt.Errorf("inspect checkout permissions: %w", err)
	}
	return prepared, nil
}

// receiveCandidate moves the candidate of an edit to the fetched
// upstream. current is the plan at the checkout's own commit: a cache that
// differs from it would mix other changes into the received ones.
func (service *Service) receiveCandidate(ctx context.Context, prepared *PreparedPush, current configsync.Plan, options configsync.Options) error {
	if migratesLegacy(current) {
		return config.ErrLegacyGitSettingsMigration
	}
	if len(current.Changes) != 0 {
		return configsync.ErrCacheDiffers
	}
	if err := service.checkoutUpstream(ctx, prepared.Repository); err != nil {
		return err
	}
	if err := hardenCandidate(prepared.Repository.Checkout); err != nil {
		return fmt.Errorf("protect upstream candidate: %w", err)
	}
	if _, err := configsync.BuildPlan(options); err != nil {
		return fmt.Errorf("validate upstream candidate: %w", err)
	}
	return nil
}

func migratesLegacy(plan configsync.Plan) bool {
	return slices.ContainsFunc(plan.Changes, func(change configsync.Change) bool {
		return !strings.HasPrefix(change.Path, config.GitSettingsRelativePath+"/") &&
			(change.Action == "delete" || change.Action == "localize-ssh-port")
	})
}

func (service *Service) checkPushTarget(ctx context.Context, checkout, remote, expectedURL string) error {
	urls, err := service.gitInspect(ctx, checkout, "remote", "get-url", "--push", "--all", remote)
	if err != nil || strings.TrimSpace(urls) != expectedURL {
		return errors.New("upstream must have one push URL matching the registered configuration source")
	}
	return nil
}

func (prepared *PreparedPush) Cleanup() {
	if prepared == nil || prepared.Repository == nil {
		return
	}
	prepared.Repository.cleanup()
	prepared.Repository = nil
}

// advanceCheckout advances the registered checkout to the approved commit
// and applies its settings; the caller pushes it.
func (service *Service) advanceCheckout(ctx context.Context, prepared *PreparedPush) (configsync.Plan, error) {
	head, err := service.gitOutput(
		ctx, prepared.Checkout, "rev-parse", "--verify", "HEAD",
	)
	if err != nil || strings.TrimSpace(head) != prepared.ExpectedHead {
		return configsync.Plan{}, errors.New(
			"checkout HEAD changed after preview; rerun push",
		)
	}
	record, registered, err := configsync.ReadSourceRecord(prepared.options.ConfigHome)
	if err != nil || !registered || record.Checkout != prepared.Checkout {
		return configsync.Plan{}, errors.New("configuration source registration changed after preview")
	}
	state := service.InspectGit(ctx, prepared.Checkout)
	VerifyGitRegistration(record, &state)
	if state.Problem != nil || state.Worktree != "clean" || state.Branch != prepared.Branch || state.Upstream != prepared.Upstream {
		return configsync.Plan{}, errors.New("registered checkout or upstream changed after preview")
	}
	// Recheck local overrides before advancing the registered checkout. Apply
	// repeats this exact check under the configuration lock before publishing.
	previewOptions := prepared.options
	previewOptions.SourceRoot = prepared.Repository.Checkout
	previewOptions.SourceIdentityRoot = prepared.Checkout
	preview, err := configsync.BuildPlan(previewOptions)
	if err != nil || preview.Digest != prepared.Preview.Digest {
		return configsync.Plan{}, errors.New("configuration source or local settings changed after preview; rerun push")
	}
	if err := service.fetchRegisteredUpstream(
		ctx, prepared.Checkout, prepared.Remote, prepared.RemoteURL,
		prepared.ExpectedRemote,
	); err != nil {
		return configsync.Plan{}, err
	}
	if prepared.Candidate != prepared.ExpectedHead {
		if err := service.gitRun(
			ctx, prepared.Checkout, "fetch", "--quiet", "--no-tags", "--",
			prepared.Repository.Checkout, prepared.Candidate,
		); err != nil {
			return configsync.Plan{}, fmt.Errorf(
				"import prepared configuration commit: %w", err,
			)
		}
		if err := service.gitRun(
			ctx, prepared.Checkout, "merge", "--ff-only", "--no-edit",
			prepared.Candidate,
		); err != nil {
			return configsync.Plan{}, fmt.Errorf(
				"advance checkout to exported commit: %w", err,
			)
		}
	}
	if err := hardenCheckout(prepared.Checkout); err != nil {
		return configsync.Plan{}, fmt.Errorf(
			"protect exported configuration checkout: %w", err,
		)
	}
	options := prepared.options
	options.SourceRoot = prepared.Checkout
	options.SourceIdentityRoot = prepared.Checkout
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		return configsync.Plan{}, fmt.Errorf(
			"revalidate exported configuration: %w", err,
		)
	}
	if plan.Digest != prepared.Preview.Digest {
		return configsync.Plan{}, errors.New(
			"configuration source or live settings changed after preview; rerun push",
		)
	}
	if err := configsync.Apply(plan); err != nil {
		return configsync.Plan{}, err
	}
	return plan, nil
}
