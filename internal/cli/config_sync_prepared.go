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
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasegate"
)

type configSyncExecution struct {
	approved, current configsync.Plan
	action            domain.ActionID
	metadata          []domain.OperationStep
	consumers         *configSyncConsumers
	consumersApplied  bool
	guard             func(context.Context) error
	run               func(context.Context, *CLI) (configsync.Plan, error)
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
	needsRepair, err := settings.CheckoutPermissions(checkout, false)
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
		before, _ := cli.settingsService().LocalYards(loaded)
		if execution.changed() {
			applied, err = execution.run(ctx, copyCLI)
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
			request, err := parseConfigSyncPushOptions(arguments[1:])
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
		OperatorHome: loaded.Context.Paths.OperatorHome, Environment: cli.baseEnv, FileSettings: config.SyncableFileMappings(loaded), Adopt: adopt, YardInUse: cli.settingsService().YardInUse(loaded)}
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		return err
	}
	execution := &configSyncExecution{approved: plan, action: "config.sync"}
	execution.run = func(context.Context, *CLI) (configsync.Plan, error) {
		return execution.current, configsync.Apply(execution.current)
	}
	if materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	return nil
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
	release := cli.settingsService().ShareRegisteredGit(ctx, prepared.Loaded, false)
	native, err := cli.settingsService().PreparePull(ctx, prepared.Loaded, setAside)
	if err != nil {
		release()
		return err
	}
	prepared.closeResource = func() error { native.Cleanup(); release(); return nil }
	// A checkout that is only ahead of its upstream stays at its own commit.
	checkout, consequence := native.ExpectedHead, "fast-forward the registered configuration checkout"
	if native.FastForward || native.SetAside != "" {
		checkout = native.ExpectedRemote
	}
	var metadata []domain.OperationStep
	if native.SetAside != "" {
		consequence = "move the registered configuration checkout to the shared version " + checkout
		local := "fingerprint:" + appoperation.StateDigest(struct {
			Head  string
			Paths []settings.GitPath
		}{native.ExpectedHead, native.State.Paths})
		metadata = append(metadata, configSyncMetadata("set-aside", "local state of the configuration checkout", local,
			"set-aside/"+native.SetAside, native.SetAsideText()+"; nothing is deleted or sent", true))
	}
	execution := &configSyncExecution{approved: native.Preview, action: "config.sync.pull", metadata: append(metadata,
		configSyncMetadata("checkout", "registered configuration checkout", native.ExpectedHead, checkout, consequence, checkout != native.ExpectedHead),
		configSyncMetadata("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.RepairPermissions),
	)}
	guard, err := cli.settingsService().RegistrationGuard(prepared.Loaded)
	if err != nil {
		return err
	}
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		state := cli.settingsService().InspectGit(ctx, native.Checkout)
		if state.Problem != nil || !slices.Equal(state.Paths, native.State.Paths) || state.Branch != native.State.Branch || state.Upstream != native.State.Upstream {
			return fmt.Errorf("%w: registered checkout changed after preview", domain.ErrPlanStale)
		}
		if err := execution.refreshCheckoutPermissions(native.Checkout); err != nil {
			return err
		}
		return cli.settingsService().CheckPreparedGit(ctx, native.Checkout, native.ExpectedHead, native.Remote, native.RemoteURL)
	}
	execution.run = func(ctx context.Context, copyCLI *CLI) (configsync.Plan, error) {
		native.Preview = execution.current
		return copyCLI.settingsService().Pull(ctx, native)
	}
	if materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	return nil
}

func (prepared *preparedCommand) prepareConfigPush(ctx context.Context, request settings.PushRequest) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	release := cli.settingsService().ShareRegisteredGit(ctx, loaded, true)
	native, err := cli.settingsService().PreparePush(ctx, loaded, request)
	if err != nil {
		release()
		return err
	}
	prepared.closeResource = func() error { native.Cleanup(); release(); return nil }
	if len(request.Authoring) != 0 && (native.CreatedCommit || native.Preview.NeedsApply()) {
		if err := cli.settingsService().CheckResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return err
		}
	}
	checkout := "advance registered checkout to the approved configuration commit"
	var received []domain.OperationStep
	if native.Received != 0 {
		if received, err = cli.configReceivedSteps(ctx, loaded, native, request.Authoring); err != nil {
			return err
		}
		checkout = configReceiveConsequence(native, request.Authoring)
	}
	if len(request.Authoring) != 0 && native.CreatedCommit {
		checkout = cli.settingsService().WithEffect(checkout, loaded, request.Authoring)
	}
	execution := &configSyncExecution{approved: native.Preview, action: "config.sync.push", metadata: []domain.OperationStep{
		configSyncMetadata("checkout", "registered configuration checkout", native.ExpectedHead, native.Candidate, checkout, native.Candidate != native.ExpectedHead),
		configSyncMetadata("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.RepairPermissions),
		configSyncMetadata("upstream", "registered configuration upstream", "fingerprint:"+appoperation.StateDigest(native.ExpectedRemote), "fingerprint:"+appoperation.StateDigest(native.Candidate), "push HEAD to exact upstream without force", native.PushRequired),
	}}
	execution.metadata = append(received, execution.metadata...)
	if len(native.SSHCleanupPaths) != 0 {
		execution.metadata = append(execution.metadata, configSyncMetadata("legacy-ssh", "selected owner's versioned SSH settings",
			"legacy SSH_PORT assignments", "local-only SSH_PORT; tracked definitions retained",
			"remove SSH_PORT from "+strings.Join(native.SSHCleanupPaths, ", ")+"; preserve local ports, unrelated settings and other owners", true))
	}
	guard, err := cli.settingsService().RegistrationGuard(loaded)
	if err != nil {
		return err
	}
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		state := cli.settingsService().InspectGit(ctx, native.Checkout)
		if state.Problem != nil || state.Worktree != "clean" || state.Branch != native.Branch || state.Upstream != native.Upstream {
			return fmt.Errorf("%w: registered checkout or upstream changed after preview", domain.ErrPlanStale)
		}
		if err := execution.refreshCheckoutPermissions(native.Checkout); err != nil {
			return err
		}
		if err := cli.settingsService().CheckResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return err
		}
		return cli.settingsService().CheckPreparedGit(ctx, native.Checkout, native.ExpectedHead, native.Remote, native.RemoteURL)
	}
	execution.run = func(ctx context.Context, copyCLI *CLI) (configsync.Plan, error) {
		unlock := func() {}
		if len(request.Authoring) != 0 && request.Authoring[0].Scope == config.ScopeYard {
			var err error
			unlock, err = lockIntegrationYard(ctx, loaded)
			if err != nil {
				return configsync.Plan{}, err
			}
		}
		defer unlock()
		if err := cli.settingsService().CheckResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return configsync.Plan{}, err
		}
		native.Preview = execution.current
		plan, err := copyCLI.settingsService().AdvanceCheckout(ctx, native)
		if err != nil {
			return plan, err
		}
		if err := plan.VerifyPublished(); err != nil {
			return plan, err
		}
		if err := execution.consumers.apply(ctx, copyCLI, loaded, plan, copyCLI.options.Stdout); err != nil {
			return plan, err
		}
		if native.PushRequired {
			head, err := copyCLI.settingsService().GitOutput(ctx, native.Checkout, "rev-parse", "--verify", "HEAD")
			if err != nil || strings.TrimSpace(head) != plan.SourceCommit {
				return plan, fmt.Errorf("%w: checkout changed before push", domain.ErrPlanStale)
			}
			if err := copyCLI.settingsService().CheckPushTarget(ctx, native.Checkout, native.Remote, native.RemoteURL); err != nil {
				return plan, err
			}
			if err := copyCLI.settingsService().GitRun(ctx, native.Checkout, "push", "--porcelain", "--", native.Remote, plan.SourceCommit+":refs/heads/"+native.RemoteBranch); err != nil {
				return plan, fmt.Errorf("push failed without force: %w; local checkout remains ahead and can be retried with %s config sync push", err, copyCLI.options.Program)
			}
		}
		execution.consumersApplied = true
		if native.Received != 0 {
			fmt.Fprintf(copyCLI.options.Stdout, "config sync push: received %s\n", settings.CommitCount(native.Received))
		}
		if native.Received == 0 || native.PushRequired {
			fmt.Fprintf(copyCLI.options.Stdout, "config sync push: pushed %s\n", plan.SourceCommit)
		}
		return plan, nil
	}
	if request.Materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	if len(request.Authoring) != 0 {
		prepared.setGateSubject(configAuthoringSubject(loaded.Context.YardName, request.Authoring))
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

func (prepared *preparedCommand) prepareConfigConnect(ctx context.Context, arguments []string) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	request, err := cli.parseConfigSourceConnect(arguments)
	if err != nil {
		return fmt.Errorf("%w: %v", errConfigUsage, err)
	}
	native, err := cli.settingsService().PrepareConnect(ctx, loaded, request)
	if err != nil {
		return err
	}
	prepared.closeResource = func() error { native.Cleanup(); return nil }
	upstream := "native upstream baseline"
	if native.InitialPush {
		upstream = "fingerprint:" + appoperation.StateDigest(native.InitialCommit)
	}
	execution := &configSyncExecution{approved: native.Preview, action: "config.sync.connect", metadata: []domain.OperationStep{
		configSyncMetadata("checkout", "owner configuration checkout", "fingerprint:"+appoperation.StateDigest(native.Checkout), "fingerprint:"+appoperation.StateDigest(struct{ Checkout, Commit string }{native.Checkout, native.Preview.SourceCommit}), "install or initialize the prepared private Git checkout", native.NeedsClone || native.InitialCandidate != ""),
		configSyncMetadata("registration", "owner configuration source registration", "captured source registration", "fingerprint:"+appoperation.StateDigest(struct{ Origin, Checkout string }{native.Origin, native.Checkout}), "register the approved owner configuration source", native.NeedsRegister),
		configSyncMetadata("upstream", "configuration source upstream", "native upstream baseline", upstream, "push the initial approved configuration commit without force", native.InitialPush),
	}}
	guard, err := cli.settingsService().RegistrationGuard(loaded)
	if err != nil {
		return err
	}
	initialState := appoperation.StateDigest(cli.settingsService().InspectGit(ctx, native.Checkout))
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		if native.NeedsClone {
			if _, err := os.Lstat(native.Checkout); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: configuration checkout appeared after preview", domain.ErrPlanStale)
			}
		} else if initialState != appoperation.StateDigest(cli.settingsService().InspectGit(ctx, native.Checkout)) {
			return fmt.Errorf("%w: configuration checkout changed after preview", domain.ErrPlanStale)
		}
		return nil
	}
	execution.run = func(ctx context.Context, copyCLI *CLI) (configsync.Plan, error) {
		native.Preview = execution.current
		plan, err := copyCLI.settingsService().Connect(ctx, native)
		if err == nil {
			fmt.Fprintf(copyCLI.options.Stdout, "config sync: connected %s\n", native.Checkout)
		}
		return plan, err
	}
	if request.Materialize {
		if err := prepared.prepareConfigSyncConsumers(ctx, execution); err != nil {
			return err
		}
	}
	prepared.attachConfigSync(execution)
	return nil
}
