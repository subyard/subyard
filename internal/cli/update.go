package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/migration"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

type releaseAdapter struct {
	prepared  releaseruntime.Prepared
	authorize func(context.Context) error
}

type releaseExecution struct {
	prepared      releaseruntime.Prepared
	configHome    string
	yard          string
	runtime       *releaseruntime.Runtime
	history       *audit.UpdateRecorder
	phase         string
	failurePhase  string
	failureCode   string
	inspection    *releasetransition.Inspection
	outcome       *releasetransition.Outcome
	repairPending bool
	followup      bool
	retryDiskTmp  func(context.Context) error
	newerRelease  releaseruntime.NewerRelease
	// launcher is the installed runtime launcher for post-operation follow-up.
	launcher string
}

func (execution *releaseExecution) Close() error {
	if execution == nil {
		return nil
	}
	var draftErr error
	if execution.prepared.Close != nil {
		draftErr = execution.prepared.Close()
		execution.prepared.Close = nil
	}
	if execution.runtime == nil {
		return draftErr
	}
	runtime := execution.runtime
	execution.runtime = nil
	return errors.Join(draftErr, runtime.Close())
}

func (adapter releaseAdapter) Run(ctx context.Context, request domain.AdapterRequest, _ io.Reader) (domain.AdapterResult, string, error) {
	if request.Adapter != "release" || request.Action != "execute" {
		return domain.AdapterResult{}, "", errors.New("unsupported release adapter request")
	}
	if adapter.authorize != nil {
		// Use the original native steps, before draft revalidation can delay
		// the prompt. A host-power apply always installs root-owned files.
		for _, step := range adapter.prepared.Steps {
			if step.Decision == domain.StepApply && step.Target == "activation.host-power activation" {
				if err := adapter.authorize(ctx); err != nil {
					return domain.AdapterResult{}, "", err
				}
				break
			}
		}
	}
	if err := adapter.prepared.Execute(ctx); err != nil {
		return domain.AdapterResult{}, "", fmt.Errorf("execute prepared release: %w", err)
	}
	return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: request.OperationID, Status: "ok"}, "", nil
}

func (cli *CLI) runUpdate(ctx context.Context, loaded config.Loaded, definition command.Definition, arguments []string) int {
	prepared, err := cli.prepareCommand(ctx, prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments})
	if err != nil {
		return cli.reportPreparationError(definition, err)
	}
	defer prepared.Close()
	return cli.runPreparedCommand(ctx, prepared, cli.env["ASSUME_YES"] == "1")
}

// The v1 inspection carries consequences and decisions as separate lists.
// Match known candidate wording here so the terminal can omit redundant step
// text while the complete plan remains available for binding and rechecks.
func (cli *CLI) redundantReleaseConsequences(plan domain.OperationPlan) map[string]bool {
	omit := make(map[string]bool)
	for _, step := range plan.Steps {
		if step.Decision == domain.StepSkip || !strings.HasPrefix(step.ID, "release.resource.") {
			continue
		}
		if slices.ContainsFunc(plan.Consequences, func(line string) bool { return cli.releaseConsequenceCovers(step, line) }) {
			omit[step.Consequence] = true
		}
	}
	return omit
}

func (cli *CLI) releaseConsequenceCovers(step domain.OperationStep, line string) bool {
	switch step.Target {
	case "power-metadata power-metadata":
		return step.Desired == "transform nm-device-guard-reader-v1" && strings.HasPrefix(line, releasetransition.NetworkManagerGuardConsequencePrefix)
	case "migration-history.checkpoint migration-history":
		return step.Desired == "transform compact-migration-history" && line == releasetransition.MigrationHistoryCompactionConsequence
	case "transition.journal migration-history":
		return strings.HasPrefix(line, releasetransition.NewerReleaseConsequencePrefix) && step.Desired == "transform "+line
	}
	resource, activation := strings.CutPrefix(step.Target, "activation.")
	owner, scoped := strings.CutSuffix(resource, " activation")
	if !activation || !scoped || step.Desired != "canonicalize converged" {
		return false
	}
	definition, ok := cli.activationService(owner)
	return ok && strings.HasPrefix(line, serviceRecreationConsequencePrefix(definition.InfrastructureService.ID))
}

func (cli *CLI) prepareRelease(ctx context.Context, loaded config.Loaded, arguments []string) (*releaseExecution, error) {
	runtimeConfig := cli.releaseRuntimeConfig(releaseruntime.RuntimeContext{
		OperatorHome: loaded.Context.Paths.OperatorHome,
		DataHome:     loaded.Context.Paths.DataHome,
		ConfigHome:   loaded.Context.Paths.ConfigHome,
		RuntimeRoot:  loaded.Environment["YARD_RUNTIME_ROOT"],
		OperationID:  cli.operationID(),
	})
	runtimeConfig.ConfigurationState = func() []config.ConfigurationState { return cli.localConfigurationState(loaded) }
	runtime := releaseruntime.New(runtimeConfig)
	prepared, err := runtime.PrepareTransition(
		ctx, arguments, loaded.Environment["SUBYARD_CONFIG_HOME"],
		loaded.Context.YardName,
	)
	if err != nil {
		_ = runtime.Close()
		return nil, err
	}
	return &releaseExecution{
		prepared: prepared, yard: loaded.Context.YardName, runtime: runtime,
		configHome: loaded.Context.Paths.ConfigHome,
		phase:      "execute",
	}, nil
}

// installedReleaseRuntime reads the installed release, silent.
func (cli *CLI) installedReleaseRuntime(options migration.ReleaseOptions) *releaseruntime.Runtime {
	runtimeConfig := cli.releaseRuntimeConfig(releaseruntime.RuntimeContext{
		DataHome: options.DataHome, ConfigHome: options.ConfigHome, RuntimeRoot: options.RuntimeRoot,
	})
	runtimeConfig.Stdout, runtimeConfig.Stderr, runtimeConfig.Progress = io.Discard, io.Discard, io.Discard
	return releaseruntime.New(runtimeConfig)
}

func (cli *CLI) inspectInstalledRelease(ctx context.Context, options migration.ReleaseOptions) []domain.Inspected {
	runtime := cli.installedReleaseRuntime(options)
	defer runtime.Close()
	return runtime.InspectInstalled(ctx, options.ConfigHome)
}

// inspectReleaseReadiness is migrate --check's read-only inspection, silent.
func (cli *CLI) inspectReleaseReadiness(ctx context.Context, options migration.ReleaseOptions) (releasetransition.Outcome, error) {
	runtime := cli.installedReleaseRuntime(options)
	defer runtime.Close()
	return runtime.InspectCurrentReadiness(ctx, options.ConfigHome)
}

func (cli *CLI) releaseRuntimeConfig(runtimeContext releaseruntime.RuntimeContext) releaseruntime.Config {
	operatorInput, _ := cli.options.Stdin.(*os.File)
	return releaseruntime.Config{
		OwnerLockHeld:  func() bool { return cli.ownerMutationLock != nil },
		OperatorInput:  operatorInput,
		AssumeYes:      func() bool { return cli.operationAssumeYes },
		Inputs:         cli.commandInputs,
		Context:        runtimeContext,
		Installer:      filepath.Join(cli.options.RepositoryRoot, "scripts", "install-runtime-release.sh"),
		RepositoryRoot: cli.options.RepositoryRoot,
		Stdout:         cli.options.Stdout,
		Stderr:         cli.options.Stderr,
		Progress:       cli.updateProgress,
		YardInstance: func(ctx context.Context, loaded config.Loaded) (ports.InstanceInfo, error) {
			incus, _ := cli.releaseActivationOperation().statusPorts()
			return incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
		},
		InstalledRuntimePresence: func(ctx context.Context, root string, loaded config.Loaded, id string) (ports.RuntimePresence, error) {
			operation := cli.releaseActivationOperation()
			operation.options.RepositoryRoot = root
			platform := operation.initPlatformWithDispatcher(loaded, nil, filepath.Join(root, "bin", "yard-engine"))
			return platform.InstalledRuntimePresence(ctx, id)
		},
		ProfileRuntimeObservation: func(ctx context.Context, root string, loaded config.Loaded, id string) (ports.RuntimeObservation, error) {
			operation := cli.releaseActivationOperation()
			operation.options.RepositoryRoot = root
			platform := operation.initPlatformWithDispatcher(loaded, nil, filepath.Join(root, "bin", "yard-engine"))
			if observer, ok := platform.(interface {
				ObserveProfileRuntime(context.Context, string) (ports.RuntimeObservation, error)
			}); ok {
				return observer.ObserveProfileRuntime(ctx, id)
			}
			observations, err := platform.ObserveProfileRuntimes(ctx)
			if err != nil {
				return ports.RuntimeObservation{}, err
			}
			observation, ok := observations[id]
			if !ok {
				return ports.RuntimeObservation{}, errors.New("profile runtime owner is unavailable")
			}
			return observation, nil
		},
		ProfileRuntimeRollbackObservation: func(ctx context.Context, root string, loaded config.Loaded, id string) (ports.RuntimeObservation, error) {
			hooks, err := cli.profileRuntimeRollbackHooks(ctx, root, loaded)
			if err != nil {
				return ports.RuntimeObservation{}, err
			}
			return hooks.ObserveProfileRuntimeRollback(ctx, id)
		},
		// The yard lock init and activation hold keeps their applies apart.
		ProfileRuntimeRollbackApply: func(ctx context.Context, root string, loaded config.Loaded, id, operation, actual, desired, consequence string) error {
			hooks, err := cli.profileRuntimeRollbackHooks(ctx, root, loaded)
			if err != nil {
				return err
			}
			unlock, err := lockIntegrationYard(ctx, loaded)
			if err != nil {
				return err
			}
			defer unlock()
			return hooks.ApplyProfileRuntimeRollback(ctx, id, operation, actual, desired, consequence)
		},
	}
}

type profileRuntimeRollbackHooks interface {
	ObserveProfileRuntimeRollback(context.Context, string) (ports.RuntimeObservation, error)
	ApplyProfileRuntimeRollback(ctx context.Context, id, operation, actual, desired, consequence string) error
}

// profileRuntimeRollbackHooks runs one release root's rollback actions for
// one yard, once the yard's native instance is its own.
func (cli *CLI) profileRuntimeRollbackHooks(ctx context.Context, root string, loaded config.Loaded) (profileRuntimeRollbackHooks, error) {
	operation := cli.releaseActivationOperation()
	if err := operation.checkNativeOwner(ctx, loaded); err != nil {
		return nil, err
	}
	operation.options.RepositoryRoot = root
	platform := operation.initPlatformWithDispatcher(loaded, nil, filepath.Join(root, "bin", "yard-engine"))
	hooks, ok := platform.(profileRuntimeRollbackHooks)
	if !ok {
		return nil, errors.New("profile runtime rollback actions are unavailable")
	}
	return hooks, nil
}

// A release transition loads every yard from shipped and persisted settings.
// A command-only setting has no persisted scope, so the transition always uses
// its shipped default. The update refuses a differing caller value instead of
// dropping it; one equal to the value the transition uses passes.
func (cli *CLI) releaseCommandOnlySettingRefusals(loaded config.Loaded) error {
	var transition *config.Loaded
	var refusals []error
	for _, definition := range cli.catalog.SettingCatalog() {
		value, set := cli.baseEnv[definition.Name]
		if !set || !commandOnlySetting(definition) {
			continue
		}
		if transition == nil {
			fresh, err := cli.loadReleaseTransitionContext(loaded.Context.YardName, loaded.Context.Paths.ConfigHome, nil)
			if err != nil {
				// The update's own preparation reports an unloadable configuration.
				return nil
			}
			transition = &fresh
		}
		// This is the running (source) release's shipped value; the target's is not loaded here.
		used := transition.Environment[definition.Name]
		value, _ = cli.catalog.CanonicalSettingValue(definition.Name, value)
		// Without a shipped value the adapter's own fallback applies; it is not known here.
		if used == "" || sameSettingValue(definition, value, used) {
			continue
		}
		if definition.Sensitive {
			refusals = append(refusals, fmt.Errorf(
				"temporary %s differs from the value used by the release update; remove the command override before updating",
				definition.Name))
			continue
		}
		refusals = append(refusals, fmt.Errorf(
			"temporary %s=%s differs from %s used by the release update; remove the command override before updating",
			definition.Name, value, used))
	}
	return domain.CollectRefusals(refusals...)
}

func commandOnlySetting(definition config.SettingDefinition) bool {
	return slices.Contains(definition.Scopes, config.ScopeCommand) && !slices.ContainsFunc(definition.Scopes, func(scope config.SettingScope) bool {
		return scope == config.ScopeShared || scope == config.ScopeHost || scope == config.ScopeYard
	})
}

func sameSettingValue(definition config.SettingDefinition, left, right string) bool {
	if definition.Type == config.SettingAbsolutePath && left != "" && right != "" {
		return filepath.Clean(left) == filepath.Clean(right)
	}
	return left == right
}

func (cli *CLI) releaseTransitionInheritedSettingIDs() []string {
	return cli.commandInputs.InheritedSettingIDs()
}

func (cli *CLI) printUpdatePreview(execution *releaseExecution) {
	if _, update := updateDirection(execution.prepared.Action); !update {
		return
	}
	if execution.prepared.RepairCurrent {
		fmt.Fprintln(cli.options.Stdout, "The current release needs repair before updating.")
		fmt.Fprintf(cli.options.Stdout, "This run will repair release %s; checking for a newer release is deferred.\n",
			execution.prepared.TargetRelease)
		return
	}
	fmt.Fprintf(cli.options.Stdout, "Update: %s -> %s\n",
		firstNonempty(execution.prepared.SourceVersion, execution.prepared.SourceRelease, "unknown"),
		firstNonempty(execution.prepared.TargetVersion, execution.prepared.TargetRelease, "unknown"),
	)
	if path := execution.prepared.UpdatePath; len(path) > 2 {
		fmt.Fprintf(cli.options.Stdout, "Update path: %s (this run updates to v%s, then continues)\n",
			releasetransition.RenderUpdatePath(path), path[1])
	}
}

func (cli *CLI) executeRelease(ctx context.Context, orchestrator *application.Orchestrator,
	plan domain.OperationPlan, execution *releaseExecution) (domain.AdapterResult, error) {
	orchestrator.Runner = releaseAdapter{prepared: execution.prepared, authorize: cli.releaseTransitionPrivilegeAuthorization}
	result, _, runErr := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Adapter: "release", Action: "execute",
	}, nil)
	executionFailed := runErr != nil || result.Status != "ok"
	if executionFailed {
		execution.failurePhase = "execute"
		execution.failureCode = "execution_failed"
		if outcome, ok := releaseruntime.TransitionOutcome(runErr); ok {
			execution.outcome = &outcome
		}
	}
	// Retiring a pending marker can reveal ordinary activation drift. Finish
	// the bound release execution first, then let its fresh final check select
	// the existing separately assessed activation follow-up where necessary.
	if runErr == nil && result.Status == "ok" && execution.retryDiskTmp != nil {
		runErr = execution.retryDiskTmp(ctx)
		if runErr != nil {
			execution.failurePhase, execution.failureCode = "disk-tmp", "migration_failed"
		}
	}
	if result.Status == "ok" && execution.prepared.RefreshConfigs {
		runErr = errors.Join(runErr, cli.refreshReleaseConfig(ctx, execution))
	}
	if execution.prepared.Action == releaseruntime.PrepareRollbackAction && runErr == nil && result.Status == "ok" {
		inspection, checkErr := execution.prepared.Check(ctx)
		if checkErr != nil {
			execution.failurePhase, execution.failureCode = execution.phase, "final_check_failed"
			runErr = fmt.Errorf("final rollback preparation check: %w", checkErr)
		} else {
			execution.inspection = &inspection
		}
	}
	if _, update := updateDirection(execution.prepared.Action); update && runErr == nil && result.Status == "ok" {
		if cli.updateProgress != nil {
			if execution.prepared.RepairCurrent {
				fmt.Fprintln(cli.updateProgress, "Checking the repaired release...")
			} else {
				fmt.Fprintln(cli.updateProgress, "Checking the updated release...")
			}
		}
		inspection, checkErr := execution.prepared.Check(ctx)
		if checkErr == nil {
			execution.inspection = &inspection
			if inspection.Outcome.Status != releasetransition.StatusReady {
				checkErr = fmt.Errorf("%s; next: %s", inspection.Outcome.Message, inspection.Outcome.Retry)
				if execution.needsActivationRepair() {
					execution.repairPending = true
					checkErr = &activationRepairRequiredError{inspection: inspection}
				}
			}
		}
		if checkErr != nil {
			execution.failurePhase, execution.failureCode = execution.phase, "final_check_failed"
			if execution.repairPending {
				// Retain the typed boundary only for this exact completed result.
				runErr = checkErr
			} else {
				runErr = fmt.Errorf("final update check: %w", checkErr)
			}
		}
	}
	if (runErr != nil || result.Status != "ok") && !execution.repairPending {
		// A plain resume stays pinned to its target; name the explicit way out.
		execution.newerRelease = execution.prepared.NewerRelease(ctx)
	}
	return result, runErr
}

// Cleanup notices accompany the operation plan even with --yes, and remain in
// the result after switching releases. They never grant automatic file removal.
func (cli *CLI) printUpdateAgentCleanup(execution *releaseExecution) {
	for _, note := range execution.prepared.AgentCleanupConsequences() {
		fmt.Fprintln(cli.options.Stdout, note)
	}
}

func (cli *CLI) printUpdateResult(execution *releaseExecution, success bool) {
	preparation := execution.prepared.Action == releaseruntime.PrepareRollbackAction
	if _, update := updateDirection(execution.prepared.Action); !update && !preparation {
		return
	}
	output := cli.options.Stdout
	if preparation {
		if success {
			fmt.Fprintln(output, "\n  [ ok ] Profile runtimes prepared for rollback")
		} else {
			fmt.Fprintln(output, "\n  [FAIL] Rollback preparation did not complete")
		}
	} else if execution.repairPending && !execution.followup {
		fmt.Fprintln(output, "\n  Release is active; additional activation repair requires a fresh plan.")
	} else if execution.prepared.RepairCurrent {
		if success {
			fmt.Fprintln(output, "\n  [ ok ] Current release repaired successfully")
		} else {
			fmt.Fprintln(output, "\n  [FAIL] Current release repair did not complete successfully")
		}
		if !execution.followup && (success || execution.newerRelease.Command == "") {
			fmt.Fprintln(output, "  No newer release was checked or installed.")
		}
	} else if success {
		fmt.Fprintln(output, "\n  [ ok ] Update completed successfully")
	} else {
		fmt.Fprintln(output, "\n  [FAIL] Update did not complete successfully")
	}
	cli.printUpdateAgentCleanup(execution)
	outcome := execution.outcome
	if execution.inspection != nil {
		if execution.repairPending {
			for _, consequence := range execution.inspection.Assessment.Consequences {
				fmt.Fprintf(output, "  Remaining plan: %s\n", consequence)
			}
		}
		outcome = execution.inspection.Outcome
	} else if !preparation {
		fmt.Fprintln(output, "  Final readiness: not verified")
	}
	if outcome == nil {
		return
	}
	fmt.Fprintf(output, "  Status: %s\n  Active release: %s\n", outcome.Status, outcome.Active)
	if outcome.Previous != nil {
		fmt.Fprintf(output, "  Previous release: %s\n", *outcome.Previous)
	}
	fmt.Fprintf(output, "  %s\n", outcome.Message)
	if execution.inspection != nil {
		for _, blocker := range execution.inspection.Blockers {
			if blocker.Resource != "" {
				fmt.Fprintf(output, "  Blocked (%s): %s\n", blocker.Resource, blocker.Message)
			} else {
				fmt.Fprintf(output, "  Blocked: %s\n", blocker.Message)
			}
		}
	}
	for _, warning := range outcome.Warnings {
		fmt.Fprintf(output, "  Warning: %s\n", warning)
	}
	if execution.repairPending && !execution.followup {
		fmt.Fprintln(output, "  Next: run yard update to assess and authorize the remaining repair")
	} else if outcome.Retry != "" {
		fmt.Fprintf(output, "  Next: %s\n", outcome.Retry)
	} else if resumed := execution.prepared.ResumedUnfinished() && execution.updatePathHop() == nil; success && !execution.followup &&
		(execution.prepared.RepairCurrent || resumed) {
		next := "  Next: run yard update again to check for and install a newer release"
		if resumed {
			// The resumed transition may be one hop of an interrupted update path.
			next += "; an interrupted update path continues from here"
		}
		fmt.Fprintln(output, next)
	}
	// A migrated guard waits for its reboot even when a later update stage failed.
	if hostruntime.LocalNetworkManagerGuardRelevant() && hostruntime.LocalNetworkManagerRebootPending() {
		fmt.Fprintf(output, "  Next: %s\n", hostruntime.NetworkManagerRebootReminder)
	}
	if newer := execution.newerRelease; !success && newer.Command != "" {
		fmt.Fprintf(output, "  Newer release %s is available. A plain yard update resumes only the unfinished target;\n", newer.Version)
		fmt.Fprintln(output, "  to replace that update instead, review the newer release's plan, then apply it:")
		fmt.Fprintf(output, "    %s --check\n    %s\n", newer.Command, newer.Command)
	}
}

func (cli *CLI) refreshReleaseConfig(ctx context.Context, execution *releaseExecution) error {
	execution.phase = "refresh"
	var refreshErr error
	if execution.history != nil {
		if historyErr := execution.history.Advance(
			"refresh", execution.prepared.TargetRelease, execution.prepared.TargetVersion,
		); historyErr != nil {
			execution.failurePhase = "refresh"
			execution.failureCode = "history_write_failed"
			refreshErr = fmt.Errorf("persist update history: %w", historyErr)
		}
	}
	applier := cli.options.Config
	if applier == nil {
		environment := maps.Clone(cli.baseEnv)
		delete(environment, "YARD_ENGINE_PATH")
		applier = dispatcherConfigApplier{
			path: execution.prepared.ActiveLauncher, environment: environment,
			stdout: cli.options.Stdout, stderr: cli.options.Stderr, applyDrift: true,
		}
	}
	if applyErr := applier.ApplyConfig(ctx, execution.yard, nil); applyErr != nil {
		execution.failurePhase = "refresh"
		execution.failureCode = "refresh_failed"
		yard := execution.yard
		if yard == "default" {
			yard = ""
		}
		// Only release targets without activation reconcilers refresh here
		// (Prepared.RefreshConfigs), through a config apply child.
		retry := domain.RenderAction(domain.Action{Verb: domain.VerbConfigApply, Yard: yard})
		refreshErr = errors.Join(refreshErr, fmt.Errorf(
			"runtime activation completed, but refreshing materialized agent configuration failed: %w; retry with: %s",
			applyErr, retry,
		))
	}
	return refreshErr
}

func (cli *CLI) beginUpdateHistory(ctx context.Context, plan domain.OperationPlan, execution *releaseExecution) error {
	direction, ok := updateDirection(execution.prepared.Action)
	if !ok {
		return nil
	}
	recorder, err := cli.updateHistory(ctx).Begin(audit.UpdateRecord{
		OperationID: plan.OperationID, Direction: direction,
		SourceRelease: execution.prepared.SourceRelease, SourceVersion: execution.prepared.SourceVersion,
		TargetRelease: execution.prepared.TargetRelease, TargetVersion: execution.prepared.TargetVersion,
	})
	if err != nil {
		return err
	}
	execution.history = recorder
	execution.phase = "execute"
	return nil
}

func (cli *CLI) finishUpdateHistory(ctx context.Context, execution *releaseExecution, result domain.AdapterResult, runErr error) error {
	if execution == nil || execution.history == nil {
		return runErr
	}
	status, code := "success", ""
	terminalPhase := execution.phase
	executionFailed := runErr != nil || result.Status != "ok"
	if executionFailed {
		failurePhase := execution.failurePhase
		if failurePhase == "" {
			failurePhase = execution.phase
		}
		terminalPhase = failurePhase
		failureCode := execution.failureCode
		if failureCode == "" {
			failureCode = failurePhase + "_failed"
		}
		status, code = "failure", failureCode
	}
	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) ||
		(executionFailed && ctx.Err() != nil) {
		status, code = "interrupted", "context_cancelled"
	}
	historyErr := execution.history.Finish(terminalPhase, status, code, "", "")
	if historyErr != nil {
		historyErr = fmt.Errorf("persist update history: %w", historyErr)
	}
	if historyErr == nil {
		return runErr
	}
	return errors.Join(runErr, historyErr)
}

func (cli *CLI) recordUpdateTerminal(ctx context.Context, arguments []string, operationID, phase, status, code string, execution *releaseExecution) error {
	// Rollback preparation is not a release update and keeps no update history.
	if execution != nil && execution.prepared.Action == releaseruntime.PrepareRollbackAction {
		return nil
	}
	direction := "activate"
	for _, argument := range arguments {
		if argument == "--rollback" {
			direction = "rollback"
			break
		}
	}
	sourceRelease, sourceVersion := "", ""
	targetRelease, targetVersion := "", ""
	if execution != nil {
		sourceRelease, sourceVersion = execution.prepared.SourceRelease, execution.prepared.SourceVersion
		targetRelease, targetVersion = execution.prepared.TargetRelease, execution.prepared.TargetVersion
	}
	return cli.updateHistory(ctx).Terminal(audit.UpdateRecord{
		OperationID: operationID, Direction: direction,
		SourceRelease: sourceRelease, SourceVersion: sourceVersion,
		TargetRelease: targetRelease, TargetVersion: targetVersion,
	}, phase, status, code)
}

// updateHistoryGrace is how long a cancelled update still waits for the owner
// barrier to record its outcome.
const updateHistoryGrace = 250 * time.Millisecond

func (cli *CLI) updateHistory(ctx context.Context) audit.UpdateHistory {
	home := cli.env["SUBYARD_HOME"]
	if home == "" {
		operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
		if operatorHome == "" {
			operatorHome = cli.env["HOME"]
		}
		if operatorHome != "" {
			home = filepath.Join(operatorHome, ".subyard")
		}
	}
	clock := cli.options.Clock
	admit := cli.auditWriteAdmission(home)
	admitUntilCancelled := func(context.Context) (func(), bool, error) {
		wait, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(ctx, func() { time.AfterFunc(updateHistoryGrace, cancel) })()
		return admit(wait)
	}
	return audit.UpdateHistory{Home: home, BeforeWrite: admitUntilCancelled, Now: func() time.Time {
		if clock != nil {
			return clock.Now()
		}
		return time.Now()
	}}
}

func updateDirection(action domain.ActionID) (string, bool) {
	switch action {
	case "update.activate":
		return "activate", true
	case "update.rollback":
		return "rollback", true
	default:
		return "", false
	}
}
