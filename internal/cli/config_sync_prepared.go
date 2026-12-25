package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/releasegate"
)

type configSyncExecution struct {
	approved, current configsync.Plan
	action            domain.ActionID
	metadata          []domain.OperationStep
	consumers         *configSyncConsumers
	consumersApplied  bool
	guard             func(context.Context) error
	run               func(context.Context, *CLI, domain.AdapterRequest) (configsync.Plan, error)
}

// configSyncMetadata shows a skipped step with one state: nothing changes there,
// so the observed state is the desired one.
func configSyncMetadata(id, target, before, desired, consequence string, changed bool) domain.OperationStep {
	decision := domain.StepApply
	if !changed {
		decision, before = domain.StepSkip, desired
	}
	return domain.OperationStep{ID: "config.sync." + id, Target: target, Observed: before, Desired: desired, Decision: decision,
		Preconditions: []string{"native source registration, checkout and exact upstream remain captured"}, Verify: "read native registration and checkout facts against the approved target", Consequence: consequence}
}

func (execution *configSyncExecution) refreshCheckoutPermissions(checkout string) error {
	needsRepair, err := clonedConfigSourcePermissions(checkout, false)
	if err != nil {
		return err
	}
	for index := range execution.metadata {
		step := &execution.metadata[index]
		if step.ID != "config.sync.permissions" {
			continue
		}
		if needsRepair && step.Decision == domain.StepSkip {
			return fmt.Errorf("%w: checkout permissions now require new work", domain.ErrPlanStale)
		}
		if !needsRepair {
			step.Decision = domain.StepSkip
			step.Observed = step.Desired
		}
	}
	return nil
}

func (execution *configSyncExecution) steps() []domain.OperationStep {
	steps := append(domain.CloneOperationSteps(execution.metadata), execution.current.OperationSteps(execution.approved)...)
	return append(steps, execution.consumers.steps()...)
}
func (execution *configSyncExecution) changed() bool {
	for _, step := range execution.steps() {
		if step.Decision != domain.StepSkip {
			return true
		}
	}
	return false
}
func configPreparedStale(err error) error {
	if errors.Is(err, configsync.ErrPlanStale) {
		return fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
	}
	return err
}
func (prepared *preparedCommand) attachConfigSync(execution *configSyncExecution) {
	cli, loaded := prepared.CLI, prepared.Loaded
	execution.current = execution.approved
	prepared.setGateSubject(execution.gateSubject())
	prepared.exactState = appoperation.StateDigest(struct {
		Native string
		Steps  []domain.OperationStep
	}{execution.approved.Digest, execution.steps()})
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return execution.action, domain.ActionDelta{Changed: execution.changed(), Consequences: domain.OperationStepConsequences(execution.steps())}, nil
	}
	prepared.stepsComplete = true
	prepared.steps = execution.steps
	prepared.executeNoOp = true
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		if execution.guard != nil {
			if err := execution.guard(ctx); err != nil {
				return domain.AdapterResult{}, configPreparedStale(err)
			}
		}
		fresh, err := execution.approved.Refresh()
		if err != nil {
			return domain.AdapterResult{}, configPreparedStale(err)
		}
		execution.current = fresh
		if err := execution.consumers.refresh(ctx, cli); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := domain.CheckOperationSteps(prepared.Plan.Steps, execution.steps()); err != nil {
			return domain.AdapterResult{}, err
		}
		copyCLI := cli.child(childOutput)
		copyCLI.options.Stdout, copyCLI.options.Stderr = output, output
		applied := fresh
		before, _ := cli.configSyncLocalYards(loaded)
		if execution.changed() {
			applied, err = execution.run(ctx, copyCLI, domain.AdapterRequest{OperationID: prepared.Plan.OperationID})
			if err != nil {
				return domain.AdapterResult{}, configPreparedStale(err)
			}
		}
		// Use the actual published checkout, not a private candidate, for the native
		// convergence check. This also verifies original no-ops without target writes.
		if err := applied.VerifyPublished(); err != nil {
			return domain.AdapterResult{}, err
		}
		if applied.NeedsApply() {
			fmt.Fprintf(output, "config sync: applied generation %d\n", applied.Generation)
		} else {
			fmt.Fprintln(output, "config sync: already converged")
		}
		if !execution.consumersApplied {
			if err := execution.consumers.apply(ctx, copyCLI, loaded, applied, output); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		copyCLI.writeConfigSyncFollowups(loaded, applied, execution.consumers != nil, before)
		return configPreparedResult(prepared), nil
	}
}

func (prepared *preparedCommand) prepareConfigSync(ctx context.Context, arguments []string) error {
	if len(arguments) > 0 {
		switch arguments[0] {
		case "pull":
			return prepared.prepareConfigPull(ctx, arguments[1:])
		case "push":
			request, _, err := parseConfigSyncPushOptions(arguments[1:])
			if err != nil {
				return fmt.Errorf("%w: %v", errConfigUsage, err)
			}
			return prepared.prepareConfigPush(ctx, request)
		case "connect":
			return prepared.prepareConfigConnect(ctx, arguments[1:])
		}
	}
	cli, loaded := prepared.CLI, prepared.Loaded
	source, adopt, materialize := "", false, false
	for _, argument := range arguments {
		switch argument {
		case "--adopt":
			adopt = true
		case "--apply":
			materialize = true
		case "-y", "--yes":
		default:
			if strings.HasPrefix(argument, "-") || source != "" {
				return fmt.Errorf("%w: invalid config sync arguments", errConfigUsage)
			}
			source = argument
		}
	}
	if source == "" {
		record, exists, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: no configuration source is registered", errConfigUsage)
		}
		source = record.Checkout
	}
	options := configsync.Options{SourceRoot: source, ConfigHome: loaded.Context.Paths.ConfigHome, RepositoryRoot: cli.options.RepositoryRoot,
		OperatorHome: loaded.Context.Paths.OperatorHome, Environment: cli.baseEnv, FileSettings: config.SyncableFileMappings(loaded), Adopt: adopt, YardInUse: cli.configSyncYardInUse(loaded)}
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		return err
	}
	execution := &configSyncExecution{approved: plan, action: "config.sync"}
	execution.run = func(ctx context.Context, _ *CLI, request domain.AdapterRequest) (configsync.Plan, error) {
		request.Adapter, request.Action = "config-sync", "apply"
		_, _, err := (configSyncAdapter{plan: execution.current}).Run(ctx, request, nil)
		return execution.current, err
	}
	if materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	return nil
}

// checkPreparedConfigGit rechecks the local checkout facts after consent. The
// remote upstream is fetched again only by an apply, once and before its first
// write; a no-op changes nothing that a moved upstream could invalidate.
func (cli *CLI) checkPreparedConfigGit(ctx context.Context, checkout, head, remote, remoteURL string) error {
	current, err := cli.configGitInspectOutput(ctx, checkout, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(current) != head {
		return fmt.Errorf("%w: checkout HEAD changed after preview", domain.ErrPlanStale)
	}
	state := cli.inspectConfigGit(ctx, checkout)
	if state.Problem != nil || state.RemoteName != remote || state.RemoteRaw != remoteURL {
		return fmt.Errorf("%w: registered upstream changed after preview", domain.ErrPlanStale)
	}
	return nil
}

// shareRegisteredConfigGitSSH scopes one SSH connection per endpoint to this
// command's registered configuration upstream. Git resolves insteadOf and
// pushInsteadOf locally, so the effective fetch and push URLs decide sharing.
func (cli *CLI) shareRegisteredConfigGitSSH(ctx context.Context, loaded config.Loaded, push bool) func() {
	record, exists, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
	if err != nil || !exists {
		return func() {}
	}
	remotes, err := cli.configGitEffectiveRemotes(ctx, record.Checkout, push)
	if err != nil {
		return func() {}
	}
	return cli.shareConfigGitSSH(ctx, record.Checkout, remotes)
}

func (cli *CLI) configGitEffectiveRemotes(ctx context.Context, checkout string, push bool) ([]configGitSSHRemote, error) {
	upstream, err := cli.configGitInspectOutput(ctx, checkout, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		return nil, err
	}
	name, _, found := strings.Cut(strings.TrimSpace(upstream), "/")
	if !found || name == "" {
		return nil, errors.New("upstream has no remote")
	}
	// A custom remote program changes the command that OpenSSH matches; the
	// isolated candidate fetches through a remote named origin.
	for _, remote := range []string{name, "origin"} {
		for _, key := range []string{"uploadpack", "receivepack"} {
			value, err := cli.configGitInspectOutput(ctx, checkout, "config", "--get", "--default=", "remote."+remote+"."+key)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(value) != "" {
				return nil, errors.New("remote uses a custom Git program")
			}
		}
	}
	fetch, err := cli.configGitInspectOutput(ctx, checkout, "remote", "get-url", "--", name)
	if err != nil {
		return nil, err
	}
	remotes := []configGitSSHRemote{{url: strings.TrimRight(fetch, "\r\n"), program: "git-upload-pack"}}
	if push {
		urls, err := cli.configGitInspectOutput(ctx, checkout, "remote", "get-url", "--push", "--all", "--", name)
		if err != nil {
			return nil, err
		}
		// One URL per line; a URL may contain spaces.
		for _, url := range strings.Split(urls, "\n") {
			if url = strings.TrimRight(url, "\r"); url != "" {
				remotes = append(remotes, configGitSSHRemote{url: url, program: "git-receive-pack"})
			}
		}
	}
	return remotes, nil
}

func (prepared *preparedCommand) prepareConfigPull(ctx context.Context, arguments []string) error {
	materialize, setAside := false, false
	for _, argument := range arguments {
		if argument == "--apply" {
			materialize = true
			continue
		}
		if argument == "--set-aside" {
			setAside = true
			continue
		}
		if argument != "-y" && argument != "--yes" {
			return fmt.Errorf("%w: invalid config sync pull option", errConfigUsage)
		}
	}
	cli := prepared.CLI
	release := cli.shareRegisteredConfigGitSSH(ctx, prepared.Loaded, false)
	native, err := cli.prepareConfigSyncPull(ctx, prepared.Loaded, setAside)
	if err != nil {
		release()
		return err
	}
	prepared.closeResource = func() error { native.cleanup(cli, context.Background()); release(); return nil }
	// A checkout that is only ahead of its upstream stays at its own commit.
	checkout, consequence := native.expectedHead, "fast-forward the registered configuration checkout"
	if native.fastForward || native.setAside != "" {
		checkout = native.expectedRemote
	}
	var metadata []domain.OperationStep
	if native.setAside != "" {
		consequence = "move the registered configuration checkout to the shared version " + checkout
		local := "fingerprint:" + appoperation.StateDigest(struct {
			Head  string
			Paths []ownerapi.SyncPath
		}{native.expectedHead, native.state.Paths})
		metadata = append(metadata, configSyncMetadata("set-aside", "local state of the configuration checkout", local,
			"set-aside/"+native.setAside, native.setAsideText()+"; nothing is deleted or sent", true))
	}
	execution := &configSyncExecution{approved: native.preview, action: "config.sync.pull", metadata: append(metadata,
		configSyncMetadata("checkout", "registered configuration checkout", native.expectedHead, checkout, consequence, checkout != native.expectedHead),
		configSyncMetadata("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.repairPermissions),
	)}
	guard, err := cli.configRegistrationGuard(prepared.Loaded)
	if err != nil {
		return err
	}
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		state := cli.inspectConfigGit(ctx, native.checkout)
		if state.Problem != nil || !slices.Equal(state.Paths, native.state.Paths) || state.Branch != native.state.Branch || state.Upstream != native.state.Upstream {
			return fmt.Errorf("%w: registered checkout changed after preview", domain.ErrPlanStale)
		}
		if native.setAside != "" {
			if err := cli.checkConfigSetAside(ctx, native, state); err != nil {
				return err
			}
		}
		if err := execution.refreshCheckoutPermissions(native.checkout); err != nil {
			return err
		}
		return cli.checkPreparedConfigGit(ctx, native.checkout, native.expectedHead, native.remote, native.remoteURL)
	}
	execution.run = func(ctx context.Context, copyCLI *CLI, request domain.AdapterRequest) (configsync.Plan, error) {
		native.preview = execution.current
		adapter := &configSyncPullAdapter{cli: copyCLI, prepared: native}
		request.Adapter, request.Action = "config-sync", "pull"
		_, _, err := adapter.Run(ctx, request, nil)
		return adapter.plan, err
	}
	if materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	return nil
}

func (prepared *preparedCommand) prepareConfigPush(ctx context.Context, request configSyncPushOptions) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	release := cli.shareRegisteredConfigGitSSH(ctx, loaded, true)
	native, err := cli.prepareConfigSyncPush(ctx, loaded, request)
	if err != nil {
		release()
		return err
	}
	prepared.closeResource = func() error { native.cleanup(cli, context.Background()); release(); return nil }
	if len(request.authoring) != 0 && (native.createdCommit || native.preview.NeedsApply()) {
		if err := cli.checkResourceConfigChanges(ctx, loaded, request.authoring); err != nil {
			return err
		}
	}
	checkout := "advance registered checkout to the approved configuration commit"
	var received []domain.OperationStep
	if native.received != 0 {
		if received, err = cli.configReceivedSteps(ctx, loaded, native, request.authoring); err != nil {
			return err
		}
		checkout = configReceiveConsequence(native, request.authoring)
	}
	if len(request.authoring) != 0 && native.createdCommit {
		checkout = cli.withConfigEffect(checkout, loaded, request.authoring)
	}
	execution := &configSyncExecution{approved: native.preview, action: "config.sync.push", metadata: []domain.OperationStep{
		configSyncMetadata("checkout", "registered configuration checkout", native.expectedHead, native.candidate, checkout, native.candidate != native.expectedHead),
		configSyncMetadata("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.repairPermissions),
		configSyncMetadata("upstream", "registered configuration upstream", "fingerprint:"+appoperation.StateDigest(native.expectedRemote), "fingerprint:"+appoperation.StateDigest(native.candidate), "push HEAD to exact upstream without force", native.pushRequired),
	}}
	execution.metadata = append(received, execution.metadata...)
	if len(native.sshCleanupPaths) != 0 {
		execution.metadata = append(execution.metadata, configSyncMetadata("legacy-ssh", "selected owner's versioned SSH settings",
			"legacy SSH_PORT assignments", "local-only SSH_PORT; tracked definitions retained",
			"remove SSH_PORT from "+strings.Join(native.sshCleanupPaths, ", ")+"; preserve local ports, unrelated settings and other owners", true))
	}
	guard, err := cli.configRegistrationGuard(loaded)
	if err != nil {
		return err
	}
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		state := cli.inspectConfigGit(ctx, native.checkout)
		if state.Problem != nil || state.Worktree != "clean" || state.Branch != native.branch || state.Upstream != native.upstream {
			return fmt.Errorf("%w: registered checkout or upstream changed after preview", domain.ErrPlanStale)
		}
		if err := execution.refreshCheckoutPermissions(native.checkout); err != nil {
			return err
		}
		if err := cli.checkResourceConfigChanges(ctx, loaded, request.authoring); err != nil {
			return err
		}
		return cli.checkPreparedConfigGit(ctx, native.checkout, native.expectedHead, native.remote, native.remoteURL)
	}
	execution.run = func(ctx context.Context, copyCLI *CLI, adapterRequest domain.AdapterRequest) (configsync.Plan, error) {
		unlock := func() {}
		if len(request.authoring) != 0 && request.authoring[0].scope == config.ScopeYard {
			var err error
			unlock, err = lockIntegrationYard(ctx, loaded)
			if err != nil {
				return configsync.Plan{}, err
			}
		}
		defer unlock()
		if err := cli.checkResourceConfigChanges(ctx, loaded, request.authoring); err != nil {
			return configsync.Plan{}, err
		}
		native.preview = execution.current
		adapter := &configSyncPushAdapter{cli: copyCLI, prepared: native}
		adapterRequest.Adapter, adapterRequest.Action = "config-sync", "push-prepare"
		_, _, err := adapter.Run(ctx, adapterRequest, nil)
		if err != nil {
			return adapter.plan, err
		}
		if err := adapter.plan.VerifyPublished(); err != nil {
			return adapter.plan, err
		}
		if err := execution.consumers.apply(ctx, copyCLI, loaded, adapter.plan, copyCLI.options.Stdout); err != nil {
			return adapter.plan, err
		}
		if native.pushRequired {
			head, err := copyCLI.configGitOutput(ctx, native.checkout, "rev-parse", "--verify", "HEAD")
			if err != nil || strings.TrimSpace(head) != adapter.plan.SourceCommit {
				return adapter.plan, fmt.Errorf("%w: checkout changed before push", domain.ErrPlanStale)
			}
			if err := copyCLI.checkConfigGitPushTarget(ctx, native.checkout, native.remote, native.remoteURL); err != nil {
				return adapter.plan, err
			}
			if err := copyCLI.configGitRun(ctx, native.checkout, "push", "--porcelain", "--", native.remote, adapter.plan.SourceCommit+":refs/heads/"+native.remoteBranch); err != nil {
				return adapter.plan, fmt.Errorf("push failed without force: %w; local checkout remains ahead and can be retried with %s config sync push", err, copyCLI.options.Program)
			}
		}
		execution.consumersApplied = true
		if native.received != 0 {
			fmt.Fprintf(copyCLI.options.Stdout, "config sync push: received %s\n", configCommitCount(native.received))
		}
		if native.received == 0 || native.pushRequired {
			fmt.Fprintf(copyCLI.options.Stdout, "config sync push: pushed %s\n", adapter.plan.SourceCommit)
		}
		return adapter.plan, nil
	}
	if request.materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	if len(request.authoring) != 0 {
		prepared.setGateSubject(configAuthoringSubject(loaded.Context.YardName, request.authoring))
	}
	return nil
}

// gateSubject is what a sync writes: the yards its plan changes, and every
// yard for a change it cannot place in one yard or a write to Git. Its
// consumer refreshes act on their yards.
func (execution *configSyncExecution) gateSubject() releasegate.Subject {
	paths := make([]string, 0, len(execution.approved.Changes))
	for _, change := range execution.approved.Changes {
		paths = append(paths, change.Path)
	}
	var consumers []string
	if execution.consumers != nil && execution.consumers.execution != nil {
		for _, assessment := range execution.consumers.execution.approved {
			consumers = append(consumers, assessment.Target.Name)
		}
	}
	subject := configSyncSubject(paths, consumers)
	if execution.action == "config.sync.push" {
		subject.Scope, subject.Named = releasegate.ScopeEvery, nil
	}
	return subject
}

func (cli *CLI) configRegistrationGuard(loaded config.Loaded) (func(context.Context) error, error) {
	record, exists, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	binding := appoperation.StateDigest(struct {
		Record any
		Exists bool
	}{record, exists})
	return func(context.Context) error {
		current, present, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
		if err != nil {
			return err
		}
		if binding != appoperation.StateDigest(struct {
			Record any
			Exists bool
		}{current, present}) {
			return fmt.Errorf("%w: configuration source registration changed after preview", domain.ErrPlanStale)
		}
		return nil
	}, nil
}

func (prepared *preparedCommand) prepareConfigConnect(ctx context.Context, arguments []string) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	request, _, err := cli.parseConfigSourceConnect(arguments)
	if err != nil {
		return fmt.Errorf("%w: %v", errConfigUsage, err)
	}
	native, err := cli.prepareConfigSource(ctx, loaded, request)
	if err != nil {
		return err
	}
	prepared.closeResource = func() error { native.cleanup(); return nil }
	upstream := "native upstream baseline"
	if native.initialPush {
		upstream = "fingerprint:" + appoperation.StateDigest(native.initialCommit)
	}
	execution := &configSyncExecution{approved: native.preview, action: "config.sync.connect", metadata: []domain.OperationStep{
		configSyncMetadata("checkout", "owner configuration checkout", "fingerprint:"+appoperation.StateDigest(native.checkout), "fingerprint:"+appoperation.StateDigest(struct{ Checkout, Commit string }{native.checkout, native.preview.SourceCommit}), "install or initialize the prepared private Git checkout", native.needsClone || native.initialCandidate != ""),
		configSyncMetadata("registration", "owner configuration source registration", "captured source registration", "fingerprint:"+appoperation.StateDigest(struct{ Origin, Checkout string }{native.origin, native.checkout}), "register the approved owner configuration source", native.needsRegister),
		configSyncMetadata("upstream", "configuration source upstream", "native upstream baseline", upstream, "push the initial approved configuration commit without force", native.initialPush),
	}}
	guard, err := cli.configRegistrationGuard(loaded)
	if err != nil {
		return err
	}
	initialState := appoperation.StateDigest(cli.inspectConfigGit(ctx, native.checkout))
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		if native.needsClone {
			if _, err := os.Lstat(native.checkout); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: configuration checkout appeared after preview", domain.ErrPlanStale)
			}
		} else if initialState != appoperation.StateDigest(cli.inspectConfigGit(ctx, native.checkout)) {
			return fmt.Errorf("%w: configuration checkout changed after preview", domain.ErrPlanStale)
		}
		return nil
	}
	execution.run = func(ctx context.Context, copyCLI *CLI, request domain.AdapterRequest) (configsync.Plan, error) {
		native.preview = execution.current
		adapter := &configSourceConnectAdapter{cli: copyCLI, prepared: native}
		request.Adapter, request.Action = "config-source", "connect"
		_, _, err := adapter.Run(ctx, request, nil)
		if err == nil {
			fmt.Fprintf(copyCLI.options.Stdout, "config sync: connected %s\n", native.checkout)
		}
		return adapter.plan, err
	}
	if request.materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	return nil
}
