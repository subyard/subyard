package settings

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
)

// SyncPlan is one prepared configuration sync: what it publishes, how it moves
// the checkout, and the yards it refreshes afterwards.
type SyncPlan struct {
	Approved, current configsync.Plan
	Action            domain.ActionID
	metadata          []domain.OperationStep
	consumers         *syncConsumers
	consumersApplied  bool
	effects           *hostEffects
	statements        []domain.OperationStep // what a pull means for each local yard
	cleanup           func()
	guard             func(context.Context) error
	run               func(context.Context, *Service) (configsync.Plan, error)
}

// Close removes the private checkouts of the plan and its shared SSH connection.
func (execution *SyncPlan) Close() error {
	if execution.cleanup != nil {
		execution.cleanup()
	}
	return nil
}

// Yards are the yards that the plan refreshes.
func (execution *SyncPlan) Yards() []string { return execution.consumers.yards() }

// SyncStep shows a skipped step with one state: nothing changes there,
// so the observed state is the desired one.
func SyncStep(id, target, before, desired, consequence string, changed bool) domain.OperationStep {
	decision := domain.StepApply
	if !changed {
		decision, before = domain.StepSkip, desired
	}
	return domain.OperationStep{ID: "config.sync." + id, Target: target, Observed: before, Desired: desired, Decision: decision,
		Preconditions: []string{"native source registration, checkout and exact upstream remain captured"}, Verify: "read native registration and checkout facts against the approved target", Consequence: consequence}
}

func (execution *SyncPlan) refreshCheckoutPermissions(checkout string) error {
	needsRepair, err := CheckoutPermissions(checkout, false)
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

func (execution *SyncPlan) Steps() []domain.OperationStep {
	steps := append(domain.CloneOperationSteps(execution.metadata), execution.current.OperationSteps(execution.Approved)...)
	return append(append(steps, execution.consumers.steps()...), execution.statements...)
}

func (execution *SyncPlan) Changed() bool {
	for _, step := range execution.Steps() {
		if step.Decision != domain.StepSkip {
			return true
		}
	}
	return false
}

func planStale(err error) error {
	if errors.Is(err, configsync.ErrPlanStale) {
		return fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
	}
	return err
}

// Sync publishes an approved plan, refreshes its yards and names what is left to do.
func (service *Service) Sync(ctx context.Context, execution *SyncPlan, loaded config.Loaded, approvedSteps []domain.OperationStep, output io.Writer) error {
	if execution.guard != nil {
		if err := execution.guard(ctx); err != nil {
			return planStale(err)
		}
	}
	fresh, err := execution.Approved.Refresh()
	if err != nil {
		return planStale(err)
	}
	execution.current = fresh
	if err := execution.consumers.refresh(ctx, service); err != nil {
		return err
	}
	if err := domain.CheckOperationSteps(approvedSteps, execution.Steps()); err != nil {
		return err
	}
	published := service.WithOutput(output)
	applied := fresh
	if execution.Changed() {
		applied, err = execution.run(ctx, published)
		if err != nil {
			return planStale(err)
		}
	}
	// Use the actual published checkout, not a private candidate, for the native
	// convergence check. This also verifies original no-ops without target writes.
	if err := applied.VerifyPublished(); err != nil {
		return err
	}
	if applied.NeedsApply() {
		fmt.Fprintf(output, "config sync: applied generation %d\n", applied.Generation)
	} else {
		fmt.Fprintln(output, "config sync: already converged")
	}
	if !execution.consumersApplied {
		if err := execution.consumers.apply(ctx, published, loaded, applied); err != nil {
			return fmt.Errorf("%w; the settings are published on this host; retry its yards with %s config apply --all-local", err, service.Program)
		}
	}
	execution.effects.writeNextActions(output)
	return nil
}

// finishSyncPlan adds the yards that the plan refreshes after it published.
func (service *Service) finishSyncPlan(ctx context.Context, loaded config.Loaded, execution *SyncPlan, materialize bool) error {
	execution.current = execution.Approved
	if materialize {
		if err := service.prepareConsumers(ctx, execution); err != nil {
			return err
		}
	}
	var err error
	execution.effects, err = service.hostEffects(execution, loaded)
	return err
}

// describePull adds to a pull the commits and settings it receives and one
// statement for each local yard, as far as the plan has room for them.
func (service *Service) describePull(ctx context.Context, loaded config.Loaded, execution *SyncPlan, native *preparedPull) error {
	service.observe(ctx, execution.effects, execution.consumers)
	execution.statements = fitSteps(execution.effects.steps(), domain.MaxOperationSteps-len(execution.Steps()), "config.yards.more", "statements about local yards")
	if native.candidate.behind == 0 {
		return ctx.Err()
	}
	received, err := service.ReceivedSteps(ctx, loaded, Received{Checkout: native.candidate.Checkout, HostID: execution.Approved.HostID,
		Head: native.ExpectedHead, Upstream: native.ExpectedRemote, Commits: native.candidate.behind, Partial: true}, nil)
	if err != nil {
		received = []domain.OperationStep{SyncStep("receive.more", "upstream commits", "", commitCount(native.candidate.behind)+"; their content cannot be listed", "receive the upstream commits", false)}
	}
	execution.metadata = append(execution.metadata, fitSteps(received, domain.MaxOperationSteps-len(execution.Steps()), "config.sync.receive.rest", "received commits and settings")...)
	return ctx.Err()
}

// PlanSync imports a configuration checkout.
func (service *Service) PlanSync(ctx context.Context, loaded config.Loaded, source string, adopt, materialize bool) (execution *SyncPlan, err error) {
	options := configsync.Options{SourceRoot: source, ConfigHome: loaded.Context.Paths.ConfigHome, RepositoryRoot: service.RepositoryRoot,
		OperatorHome: loaded.Context.Paths.OperatorHome, Environment: service.Environment, FileSettings: config.SyncableFileMappings(loaded), Adopt: adopt, YardInUse: service.YardInUse(loaded)}
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		return execution, err
	}
	execution = &SyncPlan{Approved: plan, Action: "config.sync"}
	execution.run = func(context.Context, *Service) (configsync.Plan, error) {
		return execution.current, configsync.Apply(execution.current)
	}
	return execution, service.finishSyncPlan(ctx, loaded, execution, materialize)
}

// PlanPull moves the registered checkout to its upstream and imports it.
func (service *Service) PlanPull(ctx context.Context, loaded config.Loaded, setAside, materialize bool) (execution *SyncPlan, err error) {
	release := service.ShareRegisteredGit(ctx, loaded, false)
	native, err := service.preparePull(ctx, loaded, setAside)
	if err != nil {
		release()
		return execution, err
	}
	execution = &SyncPlan{cleanup: func() { native.Cleanup(); release() }}
	defer func() {
		if err != nil {
			_ = execution.Close()
			execution = nil
		}
	}()
	// A checkout that is only ahead of its upstream stays at its own commit.
	checkout, consequence := native.ExpectedHead, "fast-forward the registered configuration checkout"
	if native.fastForward || native.setAside != "" {
		checkout = native.ExpectedRemote
	}
	var metadata []domain.OperationStep
	if native.setAside != "" {
		consequence = "move the registered configuration checkout to the shared version " + checkout
		local := "fingerprint:" + operation.StateDigest(struct {
			Head  string
			Paths []GitPath
		}{native.ExpectedHead, native.State.Paths})
		metadata = append(metadata, SyncStep("set-aside", "local state of the configuration checkout", local,
			"set-aside/"+native.setAside, native.setAsideText()+"; nothing is deleted or sent", true))
	}
	execution.Approved, execution.Action = native.Preview, "config.sync.pull"
	execution.metadata = append(metadata,
		SyncStep("checkout", "registered configuration checkout", native.ExpectedHead, checkout, consequence, checkout != native.ExpectedHead),
		SyncStep("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.repairPermissions),
	)
	guard, err := service.registrationGuard(loaded)
	if err != nil {
		return execution, err
	}
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		state := service.InspectGit(ctx, native.Checkout)
		if state.Problem != nil || !slices.Equal(state.Paths, native.State.Paths) || state.Branch != native.State.Branch || state.Upstream != native.State.Upstream {
			return fmt.Errorf("%w: registered checkout changed after preview", domain.ErrPlanStale)
		}
		if err := execution.refreshCheckoutPermissions(native.Checkout); err != nil {
			return err
		}
		return service.checkPreparedGit(ctx, native.Checkout, native.ExpectedHead, native.Remote, native.RemoteURL)
	}
	execution.run = func(ctx context.Context, published *Service) (configsync.Plan, error) {
		native.Preview = execution.current
		return published.Pull(ctx, native)
	}
	if err := service.finishSyncPlan(ctx, loaded, execution, materialize); err != nil {
		return execution, err
	}
	return execution, service.describePull(ctx, loaded, execution, native)
}

// PlanPush commits the requested changes, imports the result and pushes it.
func (service *Service) PlanPush(ctx context.Context, loaded config.Loaded, request PushRequest) (execution *SyncPlan, err error) {
	release := service.ShareRegisteredGit(ctx, loaded, true)
	native, err := service.PreparePush(ctx, loaded, request)
	if err != nil {
		release()
		return execution, err
	}
	execution = &SyncPlan{cleanup: func() { native.Cleanup(); release() }}
	defer func() {
		if err != nil {
			_ = execution.Close()
			execution = nil
		}
	}()
	if len(request.Authoring) != 0 && (native.CreatedCommit || native.Preview.NeedsApply()) {
		if err := service.checkResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return execution, err
		}
	}
	checkout := "advance registered checkout to the approved configuration commit"
	var received []domain.OperationStep
	if native.Received != 0 {
		if received, err = service.ReceivedSteps(ctx, loaded, Received{Checkout: native.Repository.Checkout, HostID: native.Preview.HostID,
			Head: native.ExpectedHead, Upstream: native.ExpectedRemote, Commits: native.Received}, request.Authoring); err != nil {
			return execution, err
		}
		checkout = receiveConsequence(native, request.Authoring)
	}
	if len(request.Authoring) != 0 && native.CreatedCommit {
		checkout = service.WithEffect(checkout, loaded, request.Authoring)
	}
	execution.Approved, execution.Action = native.Preview, "config.sync.push"
	execution.metadata = []domain.OperationStep{
		SyncStep("checkout", "registered configuration checkout", native.ExpectedHead, native.Candidate, checkout, native.Candidate != native.ExpectedHead),
		SyncStep("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.repairPermissions),
		SyncStep("upstream", "registered configuration upstream", "fingerprint:"+operation.StateDigest(native.ExpectedRemote), "fingerprint:"+operation.StateDigest(native.Candidate), "push HEAD to exact upstream without force", native.pushRequired),
	}
	execution.metadata = append(received, execution.metadata...)
	if len(native.sshCleanupPaths) != 0 {
		execution.metadata = append(execution.metadata, SyncStep("legacy-ssh", "selected owner's versioned SSH settings",
			"legacy SSH_PORT assignments", "local-only SSH_PORT; tracked definitions retained",
			"remove SSH_PORT from "+strings.Join(native.sshCleanupPaths, ", ")+"; preserve local ports, unrelated settings and other owners", true))
	}
	guard, err := service.registrationGuard(loaded)
	if err != nil {
		return execution, err
	}
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		state := service.InspectGit(ctx, native.Checkout)
		if state.Problem != nil || state.Worktree != "clean" || state.Branch != native.Branch || state.Upstream != native.Upstream {
			return fmt.Errorf("%w: registered checkout or upstream changed after preview", domain.ErrPlanStale)
		}
		if err := execution.refreshCheckoutPermissions(native.Checkout); err != nil {
			return err
		}
		if err := service.checkResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return err
		}
		return service.checkPreparedGit(ctx, native.Checkout, native.ExpectedHead, native.Remote, native.RemoteURL)
	}
	execution.run = func(ctx context.Context, published *Service) (configsync.Plan, error) {
		unlock := func() {}
		if len(request.Authoring) != 0 && request.Authoring[0].Scope == config.ScopeYard {
			var err error
			unlock, err = service.Hold(ctx, loaded)
			if err != nil {
				return configsync.Plan{}, err
			}
		}
		defer unlock()
		if err := service.checkResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return configsync.Plan{}, err
		}
		native.Preview = execution.current
		plan, err := published.advanceCheckout(ctx, native)
		if err != nil {
			return plan, err
		}
		if err := plan.VerifyPublished(); err != nil {
			return plan, err
		}
		if err := execution.consumers.apply(ctx, published, loaded, plan); err != nil {
			return plan, err
		}
		if native.pushRequired {
			head, err := published.gitOutput(ctx, native.Checkout, "rev-parse", "--verify", "HEAD")
			if err != nil || strings.TrimSpace(head) != plan.SourceCommit {
				return plan, fmt.Errorf("%w: checkout changed before push", domain.ErrPlanStale)
			}
			if err := published.checkPushTarget(ctx, native.Checkout, native.Remote, native.RemoteURL); err != nil {
				return plan, err
			}
			if err := published.gitRun(ctx, native.Checkout, "push", "--porcelain", "--", native.Remote, plan.SourceCommit+":refs/heads/"+native.remoteBranch); err != nil {
				return plan, fmt.Errorf("push failed without force: %w; local checkout remains ahead and can be retried with %s config sync push", err, published.Program)
			}
		}
		execution.consumersApplied = true
		if native.Received != 0 {
			fmt.Fprintf(published.Stdout, "config sync push: received %s\n", commitCount(native.Received))
		}
		if native.Received == 0 || native.pushRequired {
			fmt.Fprintf(published.Stdout, "config sync push: pushed %s\n", plan.SourceCommit)
		}
		return plan, nil
	}
	return execution, service.finishSyncPlan(ctx, loaded, execution, request.Materialize)
}

// PlanConnect registers a Git source, clones it if needed and imports it.
func (service *Service) PlanConnect(ctx context.Context, loaded config.Loaded, request ConnectRequest) (execution *SyncPlan, err error) {
	native, err := service.prepareConnect(ctx, loaded, request)
	if err != nil {
		return execution, err
	}
	execution = &SyncPlan{cleanup: func() { native.Cleanup() }}
	defer func() {
		if err != nil {
			_ = execution.Close()
			execution = nil
		}
	}()
	upstream := "native upstream baseline"
	if native.initialPush {
		upstream = "fingerprint:" + operation.StateDigest(native.initialCommit)
	}
	execution.Approved, execution.Action = native.Preview, "config.sync.connect"
	execution.metadata = []domain.OperationStep{
		SyncStep("checkout", "owner configuration checkout", "fingerprint:"+operation.StateDigest(native.Checkout), "fingerprint:"+operation.StateDigest(struct{ Checkout, Commit string }{native.Checkout, native.Preview.SourceCommit}), "install or initialize the prepared private Git checkout", native.needsClone || native.initialCandidate != ""),
		SyncStep("registration", "owner configuration source registration", "captured source registration", "fingerprint:"+operation.StateDigest(struct{ Origin, Checkout string }{native.Origin, native.Checkout}), "register the approved owner configuration source", native.needsRegister),
		SyncStep("upstream", "configuration source upstream", "native upstream baseline", upstream, "push the initial approved configuration commit without force", native.initialPush),
	}
	guard, err := service.registrationGuard(loaded)
	if err != nil {
		return execution, err
	}
	initialState := operation.StateDigest(service.InspectGit(ctx, native.Checkout))
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		if native.needsClone {
			if _, err := os.Lstat(native.Checkout); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: configuration checkout appeared after preview", domain.ErrPlanStale)
			}
		} else if initialState != operation.StateDigest(service.InspectGit(ctx, native.Checkout)) {
			return fmt.Errorf("%w: configuration checkout changed after preview", domain.ErrPlanStale)
		}
		return nil
	}
	execution.run = func(ctx context.Context, published *Service) (configsync.Plan, error) {
		native.Preview = execution.current
		plan, err := published.Connect(ctx, native)
		if err == nil {
			fmt.Fprintf(published.Stdout, "config sync: connected %s\n", native.Checkout)
		}
		return plan, err
	}
	return execution, service.finishSyncPlan(ctx, loaded, execution, request.Materialize)
}

func receiveConsequence(native *PreparedPush, requests []Request) string {
	text := "receive " + commitCount(native.Received)
	if !native.CreatedCommit {
		return text + "; they already contain your change"
	}
	if full := text + ", then save your change: " + GitAuthoringMessage(requests); len(full) <= domain.MaxOperationStepTextBytes {
		return full
	}
	return text + ", then save your change"
}
