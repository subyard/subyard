package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Subyard/Subyard/internal/application/lifecycle"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/application/readiness"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/cli/grammar"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/adapters/remotecontrol"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/cleanup"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// coreCommandBehavior binds a family's Traits to its preparation and physical
// leaves. User-facing metadata continues to come from the command manifest.
type coreCommandBehavior struct {
	prepare        func(*preparedCommand, context.Context, *setup.Draft) error
	shellActions   func(string) map[string]map[string]ports.AdapterAction
	nonRPCReason   string
	prepareExit    int
	prepareRPCCode rpc.ErrorCode
}

func coreBehavior(family command.Family) coreCommandBehavior {
	traits := family.Traits()
	behavior := coreCommandBehavior{prepare: familyPreparation(family), shellActions: familyShellActions(family),
		nonRPCReason: traits.NonRPC, prepareExit: 2, prepareRPCCode: rpc.CodeInvalidParams}
	switch traits.PrepareFailure {
	case command.PrepareRefused:
		behavior.prepareExit = 1
	case command.PreparePlanFailed:
		behavior.prepareExit, behavior.prepareRPCCode = 1, rpc.CodePlanFailed
	}
	return behavior
}

// familyPreparation is the prepare of each family whose Traits are prepared.
func familyPreparation(family command.Family) func(*preparedCommand, context.Context, *setup.Draft) error {
	switch family {
	case command.FamilyAccess:
		return (*preparedCommand).prepareAccess
	case command.FamilyClientProjects:
		return (*preparedCommand).prepareClientProjects
	case command.FamilyProfile:
		return (*preparedCommand).prepareProfile
	case command.FamilyIntegration:
		return (*preparedCommand).prepareIntegration
	case command.FamilyInit:
		return (*preparedCommand).prepareInit
	case command.FamilyLifecycle:
		return (*preparedCommand).prepareLifecycle
	case command.FamilyCleanup:
		return (*preparedCommand).prepareCleanup
	case command.FamilyProvision:
		return (*preparedCommand).prepareProvision
	case command.FamilyService:
		return (*preparedCommand).prepareService
	case command.FamilyTestVMs:
		return (*preparedCommand).prepareTestVMs
	case command.FamilyTeardown:
		return (*preparedCommand).prepareTeardown
	case command.FamilyProject, command.FamilyProjectEnv:
		return (*preparedCommand).prepareProject
	case command.FamilyRemote:
		return (*preparedCommand).prepareRemote
	case command.FamilyUpdate:
		return (*preparedCommand).prepareUpdate
	case command.FamilyCurrentMigration:
		return (*preparedCommand).prepareCurrentMigration
	case command.FamilyKeys:
		return (*preparedCommand).prepareKeys
	case command.FamilyConfig:
		return (*preparedCommand).prepareConfig
	case command.FamilyHost:
		return (*preparedCommand).prepareHost
	case command.FamilyNetwork:
		return (*preparedCommand).prepareNetwork
	case command.FamilySSHAgent:
		return (*preparedCommand).prepareSSHAgentLock
	case command.FamilyResourceVerb:
		return (*preparedCommand).prepareResourceInvocation
	}
	return nil
}

// familyShellActions are the physical leaves a prepared family may run.
func familyShellActions(family command.Family) func(string) map[string]map[string]ports.AdapterAction {
	switch family {
	case command.FamilyLifecycle, command.FamilyService:
		return lifecycleShellActions
	case command.FamilyProvision:
		return func(root string) map[string]map[string]ports.AdapterAction {
			actions := lifecycleShellActions(root)
			actions["provision"] = map[string]ports.AdapterAction{
				"profile":       {Path: filepath.Join(root, "scripts/provision-profile.sh"), Direct: true, Refusals: true, Timeout: 45 * time.Minute},
				"profile-check": {Path: filepath.Join(root, "scripts/provision-profile.sh"), Direct: true, Capture: true},
			}
			return actions
		}
	case command.FamilyTestVMs:
		return func(root string) map[string]map[string]ports.AdapterAction {
			path := filepath.Join(root, "scripts/e2e-lab/invoke.sh")
			return map[string]map[string]ports.AdapterAction{"test-vms": {
				"up": {Path: path, Direct: true}, "status": {Path: path, Direct: true, Capture: true},
				"down": {Path: path, Direct: true}, "revoke": {Path: path, Direct: true},
				"recover": {Path: path, Direct: true},
				"refresh": {Path: path, Direct: true, Timeout: 75 * time.Minute}, "retire-legacy": {Path: path, Direct: true},
			}}
		}
	case command.FamilyTeardown:
		return func(root string) map[string]map[string]ports.AdapterAction {
			actions := map[string]ports.AdapterAction{}
			for _, phase := range []string{"apply", "prepare-lock", "check-sessions", "check-profiles", "remove-shared", "converge-egress", "remove-files", "stop-services"} {
				actions[phase] = ports.AdapterAction{Path: filepath.Join(root, "scripts/teardown-physical.sh"), Direct: true}
			}
			return map[string]map[string]ports.AdapterAction{"teardown": actions}
		}
	}
	return nil
}

func unsupportedFamily(family command.Family) error {
	return fmt.Errorf("unsupported core handler %q", family)
}

// validateFamilyBindings refuses a family whose Traits and preparation disagree.
func validateFamilyBindings() error {
	for _, family := range command.Families() {
		if prepared := familyPreparation(family) != nil; prepared != family.Traits().Prepared {
			return unsupportedFamily(family)
		}
	}
	return nil
}

func lifecycleShellActions(root string) map[string]map[string]ports.AdapterAction {
	path := filepath.Join(root, "scripts", "lifecycle-guard.sh")
	return map[string]map[string]ports.AdapterAction{"lifecycle": {
		"start": {Path: path, Direct: true},
		"stop":  {Path: path, Direct: true, ExitErrors: map[int]error{79: domain.ErrYardSSHActive}},
	}}
}

type prepareCommandRequest struct {
	Loaded           config.Loaded
	Definition       command.Definition
	Arguments        []string
	ExplicitYard     bool
	ReadOnly         bool
	InteractiveSetup bool
	Bootstrap        *setup.Draft
	// StatePrivilege makes the plan say whether it uses root on the host.
	StatePrivilege bool
	Input          *protectedInput // the value of a keys operation, when no standard input carries it
	// OnResolved lets the direct boundary audit canonical inputs before assessment.
	OnResolved func(config.Loaded, []string)
}

type commandAssessment func(context.Context) (domain.ActionID, domain.ActionDelta, error)

// A prepared command owns one execution closure and its captured typed state.
// Project admission is shared lifecycle state, not a second execution variant.
type preparedCommand struct {
	// serviceChild is the init or teardown a service lifecycle command runs.
	serviceChild     bool
	CLI              *CLI
	Definition       command.Definition
	Arguments        []string
	Loaded           config.Loaded
	Plan             domain.OperationPlan
	exactState       string
	input            *protectedInput
	ownerPlan        bool
	interactiveSetup bool
	Project          *projects.Execution
	release          *releaseExecution
	policy           domain.CommandPolicy
	assess           commandAssessment
	refresh          commandAssessment
	initExecution    *setup.Execution
	initFacts        string
	steps            func() []domain.OperationStep
	stepsComplete    bool
	statePrivilege   bool
	rootSteps        func(context.Context) []setup.RootStep // nil: the plan does not state its root steps
	ownConsequences  bool                                   // The plan lists every assessed consequence, not one per step.
	execute          func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error)
	closeResource    func() error
	preview          func()
	readiness        func() // configuration state rendered with the plan
	displayOnly      func()
	displayErr       error // fails the command after displayOnly
	printResult      func(domain.AdapterResult)
	remoteArguments  func([]string) ([]string, error)
	executeNoOp      bool
	lifecycle        *appoperation.Lifecycle
	ownerAdmission   ownerWriteAdmission
	remotePhased     bool
	// profileFollowup offers pending profile provisioning after success.
	profileFollowup *releaseExecution
	pendingInit     *pendingInitPlan
	// admission is how this command passed the release gate; subject is what
	// its prepare declared to the gate. Only the gate methods read them.
	gateRecord   *gateAdmission
	gateDeclared *releasegate.Subject
	// gatePlanned is what Execute compares under the owner barrier: the repair
	// an RPC plan was made under, or the history a protected input was admitted on.
	gatePlanned *gateAdmission
	// gateSkip are the optional actions its early verdict left out; repairing
	// is set by Execute's binding decision for a repair.
	gateSkip  []string
	repairing bool
	// sessionRelease refuses an RPC session that outlived its release; Execute
	// asks it under the owner barrier, which a release switch also holds.
	sessionRelease func() error
}

// Both prepared commands and early source recovery capture these read-only
// facts before consent, then share the same owner barrier before any lock writer.
type ownerWriteAdmission struct {
	home       string
	generation []uninstall.Tree
	epoch      uint64
	err        error
}

func captureOwnerWriteAdmission(loaded config.Loaded, repositoryRoot string) (ownerWriteAdmission, error) {
	admission := ownerWriteAdmission{home: loaded.Context.Paths.DataHome}
	var err error
	admission.epoch, err = uninstall.ReadOwnerEpoch(admission.home)
	if err != nil {
		return admission, err
	}
	for _, path := range []string{admission.home, loaded.Context.Paths.ConfigHome, repositoryRoot} {
		if path == "" {
			continue
		}
		tree, err := uninstall.CaptureRoot(path)
		if err != nil {
			return admission, err
		}
		admission.generation = append(admission.generation, tree)
	}
	return admission, nil
}

// Unprepared native writers retain the first generation observed by this
// command, including startup recovery; later callbacks cannot adopt a new install.
func (cli *CLI) originalOwnerWrite(loaded config.Loaded) (ownerWriteAdmission, error) {
	cli.initializeOwnerAdmission()
	cli.ownerAdmissionMutex.Lock()
	defer cli.ownerAdmissionMutex.Unlock()
	if cli.ownerAdmission == nil {
		var contextErr error
		if loaded.Context.Paths.ConfigHome == "" {
			if operator := firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]); operator != "" {
				loaded.Context.Paths.ConfigHome, contextErr = config.ResolveConfigHome(operator, cli.env)
			}
		}
		admission, err := captureOwnerWriteAdmission(loaded, cli.options.RepositoryRoot)
		admission.err = errors.Join(contextErr, err)
		cli.ownerAdmission = &admission
	}
	if cli.ownerAdmission.home != loaded.Context.Paths.DataHome {
		return ownerWriteAdmission{}, domain.ErrPlanStale
	}
	original := *cli.ownerAdmission
	original.generation = append([]uninstall.Tree{}, original.generation...)
	return original, original.err
}

func (cli *CLI) admitOwnerWrite(ctx context.Context, loaded config.Loaded) (func(), error) {
	admission, err := cli.originalOwnerWrite(loaded)
	if err != nil {
		return nil, err
	}
	return cli.acquireOwnerMutation(ctx, admission, false, true)
}

func (cli *CLI) acquireOwnerMutation(ctx context.Context, admission ownerWriteAdmission, recovery, established bool) (func(), error) {
	cli.initializeOwnerAdmission()
	if cli.ownerMutationLock != nil {
		borrowed, err := uninstall.BorrowOwnerLock(admission.home)
		if err != nil {
			return nil, err
		}
		if borrowed == nil {
			return nil, errors.New("owner mutation barrier is no longer held")
		}
		defer borrowed.Close()
		actual, err := borrowed.Stat()
		current, statErr := os.Lstat(cli.ownerMutationLock.Path)
		if err != nil || statErr != nil || cli.ownerMutationLock.Path != uninstall.OwnerLockPath(admission.home) || !os.SameFile(actual, current) {
			return nil, domain.ErrPlanStale
		}
		if err := uninstall.CheckOwnerLockIdentity(*cli.ownerMutationLock); err != nil {
			return nil, err
		}
		return func() {}, uninstall.Admit(admission.home, admission.generation, admission.epoch, recovery, established)
	}
	lock, unlock, err := uninstall.OwnerLock(ctx, admission.home, cli.ownerMutationLockExpected)
	if err != nil {
		return nil, err
	}
	// A free lock is taken without a look at ctx, also just after a wait for it.
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, err
	}
	if err := uninstall.Admit(admission.home, admission.generation, admission.epoch, recovery, established); err != nil {
		unlock()
		return nil, err
	}
	cli.ownerMutationLock = &lock
	return func() {
		for _, root := range admission.generation {
			if root.Path == admission.home && len(root.Entries) == 0 {
				if created, err := uninstall.CaptureRoot(admission.home); err == nil {
					cli.ownerAdmissionMutex.Lock()
					cli.acceptOwnerHomePublication(admission.home, admission.epoch, created)
					cli.ownerAdmissionMutex.Unlock()
				}
			}
		}
		cli.ownerMutationLock = nil
		unlock()
	}, nil
}

func (cli *CLI) prepareCommand(ctx context.Context, request prepareCommandRequest) (_ *preparedCommand, err error) {
	if request.Definition.Family != command.FamilyCleanup && !request.ReadOnly {
		if err := cleanup.CheckPending(request.Loaded.Context); err != nil {
			return nil, err
		}
	}
	if request.Definition.Family == command.FamilyTeardown {
		execution, parseErr := prepareTeardownExecution(request.Arguments)
		if parseErr != nil {
			return nil, domain.UsageError{Cause: parseErr}
		}
		if execution.Full && request.Loaded.Context.AccessKind != domain.AccessLocal {
			return nil, errors.New("--full must run locally on the owner host; remote operation plans cannot authorize full uninstall")
		}
	}
	if request.Definition.Family == command.FamilyNone {
		return nil, unsupportedFamily(request.Definition.Family)
	}
	behavior := coreBehavior(request.Definition.Family)
	if behavior.prepare == nil {
		return nil, fmt.Errorf("command has no prepared execution: %s", behavior.nonRPCReason)
	}
	if request.Definition.Family == command.FamilyService && request.Loaded.Context.AccessKind == domain.AccessLocal {
		target, resolveErr := cli.selectServiceInvocation(ctx, request.Definition, request.Arguments)
		if resolveErr != nil {
			return nil, resolveErr
		}
		request.Loaded, request.Bootstrap, err = cli.loadServiceContext(target.yard, request.Arguments)
		if err != nil {
			return nil, err
		}
	}
	if request.Definition.Family == command.FamilyTestVMs && request.Loaded.Context.AccessKind == domain.AccessLocal && !cli.releaseTransitionChild {
		// The admission selected the service.
		if cli.serviceSelection == nil {
			return nil, errors.New("selected service is unavailable")
		}
		request.Loaded, err = cli.loadServiceYard(cli.serviceSelection.Record.Yard)
		if err != nil {
			return nil, err
		}
	}
	cli.ensureOperationID()
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: cli, Definition: request.Definition,
		Arguments: slices.Clone(request.Arguments), Loaded: request.Loaded, input: request.Input, interactiveSetup: request.InteractiveSetup && !request.ReadOnly, statePrivilege: request.StatePrivilege}
	defer func() {
		if err != nil {
			err = errors.Join(err, prepared.Close())
		} else {
			prepared.seal()
		}
	}()
	prepared.Project, err = cli.prepareProjectExecution(ctx, prepared.Loaded, prepared.Definition,
		prepared.Arguments, request.ExplicitYard, request.ReadOnly)
	if err != nil {
		return nil, &appoperation.PreparationError{Phase: "project", Err: err}
	}
	if prepared.Project != nil {
		prepared.Loaded = prepared.Project.Loaded
		prepared.Arguments = slices.Clone(prepared.Project.Arguments)
		for name, value := range prepared.Project.Environment {
			cli.env[name] = value
		}
		if err = cli.projects().Approve(prepared.Project); err != nil {
			return nil, err
		}
	}
	if request.OnResolved != nil {
		request.OnResolved(prepared.Loaded, slices.Clone(prepared.Arguments))
	}
	prepared.policy = commandPolicy(prepared.Definition, prepared.Loaded.Context, prepared.Arguments, prepared.Project)
	if prepared.Definition.Name == "sync" && prepared.Loaded.Context.AccessKind == domain.AccessRemote {
		if err = prepared.prepareRemoteProjectCopy(ctx); err != nil {
			return nil, &appoperation.PreparationError{Phase: "prepare", Err: err}
		}
		return prepared, nil
	}
	if prepared.Definition.Name == "export" && prepared.Loaded.Context.AccessKind == domain.AccessRemote {
		if err = prepared.prepareRemoteProjectExport(ctx); err != nil {
			return nil, &appoperation.PreparationError{Phase: "prepare", Err: err}
		}
		return prepared, nil
	}
	if ownerPreparedInvocation(prepared.Definition, prepared.Arguments) && prepared.Loaded.Context.AccessKind == domain.AccessRemote {
		if err = prepared.prepareRemoteOperation(ctx); err != nil {
			return nil, &appoperation.PreparationError{Phase: "prepare", Err: err}
		}
		return prepared, nil
	}
	reader, _ := cli.statusPorts()
	if waiter, ok := reader.(interface {
		WaitInstanceIdle(context.Context, string, string, time.Duration, io.Writer) error
	}); ok && prepared.Loaded.Context.AccessKind == domain.AccessLocal && slices.Contains([]command.Family{command.FamilyInit,
		command.FamilyLifecycle, command.FamilyTeardown, command.FamilyCleanup, command.FamilyService}, prepared.Definition.Family) {
		if err = waiter.WaitInstanceIdle(ctx, prepared.Loaded.Context.IncusProject, prepared.Loaded.Context.YardInstanceName, time.Minute, cli.options.Stderr); err != nil {
			return nil, err
		}
	}
	if err = behavior.prepare(prepared, ctx, request.Bootstrap); err != nil {
		return nil, &appoperation.PreparationError{Phase: "prepare", Err: err}
	}
	if prepared.displayOnly != nil {
		return prepared, nil
	}
	if err := prepared.preparePlan(ctx); err != nil {
		return nil, err
	}
	return prepared, nil
}

func (prepared *preparedCommand) preparePlan(ctx context.Context) error {
	if prepared.execute == nil {
		return errors.New("prepared command has no execution")
	}
	orchestrator := prepared.CLI.operationPlanner(prepared.CLI.ensureOperationID())
	var action domain.ActionID
	var delta domain.ActionDelta
	var err error
	if prepared.assess != nil {
		action, delta, err = prepared.assess(ctx)
		if err != nil {
			return &appoperation.PreparationError{Phase: "assessment", Err: err}
		}
	}
	var steps []domain.OperationStep
	if prepared.steps != nil {
		steps = domain.CloneOperationSteps(prepared.steps())
		if err := domain.ValidateOperationSteps(steps); err != nil {
			return &appoperation.PreparationError{Phase: "plan", Err: err}
		}
	}
	if prepared.assess != nil {
		if prepared.steps != nil && prepared.release == nil && !(prepared.ownConsequences && delta.Changed) {
			delta.Consequences = domain.OperationStepConsequences(steps)
		}
		prepared.Plan, err = orchestrator.PrepareAction(prepared.Loaded.Context, prepared.policy.Name, prepared.policy.RemotePolicy, action, delta)
	} else {
		prepared.Plan, err = orchestrator.Prepare(prepared.Loaded.Context, resolveCommandConfirmation(prepared.Definition, prepared.policy))
	}
	if err != nil {
		return &appoperation.PreparationError{Phase: "plan", Err: err}
	}
	prepared.Plan.Steps = steps
	if prepared.statePrivilege && prepared.rootSteps != nil {
		prepared.Plan.Privilege = prepared.CLI.planPrivilege(ctx, prepared.rootSteps(ctx))
	}
	if err := prepared.earlyGate(); err != nil {
		return &appoperation.PreparationError{Phase: "release gate", Err: err}
	}

	if prepared.Loaded.Context.AccessKind == domain.AccessLocal {
		prepared.ownerAdmission, err = prepared.CLI.originalOwnerWrite(prepared.Loaded)
		if err != nil {
			return &appoperation.PreparationError{Phase: "owner generation", Err: err}
		}
	}
	prepared.seal()
	return nil
}

func (prepared *preparedCommand) scope() string {
	return appoperation.StateDigest(struct {
		Plan       domain.OperationPlan
		Definition command.Definition
		Context    domain.Context
		Arguments  []string
		State      string
	}{prepared.Plan, prepared.Definition, prepared.Loaded.Context, prepared.Arguments, prepared.exactState})
}

func (prepared *preparedCommand) seal() {
	if prepared.lifecycle == nil {
		prepared.lifecycle = &appoperation.Lifecycle{}
	}
	prepared.lifecycle.Seal(prepared.Plan, prepared.scope())
}

// Confirm is the sole transition that grants this command execution authority.
// An owner plan uses its resolved prompt policy, without a controller reassessment.
func (prepared *preparedCommand) Confirm(ctx context.Context, orchestrator *application.Orchestrator, assumeYes bool) (domain.OperationPlan, error) {
	if prepared == nil || prepared.lifecycle == nil {
		return domain.OperationPlan{}, errors.New("prepared command is not executable")
	}
	confirm := orchestrator.Confirm
	if prepared.ownerPlan {
		confirm = orchestrator.ConfirmResolved
	}
	return prepared.lifecycle.Confirm(prepared.scope, func(confirmation domain.OperationPlan) (domain.OperationPlan, error) {
		return confirm(ctx, confirmation, assumeYes)
	}, func(plan domain.OperationPlan) { prepared.Plan = plan })
}

func (prepared *preparedCommand) Close() error {
	if prepared == nil {
		return nil
	}
	if prepared.lifecycle == nil {
		return nil
	}
	return prepared.lifecycle.Close(func() error {
		var err error
		if prepared.CLI != nil {
			prepared.CLI.projects().Abort(context.Background(), prepared.Project)
		}
		if prepared.Project != nil {
			err = prepared.Project.CloseSource()
		}
		if prepared.closeResource != nil {
			err = errors.Join(err, prepared.closeResource())
		}
		return err
	})
}

// consume holds lifecycle ownership until the caller finishes its execution path.
func (prepared *preparedCommand) consume(ctx context.Context) (func(), error) {
	if prepared == nil || prepared.lifecycle == nil {
		return nil, errors.New("prepared command is not executable")
	}
	return prepared.lifecycle.Consume(ctx, prepared.scope, func() {
		if prepared.release != nil {
			if _, tracked := updateDirection(prepared.release.prepared.Action); tracked {
				prepared.CLI.recordInterruptedUpdateConfirmation(ctx, prepared)
			}
		}
	})
}

func (prepared *preparedCommand) Execute(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (result domain.AdapterResult, err error) {
	if prepared == nil || prepared.lifecycle == nil || prepared.execute == nil {
		return domain.AdapterResult{}, errors.New("prepared command is not executable")
	}
	finish, err := prepared.consume(ctx)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	defer finish()
	// Setup history: the attempt begins and ends under the owner barrier, so
	// it never changes the installation a plan bound; a refusal before the
	// barrier is recorded as a terminal execute failure, with a bounded wait.
	var history *audit.SetupRecorder
	recordSetup := prepared.Definition.Family == command.FamilyInit && prepared.Loaded.Context.AccessKind == domain.AccessLocal &&
		!prepared.remotePhased && !prepared.CLI.releaseTransitionChild
	if recordSetup {
		defer func() {
			if history == nil && err != nil {
				outcome := setupOutcome(ctx, result, err)
				prepared.CLI.recordSetupTerminal(prepared.Plan.OperationID, prepared.Loaded.Context.YardName,
					"execute", outcome.Status, outcome.ErrorCode, err)
			}
		}()
	}
	admission := prepared.gateAdmission()
	if prepared.Loaded.Context.AccessKind == domain.AccessLocal && !prepared.remotePhased {
		recovery := prepared.CLI.fullTeardownRecovery != "" || (prepared.Plan.Assessment != nil && prepared.Plan.Assessment.Action == "yard.teardown.full")
		unlock, lockErr := prepared.CLI.acquireOwnerMutation(ctx, prepared.ownerAdmission, recovery, false)
		if lockErr != nil {
			return domain.AdapterResult{}, lockErr
		}
		defer unlock()
		if prepared.sessionRelease != nil {
			if err := prepared.sessionRelease(); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		// Runs before unlock: the change is recorded under the barrier it made.
		// A full uninstall and its recovery bind the data home and write none.
		if !recovery {
			target := readiness.ChangeTarget(prepared.Loaded.Context, grammar.SharedChange(prepared.Definition.Family, prepared.Arguments))
			engine := prepared.CLI
			defer func() { engine.readiness().BumpHeld(target) }()
		}
		// The binding gate decision: under the barrier every journal writer
		// holds, before any effect.
		if err := prepared.bindGate(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		if _, err := prepared.CLI.admitDeveloperIdentity(ctx, prepared.Loaded.Context.YardName, prepared.Definition.Family, prepared.Arguments); err != nil {
			return domain.AdapterResult{}, err
		}
		if recordSetup {
			history = prepared.CLI.beginSetupHistory(prepared.Plan.OperationID, prepared.Loaded.Context.YardName)
			// Registered before the effect verification, so it records the final result.
			defer func() { prepared.CLI.finishSetupHistory(ctx, history, result, err) }()
		}
		// Still under the barrier: the repair left history as admitted.
		effectCtx := ctx
		defer func() {
			if err == nil && result.Status == "ok" {
				if verifyErr := admission.verifyAfterEffect(effectCtx, prepared.CLI); verifyErr != nil {
					result.Status, err = "error", verifyErr
				}
			}
		}()
	} else if err := prepared.bindGate(ctx); err != nil {
		return domain.AdapterResult{}, err
	}
	noOp := func() (domain.AdapterResult, error) {
		return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Status: "ok"}, nil
	}
	release, err := prepared.CLI.projects().BeginMutation(ctx, prepared.Project)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	defer release()
	// Abort before releasing the host barrier, including failures after reservation.
	defer prepared.CLI.projects().Abort(context.Background(), prepared.Project)
	if prepared.initExecution != nil && prepared.initExecution.HooksOnly() {
		var unlock func()
		ctx, unlock, err = prepared.initExecution.Lock(ctx, prepared.CLI.setup())
		if err != nil {
			return domain.AdapterResult{}, err
		}
		defer unlock()
	}
	if prepared.Plan.Assessment != nil && prepared.refresh != nil {
		action, delta, err := prepared.refresh(ctx)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if action != prepared.Plan.Assessment.Action {
			if prepared.initExecution != nil {
				return domain.AdapterResult{}, fmt.Errorf("%w: structured action changed after confirmation: approved={%s} current={%s}",
					domain.ErrPlanStale, prepared.initFacts, prepared.initExecution.ActionFacts(action))
			}
			return domain.AdapterResult{}, fmt.Errorf("%w: structured action changed after confirmation", domain.ErrPlanStale)
		}
		if prepared.steps != nil {
			if err := domain.CheckOperationSteps(prepared.Plan.Steps, prepared.steps()); err != nil {
				return domain.AdapterResult{}, err
			}
		} else if delta.Changed && !slices.Equal(delta.Consequences, prepared.Plan.Assessment.Consequences) {
			return domain.AdapterResult{}, fmt.Errorf("%w: action consequences changed after confirmation", domain.ErrPlanStale)
		}
		if !prepared.Plan.Assessment.Changed && delta.Changed {
			return domain.AdapterResult{}, fmt.Errorf("%w: previously converged action requires new work", domain.ErrPlanStale)
		}
		if !delta.Changed {
			// A converged init still runs its best-effort profile refresh.
			if prepared.initExecution != nil && (admission == nil || admission.kind != admissionRead) {
				prepared.initExecution.RefreshProfiles(ctx, diagnostics)
			}
			return prepared.commitResult(ctx, noOp)
		}
		if prepared.initExecution != nil {
			prepared.initExecution.MarkAssessed(ctx)
		}
	}
	if !prepared.executeNoOp && operationPlanNoOp(prepared.Plan) {
		return noOp()
	}
	if !prepared.ownerPlan {
		if err := prepared.CLI.projects().Reserve(ctx, prepared.Project); err != nil {
			return domain.AdapterResult{}, err
		}
	}
	if admission != nil && admission.kind == admissionRead && releasegate.PlanHasEffect(prepared.Plan) {
		return domain.AdapterResult{}, errors.New("this invocation was admitted as read-only and cannot run its effects; rerun it without read-only options")
	}
	return prepared.commitResult(ctx, func() (domain.AdapterResult, error) { return prepared.execute(ctx, orchestrator, diagnostics) })
}

func (prepared *preparedCommand) commitResult(ctx context.Context, execute func() (domain.AdapterResult, error)) (domain.AdapterResult, error) {
	result, err := execute()
	if err == nil && result.Status == "ok" && !prepared.ownerPlan && prepared.Project != nil && !operationPlanNoOp(prepared.Plan) {
		if commitErr := prepared.CLI.projects().Commit(ctx, prepared.Project); commitErr != nil {
			return result, &appoperation.CommitError{Err: commitErr}
		}
	}
	return result, err
}

func (prepared *preparedCommand) prepareInit(ctx context.Context, bootstrap *setup.Draft) error {
	if parsed, err := parseInitArguments(prepared.Arguments); err == nil {
		prepared.setGateSubject(initSubject(parsed))
	}
	if prepared.Loaded.Context.AccessKind == domain.AccessRemote {
		prepared.execute = func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error) {
			return domain.AdapterResult{}, errors.New("init requires the owner host")
		}
		return nil
	}
	cli := prepared.CLI
	prepared.readiness = func() {
		printIgnoredAssignments(cli.options.Stdout, "  ", "", prepared.Loaded)
		for _, notice := range prepared.Loaded.RemovedProfileNotices() {
			fmt.Fprintf(cli.options.Stdout, "  %s\n", notice)
		}
	}
	if prepared.Loaded.Context.YardName == legacyTestYardName {
		return errors.New(legacyTestYardWarning)
	}
	request, parseErr := parseInitArguments(prepared.Arguments)
	if parseErr != nil {
		// Only a reconcile may find a cold host without access.
		request.Mode = setup.Reset
	}
	if err := cli.setup().CheckOwner(ctx, prepared.Loaded, request); err != nil {
		return err
	}
	if parseErr != nil {
		return parseErr
	}
	for _, prepare := range []func(*setup.Service, context.Context, setup.IdentityInit) (*setup.Operation, error){
		(*setup.Service).PrepareIdentityInspection, (*setup.Service).PrepareIdentityRename,
	} {
		if handled, err := prepared.prepareIdentityInit(ctx, bootstrap, prepare); handled || err != nil {
			return err
		}
	}
	return prepared.prepareOrdinaryInit(ctx, bootstrap)
}

// prepareIdentityInit binds an init that starts with the yard's account.
func (prepared *preparedCommand) prepareIdentityInit(ctx context.Context, bootstrap *setup.Draft, prepare func(*setup.Service, context.Context, setup.IdentityInit) (*setup.Operation, error)) (bool, error) {
	request, err := parseInitArguments(prepared.Arguments)
	if err != nil || bootstrap != nil {
		return false, err
	}
	ordinary := func(ctx context.Context, target *preparedCommand) (*setup.Operation, error) {
		if err := target.prepareOrdinaryInit(ctx, nil); err != nil {
			return nil, err
		}
		return &setup.Operation{Execution: target.initExecution, HookPlan: target.initExecution.HookPlan, ExactState: target.exactState,
			Steps: target.steps, Assess: target.assess, Refresh: target.refresh, Execute: target.execute}, nil
	}
	operation, err := prepare(prepared.CLI.setup(), ctx, setup.IdentityInit{
		Loaded: prepared.Loaded, Request: request,
		Ordinary: func(ctx context.Context) (*setup.Operation, error) { return ordinary(ctx, prepared) },
		Continued: func(ctx context.Context) (*setup.Operation, error) {
			fresh := *prepared
			fresh.interactiveSetup = false
			return ordinary(ctx, &fresh)
		},
		Admit: func(ctx context.Context) error {
			_, err := prepared.CLI.admitDeveloperIdentity(ctx, prepared.Loaded.Context.YardName, command.FamilyInit, prepared.Arguments)
			return err
		},
	})
	if operation == nil || err != nil {
		return false, err
	}
	prepared.initExecution, prepared.exactState, prepared.stepsComplete = operation.Execution, operation.ExactState, true
	prepared.steps, prepared.assess, prepared.refresh, prepared.execute = operation.Steps, operation.Assess, operation.Refresh, operation.Execute
	return true, nil
}

func (prepared *preparedCommand) prepareOrdinaryInit(ctx context.Context, bootstrap *setup.Draft) error {
	cli := prepared.CLI
	cli.initDefaultIsolation = !prepared.serviceChild && !cli.releaseTransitionChild
	service := cli.setup()
	request, err := parseInitArguments(prepared.Arguments)
	if err != nil {
		return err
	}
	execution, err := service.PreparePlan(ctx, prepared.Loaded, request, bootstrap, true)
	if err != nil {
		return err
	}
	if err := service.PrepareProvision(ctx, prepared.Loaded, execution); err != nil {
		return err
	}
	if prepared.interactiveSetup {
		execution.ProfileSetup, err = cli.prepareInitProfiles(ctx, execution, prepared.Arguments)
		if err != nil {
			return err
		}
	}
	preset := ""
	if bootstrap != nil {
		preset = bootstrap.SourcePath
	}
	execution.InputBaseline, err = service.CaptureInputs(prepared.Loaded, preset, execution.PowerYards)
	if err != nil {
		return err
	}
	prepared.exactState = execution.ExactState()
	prepared.steps = execution.OperationSteps
	prepared.rootSteps = func(ctx context.Context) []setup.RootStep { return execution.RootSteps(ctx, service) }
	prepared.stepsComplete = cli.options.InitPlatform == nil
	prepared.policy.Consequences = execution.Consequences()
	prepared.initExecution = execution
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		action, delta, err := execution.ActionPlan()
		if err == nil {
			prepared.initFacts = execution.ActionFacts(action)
		}
		return action, delta, err
	}
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return execution.Refresh(ctx, service, prepared.Plan.Assessment)
	}
	prepared.preview = func() {
		execution.PrintPlan(cli.options.Stdout)
		if execution.HooksOnly() && execution.HooksApplicable {
			fmt.Fprintln(cli.options.Stdout, "  [ .. ] retry installed project hooks")
		}
	}
	prepared.printResult = func(domain.AdapterResult) {
		if execution.HooksOnly() && len(execution.PendingRecords) == 0 {
			fmt.Fprintln(cli.options.Stdout, "  [ ok ] Everything is already set up")
		} else if execution.HooksOnly() {
			fmt.Fprintln(cli.options.Stdout, "  [ ok ] Resolved pending activation records retired")
		}
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		return execution.Apply(ctx, service, orchestrator, prepared.Plan, prepared.Definition.Name, diagnostics)
	}
	if runtime, ok := execution.Platform.(reconcileruntime.SetupPlatform); ok && execution.Mode == setup.Reconcile {
		plan, inspected, err := runtime.InspectPersistTransfers(ctx)
		if err != nil {
			return err
		}
		prepared.capturePersistSteps(plan)
		if inspected {
			// Provisioning recomputes the plan; it must match what is confirmed here.
			approved := plan.PersistFingerprint()
			execution.ApprovedPersist = &approved
			execution.ApprovePlatform()
		}
	}
	return nil
}

func (prepared *preparedCommand) prepareLifecycle(ctx context.Context, _ *setup.Draft) error {
	execution, err := prepareLifecycleExecution(prepared.Definition, prepared.Arguments)
	if err != nil {
		return domain.UsageError{Cause: err}
	}
	prepared.setGateSubject(releasegate.LifecycleSubject(prepared.Definition.Name))
	prepared.policy = execution.Policy(prepared.Definition, prepared.Loaded.Context)
	if err := prepared.CLI.yardLifecycle(prepared.Loaded).Observe(ctx, execution); err != nil {
		return err
	}
	if err := prepared.CLI.yardLifecycle(prepared.Loaded).BindOwner(ctx, execution); err != nil {
		return err
	}
	var startup *resources.Startup
	startupScope := ""
	if execution.Action == "start" {
		startup, err = resources.PrepareStartup(ctx, func() *resources.Service { return prepared.CLI.resourceService() }, prepared.Loaded)
		if err != nil {
			return err
		}
		startupScope = startup.Scope
		if startup.Pending() {
			prepared.policy.Consequences = append(prepared.policy.Consequences, startup.Consequences...)
			prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
				if err := startup.Refresh(ctx); err != nil {
					return "", domain.ActionDelta{}, err
				}
				return "yard.start", domain.ActionDelta{Changed: true, Consequences: slices.Clone(prepared.policy.Consequences)}, nil
			}
			prepared.refresh = prepared.assess
		}
	}
	if execution.Action == "stop" {
		prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
			if err := prepared.CLI.yardLifecycle(prepared.Loaded).Observe(ctx, execution); err != nil {
				return "", domain.ActionDelta{}, err
			}
			if err := prepared.CLI.yardLifecycle(prepared.Loaded).BindOwner(ctx, execution); err != nil {
				return "", domain.ActionDelta{}, err
			}
			return execution.ActionPlan(prepared.Definition, prepared.Loaded.Context)
		}
		prepared.refresh = prepared.assess
	}
	prepared.exactState = appoperation.StateDigest(struct{ Lifecycle, Startup, Scope string }{execution.Binding(), startup.Binding(), startupScope})
	prepared.stepsComplete = startup.StepsComplete()
	prepared.steps = func() []domain.OperationStep {
		return append(execution.Steps(prepared.Loaded.Context), startup.Steps()...)
	}
	prepared.executeNoOp = true
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		var activation lifecycle.Startup // stays nil for a stop
		if startup != nil {
			activation = startup
		}
		return prepared.CLI.yardLifecycle(prepared.Loaded).Execute(ctx, execution, activation,
			prepared.CLI.lifecycleRun(execution.Action, orchestrator, prepared.Plan, diagnostics))
	}
	return nil
}

// ownerAddresses reads the IPv4 addresses an ingress can be bound to.
func (cli *CLI) ownerAddresses() func() ([]resource.OwnerIPv4, error) {
	if cli.provisionEndpointAddresses != nil {
		return cli.provisionEndpointAddresses
	}
	return hostruntime.OwnerIPv4Addresses
}

func (prepared *preparedCommand) prepareProvision(ctx context.Context, _ *setup.Draft) error {
	prepared.stepsComplete = true
	execution, err := prepared.CLI.prepareProvisionExecution(prepared.Loaded, prepared.Arguments, prepared.Project)
	if err != nil {
		return err
	}
	if execution.List {
		prepared.displayOnly = func() { printProvisionable(prepared.CLI.options.Stdout, execution.Profiles) }
		return nil
	}
	var bootstrap *setup.Bootstrap
	if execution.ExplicitProfile != "" {
		bootstrap, err = prepared.CLI.setup().PrepareBootstrap(ctx, prepared.Loaded, execution.ExplicitProfile, prepared.Definition.Name, nil, execution.Scope)
		if err != nil {
			return err
		}
		prepared.Loaded = bootstrap.Loaded
	}
	var notes []string
	initial := prepared.Loaded
	if bootstrap != nil {
		initial = bootstrap.Initial
	}
	inputs, err := prepared.CLI.captureOwnerInputs(initial, "", nil)
	if err != nil {
		return err
	}
	execution.Endpoint, notes, err = prepared.CLI.profileService().PrepareProvisionEndpoint(prepared.Loaded, execution.Profiles, prepared.CLI.ownerAddresses(), nil)
	if err != nil {
		return err
	}
	for _, note := range notes {
		fmt.Fprintln(prepared.CLI.options.Stderr, note)
	}
	prepared.policy = execution.Policy(prepared.Definition, prepared.Loaded.Context)
	prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := bootstrap.Refresh(ctx, prepared.CLI.setup()); err != nil {
			return "", domain.ActionDelta{}, err
		}
		var err error
		if bootstrap != nil && bootstrap.Init != nil {
			observation := *bootstrap.Init
			observation.ProfileProvision = execution
			err = prepared.CLI.setup().ObserveProvision(ctx, &observation)
		} else {
			err = prepared.CLI.profileService().ObserveProvision(ctx, prepared.Loaded, prepared.Definition, execution)
		}
		if err != nil {
			return "", domain.ActionDelta{}, err
		}
		action, delta, err := execution.ActionPlan(prepared.Definition, prepared.Loaded.Context)
		assessment := bootstrap.Augment(domain.ActionAssessment{Changed: delta.Changed, Consequences: delta.Consequences})
		delta.Changed, delta.Consequences = assessment.Changed, assessment.Consequences
		if prepared.exactState == "" {
			prepared.exactState = appoperation.StateDigest(struct{ Inputs, Provision, Bootstrap string }{inputs.binding(), execution.StateBinding(), bootstrap.StateBinding()})
		}
		return action, delta, err
	}
	prepared.steps = func() []domain.OperationStep {
		return append(bootstrap.OperationSteps(), execution.OperationSteps(prepared.Loaded)...)
	}
	prepared.rootSteps = func(ctx context.Context) []setup.RootStep {
		return append(bootstrap.RootSteps(ctx, prepared.CLI.setup()), prepared.CLI.provisionPlanRootSteps(ctx, prepared.Loaded, execution)...)
	}
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := inputs.check(ctx, prepared.CLI); err != nil {
			return "", domain.ActionDelta{}, err
		}
		return prepared.assess(ctx)
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		if err := inputs.check(ctx, prepared.CLI); err != nil {
			return domain.AdapterResult{}, err
		}
		if bootstrap != nil {
			if err := bootstrap.Apply(ctx, prepared.CLI.setup()); err != nil {
				return domain.AdapterResult{}, err
			}
			if err := prepared.CLI.setup().AcceptBootstrap(execution.Endpoint, bootstrap); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		return prepared.CLI.executeProvision(ctx, orchestrator, prepared.Loaded, prepared.Plan, execution, diagnostics)
	}
	return nil
}

func (prepared *preparedCommand) prepareTestVMs(ctx context.Context, _ *setup.Draft) error {
	prepared.stepsComplete = true
	if prepared.Loaded.Context.AccessKind == domain.AccessRemote && grammar.TestVMStatus(prepared.Arguments) {
		session, err := prepared.CLI.openOwnerRPC(ctx, prepared.Loaded.Context)
		if err != nil {
			return err
		}
		defer session.Close()
		if err := session.Negotiate(ctx); err != nil {
			return err
		}
		if !slices.Contains(session.Capabilities(), ownerServicesCapability) {
			return errors.New("owner service routing unavailable; update Subyard on the owner host")
		}
		if prepared.CLI.serviceExpectedOwner == "" {
			return errors.New("selected service owner identity is unavailable")
		}
		prepared.Arguments = append(slices.Clone(prepared.Arguments), "--expect-owner", prepared.CLI.serviceExpectedOwner)
	}
	selection := prepared.CLI.serviceSelection
	_, nativeArguments, err := serviceOptions(prepared.Arguments)
	if err != nil {
		return err
	}
	if selection != nil {
		if err := prepared.CLI.profileService().CheckServiceSelection(ctx, prepared.Loaded, selection); err != nil {
			return err
		}
	}
	execution, err := prepared.CLI.prepareTestVMExecution(ctx, prepared.Loaded, nativeArguments)
	if err != nil {
		return err
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) { return execution.actionPlan() }
	execution.service = selection
	prepared.exactState = execution.binding()
	prepared.steps = execution.steps
	prepared.executeNoOp = true
	prepared.remoteArguments = execution.remoteArguments
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		return prepared.CLI.executeTestVMs(ctx, orchestrator, prepared.Loaded, prepared.Plan, execution, diagnostics)
	}
	return nil
}

func (prepared *preparedCommand) prepareTeardown(ctx context.Context, _ *setup.Draft) error {
	prepared.stepsComplete = true
	prepared.executeNoOp = true
	execution, err := prepareTeardownExecution(prepared.Arguments)
	if err != nil {
		return err
	}
	prepared.setGateSubject(releasegate.Subject{Declared: true, Member: releasegate.MemberTeardown, Pending: true})
	// Its scripts need jq after the first removal, and must not stop there.
	if incus, _ := prepared.CLI.statusPorts(); prepared.Loaded.Context.AccessKind == domain.AccessLocal && !ports.LocalInstallationAbsent(incus) {
		if err := reconcileruntime.MissingJQ(prepared.CLI.hostToolPath(), ""); err != nil {
			return err
		}
	}
	if execution.Full {
		if err := prepared.CLI.checkNativeTargets(prepared.Loaded, true, nil); err != nil {
			return err
		}
		if err := prepared.bindFullInstallation(); err != nil {
			return err
		}

		if prepared.CLI.fullTeardownRecovery != "" {
			if err := prepared.CLI.teardown().Restore(execution); err != nil {
				return err
			}
			if !execution.OwnerLockExpired() {
				prepared.CLI.ownerMutationLockExpected = execution.OwnerLock
			}
		}
	}
	prepared.policy = execution.Policy(prepared.Definition, prepared.Loaded.Context)
	prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if execution.Full {
			full := execution
			if full.Resumed {
				if err := full.RecoveryBinding.Check(); err != nil {
					return "", domain.ActionDelta{}, err
				}
			} else if err := prepared.CLI.teardown().ObserveFull(ctx, prepared.Loaded, full); err != nil {
				return "", domain.ActionDelta{}, err
			}
			prepared.exactState = full.FullBinding()
			return "yard.teardown.full", domain.ActionDelta{Changed: true, Consequences: []string{"permanently remove this installation and all its local yards"}}, nil
		}
		if err := prepared.CLI.teardown().Observe(ctx, prepared.Loaded, execution); err != nil {
			return "", domain.ActionDelta{}, err
		}
		if prepared.exactState == "" {
			prepared.exactState = execution.Binding()
		}
		return execution.ActionPlan(prepared.Definition, prepared.Loaded.Context)
	}
	prepared.refresh = prepared.assess
	prepared.steps = func() []domain.OperationStep {
		if execution.Full {
			return prepared.CLI.teardown().FullSteps(execution)
		}
		return append(execution.Steps(prepared.Loaded.Context), execution.NetworkSteps(prepared.Loaded.Context)...)
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		return prepared.CLI.teardown().Execute(ctx, orchestrator, prepared.Loaded, prepared.Plan, execution, diagnostics)
	}
	if !execution.Full {
		return prepared.bindServiceTeardown(ctx)
	}
	return nil
}

func (prepared *preparedCommand) prepareRemote(ctx context.Context, _ *setup.Draft) error {
	execution, err := prepared.CLI.prepareRemoteExecution(ctx, prepared.Loaded, prepared.Arguments)
	if err != nil {
		return err
	}
	prepared.policy = application.RemotePolicy(*execution)
	prepared.exactState = appoperation.StateDigest(execution)
	prepared.exactState = appoperation.StateDigest(struct{ State, Native string }{prepared.exactState, execution.Binding})
	if len(execution.Steps) != 0 {
		prepared.stepsComplete = execution.Binding != ""
		prepared.steps = func() []domain.OperationStep { return domain.CloneOperationSteps(execution.Steps) }
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return application.RemoteActionPlan(*execution)
	}
	control := prepared.CLI.remoteService(prepared.Loaded).Control
	if native, ok := control.(remotecontrol.Runtime); ok && execution.Action == domain.RemoteAdd && execution.Binding != "" && prepared.Loaded.Context.AccessKind == domain.AccessLocal {
		prepared.remotePhased = true
		native.AdmitMutation = func(ctx context.Context) (func(), error) {
			// Retrieve only the cached first admission, including our own home publication.
			original, err := prepared.CLI.originalOwnerWrite(prepared.Loaded)
			if err != nil {
				return nil, err
			}
			return prepared.CLI.acquireOwnerMutation(ctx, original, false, false)
		}
		control = native
	}
	prepared.printResult = prepared.CLI.printRemoteResult
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		orchestrator.Runner = application.RemoteRunner{Control: control, Prepared: *execution}
		result, _, err := orchestrator.RunAdapter(ctx, prepared.Plan, domain.AdapterRequest{
			Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Adapter: "remote", Action: string(execution.Action),
		}, nil)
		return result, err
	}
	return nil
}

func (prepared *preparedCommand) prepareUpdate(ctx context.Context, _ *setup.Draft) error {
	settings := prepared.CLI.releaseCommandOnlySettingRefusals(prepared.Loaded)
	execution, err := prepared.CLI.prepareRelease(ctx, prepared.Loaded, prepared.Arguments)
	if err != nil {
		return domain.CollectRefusals(settings, err)
	}
	// Help runs no transition.
	if settings != nil && execution.prepared.Action != "update.help" {
		_ = execution.Close()
		return settings
	}
	if expected := prepared.CLI.releaseRepairTarget; expected != "" {
		if execution.prepared.Action != "update.activate" || !execution.prepared.RepairCurrent ||
			execution.prepared.SourceRelease != string(expected) || execution.prepared.TargetRelease != string(expected) {
			_ = execution.Close()
			return fmt.Errorf("%w: follow-up must repair the exact active release %s", domain.ErrPlanStale, expected)
		}
		execution.followup = true
	}
	prepared.closeResource = execution.Close
	prepared.release = execution
	prepared.profileFollowup = execution
	prepared.exactState = execution.prepared.Binding
	prepared.steps = func() []domain.OperationStep { return domain.CloneOperationSteps(execution.prepared.Steps) }
	prepared.stepsComplete = execution.prepared.Binding != "" && len(execution.prepared.Steps) != 0
	prepared.executeNoOp = true
	prepared.preview = func() {
		prepared.CLI.printUpdatePreview(execution)
	}
	if execution.prepared.Action == "update.check" && !grammar.JSONToken(prepared.Arguments) {
		// The JSON report carries the same state as its configuration field.
		// A yard load refusal is reported once, with the report.
		prepared.readiness = func() {
			ignored, _ := prepared.CLI.localIgnoredAssignments(prepared.Loaded)
			for _, assignment := range ignored {
				fmt.Fprintf(prepared.CLI.options.Stdout, "ignored: %s\n", assignment)
			}
		}
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return execution.prepared.Action, domain.ActionDelta{Changed: execution.prepared.Changed, Consequences: execution.prepared.Consequences}, nil
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		if err := prepared.CLI.beginUpdateHistory(ctx, prepared.Plan, execution); err != nil {
			return domain.AdapterResult{}, fmt.Errorf("create update history: %w", err)
		}
		result, runErr := prepared.CLI.executeRelease(ctx, orchestrator, prepared.Plan, execution)
		return result, prepared.CLI.finishUpdateHistory(ctx, execution, result, runErr)
	}
	if err := prepared.CLI.prepareDiskTmpRetry(ctx, prepared); err != nil {
		return err
	}
	return prepared.preparePostRepairInit(ctx, execution)
}

func (prepared *preparedCommand) prepareProject(ctx context.Context, _ *setup.Draft) (err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, prepared.Project.CloseSource())
		}
	}()
	project := prepared.Project
	if project == nil {
		return errors.New("project execution is required")
	}
	cli, loaded, definition := prepared.CLI, prepared.Loaded, prepared.Definition
	if err := cli.projects().PrepareAction(ctx, project, definition.Name); err != nil {
		return err
	}
	if definition.Name == "sync" || definition.Name == "clone" || definition.Name == "export" {
		prepared.exactState = project.Binding()
	}
	prepared.steps = func() []domain.OperationStep { return project.OperationSteps(definition.Name) }
	prepared.stepsComplete = true
	switch definition.Name {
	case "remove":
		prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
			if err := cli.projects().PrepareRemoval(ctx, project); err != nil {
				return "", domain.ActionDelta{}, err
			}
			if prepared.exactState == "" {
				prepared.exactState = project.Binding()
			}
			return project.RemoveActionPlan()
		}
	case "sync", "bind", "clone", "export", "up", "down":
		prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
			if err := cli.projects().Observe(ctx, definition.Name, project); err != nil {
				return "", domain.ActionDelta{}, err
			}
			if prepared.Plan.OperationID == "" {
				prepared.exactState = project.Binding()
			}
			return project.ActionPlan(definition.Name)
		}
	}
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := cli.projects().Recheck(ctx, project); err != nil {
			return "", domain.ActionDelta{}, err
		}
		return prepared.assess(ctx)
	}
	run := projects.Service.RunEnvironment
	if definition.Family == command.FamilyProject {
		run = projects.Service.Run
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		result, stderr, err := run(cli.projects(), ctx, orchestrator, prepared.Plan, loaded, project, definition.Name)
		writeAdapterDiagnostics(diagnostics, stderr)
		return result, err
	}
	return nil
}
