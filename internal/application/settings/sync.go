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
	return append(steps, execution.consumers.steps()...)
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

// Sync publishes an approved plan and refreshes its yards. before are the local
// yards as they were configured until then.
func (service *Service) Sync(ctx context.Context, execution *SyncPlan, loaded config.Loaded, approvedSteps []domain.OperationStep, output io.Writer) (applied configsync.Plan, before map[string]config.Loaded, err error) {
	if execution.guard != nil {
		if err := execution.guard(ctx); err != nil {
			return configsync.Plan{}, nil, planStale(err)
		}
	}
	fresh, err := execution.Approved.Refresh()
	if err != nil {
		return configsync.Plan{}, nil, planStale(err)
	}
	execution.current = fresh
	if err := execution.consumers.refresh(ctx, service); err != nil {
		return configsync.Plan{}, nil, err
	}
	if err := domain.CheckOperationSteps(approvedSteps, execution.Steps()); err != nil {
		return configsync.Plan{}, nil, err
	}
	published := service.WithOutput(output)
	applied = fresh
	before, _ = service.LocalYards(loaded)
	if execution.Changed() {
		applied, err = execution.run(ctx, published)
		if err != nil {
			return configsync.Plan{}, nil, planStale(err)
		}
	}
	// Use the actual published checkout, not a private candidate, for the native
	// convergence check. This also verifies original no-ops without target writes.
	if err := applied.VerifyPublished(); err != nil {
		return configsync.Plan{}, nil, err
	}
	if applied.NeedsApply() {
		fmt.Fprintf(output, "config sync: applied generation %d\n", applied.Generation)
	} else {
		fmt.Fprintln(output, "config sync: already converged")
	}
	if !execution.consumersApplied {
		if err := execution.consumers.apply(ctx, published, loaded, applied); err != nil {
			return configsync.Plan{}, nil, err
		}
	}
	return applied, before, nil
}

// finishSyncPlan adds the yards that the plan refreshes after it published.
func (service *Service) finishSyncPlan(ctx context.Context, execution *SyncPlan, materialize bool) error {
	execution.current = execution.Approved
	if !materialize {
		return nil
	}
	return service.prepareConsumers(ctx, execution)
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
	return execution, service.finishSyncPlan(ctx, execution, materialize)
}

// PlanPull moves the registered checkout to its upstream and imports it.
func (service *Service) PlanPull(ctx context.Context, loaded config.Loaded, setAside, materialize bool) (execution *SyncPlan, err error) {
	release := service.ShareRegisteredGit(ctx, loaded, false)
	native, err := service.PreparePull(ctx, loaded, setAside)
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
	if native.FastForward || native.SetAside != "" {
		checkout = native.ExpectedRemote
	}
	var metadata []domain.OperationStep
	if native.SetAside != "" {
		consequence = "move the registered configuration checkout to the shared version " + checkout
		local := "fingerprint:" + operation.StateDigest(struct {
			Head  string
			Paths []GitPath
		}{native.ExpectedHead, native.State.Paths})
		metadata = append(metadata, SyncStep("set-aside", "local state of the configuration checkout", local,
			"set-aside/"+native.SetAside, native.SetAsideText()+"; nothing is deleted or sent", true))
	}
	execution.Approved, execution.Action = native.Preview, "config.sync.pull"
	execution.metadata = append(metadata,
		SyncStep("checkout", "registered configuration checkout", native.ExpectedHead, checkout, consequence, checkout != native.ExpectedHead),
		SyncStep("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.RepairPermissions),
	)
	guard, err := service.RegistrationGuard(loaded)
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
		return service.CheckPreparedGit(ctx, native.Checkout, native.ExpectedHead, native.Remote, native.RemoteURL)
	}
	execution.run = func(ctx context.Context, published *Service) (configsync.Plan, error) {
		native.Preview = execution.current
		return published.Pull(ctx, native)
	}
	return execution, service.finishSyncPlan(ctx, execution, materialize)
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
		if err := service.CheckResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return execution, err
		}
	}
	checkout := "advance registered checkout to the approved configuration commit"
	var received []domain.OperationStep
	if native.Received != 0 {
		if received, err = service.ReceivedSteps(ctx, loaded, native, request.Authoring); err != nil {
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
		SyncStep("permissions", "configuration checkout permissions", "native permission baseline", "operator-owned protected files", "remove group/world write permissions from the registered configuration checkout", native.RepairPermissions),
		SyncStep("upstream", "registered configuration upstream", "fingerprint:"+operation.StateDigest(native.ExpectedRemote), "fingerprint:"+operation.StateDigest(native.Candidate), "push HEAD to exact upstream without force", native.PushRequired),
	}
	execution.metadata = append(received, execution.metadata...)
	if len(native.SSHCleanupPaths) != 0 {
		execution.metadata = append(execution.metadata, SyncStep("legacy-ssh", "selected owner's versioned SSH settings",
			"legacy SSH_PORT assignments", "local-only SSH_PORT; tracked definitions retained",
			"remove SSH_PORT from "+strings.Join(native.SSHCleanupPaths, ", ")+"; preserve local ports, unrelated settings and other owners", true))
	}
	guard, err := service.RegistrationGuard(loaded)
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
		if err := service.CheckResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return err
		}
		return service.CheckPreparedGit(ctx, native.Checkout, native.ExpectedHead, native.Remote, native.RemoteURL)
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
		if err := service.CheckResourceChanges(ctx, loaded, request.Authoring); err != nil {
			return configsync.Plan{}, err
		}
		native.Preview = execution.current
		plan, err := published.AdvanceCheckout(ctx, native)
		if err != nil {
			return plan, err
		}
		if err := plan.VerifyPublished(); err != nil {
			return plan, err
		}
		if err := execution.consumers.apply(ctx, published, loaded, plan); err != nil {
			return plan, err
		}
		if native.PushRequired {
			head, err := published.GitOutput(ctx, native.Checkout, "rev-parse", "--verify", "HEAD")
			if err != nil || strings.TrimSpace(head) != plan.SourceCommit {
				return plan, fmt.Errorf("%w: checkout changed before push", domain.ErrPlanStale)
			}
			if err := published.CheckPushTarget(ctx, native.Checkout, native.Remote, native.RemoteURL); err != nil {
				return plan, err
			}
			if err := published.GitRun(ctx, native.Checkout, "push", "--porcelain", "--", native.Remote, plan.SourceCommit+":refs/heads/"+native.RemoteBranch); err != nil {
				return plan, fmt.Errorf("push failed without force: %w; local checkout remains ahead and can be retried with %s config sync push", err, published.Program)
			}
		}
		execution.consumersApplied = true
		if native.Received != 0 {
			fmt.Fprintf(published.Stdout, "config sync push: received %s\n", CommitCount(native.Received))
		}
		if native.Received == 0 || native.PushRequired {
			fmt.Fprintf(published.Stdout, "config sync push: pushed %s\n", plan.SourceCommit)
		}
		return plan, nil
	}
	return execution, service.finishSyncPlan(ctx, execution, request.Materialize)
}

// PlanConnect registers a Git source, clones it if needed and imports it.
func (service *Service) PlanConnect(ctx context.Context, loaded config.Loaded, request ConnectRequest) (execution *SyncPlan, err error) {
	native, err := service.PrepareConnect(ctx, loaded, request)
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
	if native.InitialPush {
		upstream = "fingerprint:" + operation.StateDigest(native.InitialCommit)
	}
	execution.Approved, execution.Action = native.Preview, "config.sync.connect"
	execution.metadata = []domain.OperationStep{
		SyncStep("checkout", "owner configuration checkout", "fingerprint:"+operation.StateDigest(native.Checkout), "fingerprint:"+operation.StateDigest(struct{ Checkout, Commit string }{native.Checkout, native.Preview.SourceCommit}), "install or initialize the prepared private Git checkout", native.NeedsClone || native.InitialCandidate != ""),
		SyncStep("registration", "owner configuration source registration", "captured source registration", "fingerprint:"+operation.StateDigest(struct{ Origin, Checkout string }{native.Origin, native.Checkout}), "register the approved owner configuration source", native.NeedsRegister),
		SyncStep("upstream", "configuration source upstream", "native upstream baseline", upstream, "push the initial approved configuration commit without force", native.InitialPush),
	}
	guard, err := service.RegistrationGuard(loaded)
	if err != nil {
		return execution, err
	}
	initialState := operation.StateDigest(service.InspectGit(ctx, native.Checkout))
	execution.guard = func(ctx context.Context) error {
		if err := guard(ctx); err != nil {
			return err
		}
		if native.NeedsClone {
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
	return execution, service.finishSyncPlan(ctx, execution, request.Materialize)
}

func receiveConsequence(native *PreparedPush, requests []Request) string {
	text := "receive " + CommitCount(native.Received)
	if !native.CreatedCommit {
		return text + "; they already contain your change"
	}
	if full := text + ", then save your change: " + GitAuthoringMessage(requests); len(full) <= domain.MaxOperationStepTextBytes {
		return full
	}
	return text + ", then save your change"
}
