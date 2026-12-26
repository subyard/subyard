package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type initMode uint8

const (
	initReconcile initMode = iota
	initConfigs
	initReset
)

const forwardedSSHAgentConsequence = "SSH agent forwarding enables git push and other host access from " +
	"inside the yard with the forwarded, write-enabled credential while the SSH session is active. " +
	"No private key is copied into the yard, but any process that can reach the forwarded agent can " +
	"exercise it; agent ask-rules are a UX safeguard, not a security boundary"

type initArguments struct {
	adopt   bool
	mode    initMode
	profile string
	// consentFD carries a config apply parent's consent to init --configs.
	consentFD int
}

type initBootstrap struct {
	source     *profile.Source
	profile    string
	sourcePath string
	targetPath string
	content    []byte
}

type initExecution struct {
	// approvedPersist binds provisioning to the persist plan confirmed by init.
	approvedPersist *string
	adoption        *initYardAdoption
	// legacyLeftover says a registered yard still has a legacy record to remove.
	legacyLeftover       bool
	resourceCommand      string
	resourceArguments    []string
	provisionProfile     string
	requestedProfile     string
	profileProvision     *profiles.Provision
	profileSetup         *initProfileSet
	operationID          string
	integrationSelection *initIntegrationSelection
	powerPaths           *config.PowerPathsWrite
	integrationBaseline  *initIntegrationBaseline
	integrationAdoption  setup.IntegrationAdoption
	integrationWarnings  []string
	loaded               config.Loaded
	mode                 initMode
	bootstrap            *initBootstrap
	plan                 application.ReconcilePlan
	approvedPlan         application.ReconcilePlan
	approvedFinalize     application.ReconcilePlan
	inputBaseline        *ownerInputBaseline
	teardownResources    []ports.TeardownResource
	resetBaseline        *teardown.ResetBaseline
	platform             ports.InitPlatform
	configConsent        *ports.ConfigConsent
	powerYards           []domain.Context
	hostID               string
	hostIDPending        bool
	configsChanged       bool
	hooksApplicable      bool
	// pendingRecords are this yard's recorded yard-scoped runtime failures, which
	// a converged init retires, so an otherwise converged init is not a no-op.
	pendingRecords []string
	// refreshingRecords belong to owners this init applies; each goes only if
	// its refreshed runtime then converges.
	refreshingRecords     []string
	orphanIngress         *resources.OrphanIngress
	orphanIngressDeferred bool
	runtimePlan           setup.RuntimePlan
	hookPlan              setup.HookPlan
	hookProjects          []domain.ProjectRecord
	// extrasDetach names the owned extras devices the extras stage detaches.
	extrasDetach setup.ExtrasDetach
	// routeRemoval names the route mounts the instance stage removes.
	routeRemoval []string
	// kvmDetach reports that the instance stage detaches the core kvm device.
	kvmDetach bool
	// networkPairs are the declared pairs the network-policy stage saves
	// and removes under isolation.
	networkPairs [2][]yardnetwork.Pair
	// networkServices are the declared host and LAN services the
	// network-policy stage saves and removes under isolation.
	networkServices [2][]yardnetwork.HostService
	// networkStage is the plan of the network-policy stage, or why init
	// could not plan it.
	networkStage    yardnetwork.StagePlan
	networkStageErr error
	// networkDefault says the stage enables isolation on this new host;
	// networkMayDefault that it may, on a host init cannot read before it.
	networkDefault, networkMayDefault bool
	// hostPackages are the packages that the pending Incus stage installs.
	hostPackages []string
	// bridgeConversion records whether the Incus stage turns off the owned
	// bridge's IPv4 filter on a host inside a user namespace.
	bridgeConversion setup.BridgeConversion
}

type initExecutionLockKey struct{}
type initExecutionBoundary struct {
	execution *initExecution
	active    bool
	assessed  bool
}

// The marker belongs to this call and exact execution, never a retained plan.
func (execution *initExecution) lock(ctx context.Context) (context.Context, func(), error) {
	boundary, _ := ctx.Value(initExecutionLockKey{}).(*initExecutionBoundary)
	if boundary != nil && boundary.active && boundary.execution == execution {
		return ctx, func() {}, nil
	}
	unlock, err := lockIntegrationYard(ctx, execution.loaded)
	if err != nil {
		return ctx, nil, err
	}
	boundary = &initExecutionBoundary{execution: execution, active: true}
	return context.WithValue(ctx, initExecutionLockKey{}, boundary), func() {
		boundary.active, boundary.assessed = false, false
		unlock()
	}, nil
}

func (execution *initExecution) refreshOrphanIngress(ctx context.Context, cli *CLI) error {
	err := execution.orphanIngress.Refresh(ctx, cli.resourceService(), execution.loaded)
	if execution.orphanIngressDeferred && errors.Is(err, resources.ErrOrphanIngressDeferred) {
		return nil
	}
	return err
}

func (execution *initExecution) finishDeferredOrphanIngress(ctx context.Context, cli *CLI, output io.Writer) error {
	if !execution.orphanIngressDeferred {
		return nil
	}
	if err := execution.orphanIngress.Refresh(ctx, cli.resourceService(), execution.loaded); err != nil {
		if errors.Is(err, domain.ErrPlanStale) {
			return fmt.Errorf("%w: deselected public ingress was discovered after owner Incus access was restored; rerun init for a new assessment and approval", domain.ErrPlanStale)
		}
		return fmt.Errorf("inspect deselected public ingress after restoring owner Incus access: %w", err)
	}
	return nil
}

// approvedStages projects only authorization captured during read-only prepare.
func (execution *initExecution) approvedStages(stage application.ReconcileStage) application.ReconcilePlan {
	for _, step := range execution.approvedPlan.Steps {
		if step.Stage == stage {
			return application.ReconcilePlan{Steps: []application.ReconcileStep{step}}
		}
	}
	return application.ReconcilePlan{}
}

type initReporter struct{ output io.Writer }

func (reporter initReporter) StageSkipped(stage application.ReconcileStage) {
	fmt.Fprintf(reporter.output, "  [ .. ] %s (already converged)\n", stage.ID)
}

func (reporter initReporter) StageStarted(stage application.ReconcileStage) {
	fmt.Fprintf(reporter.output, "  [ .. ] %s\n", stage.ID)
}

func parseInitArguments(arguments []string) (initArguments, error) {
	request := initArguments{mode: initReconcile, consentFD: -1}
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "-y", "--yes":
		case "--config-consent-fd":
			fd, err := strconv.Atoi(strings.Join(arguments[index+1:min(index+2, len(arguments))], ""))
			if err != nil || fd < 3 || request.consentFD >= 0 {
				return initArguments{}, errors.New("--config-consent-fd needs one open descriptor")
			}
			request.consentFD = fd
			index++
		case "--adopt":
			if request.adopt {
				return initArguments{}, errors.New("--adopt may be specified only once")
			}
			request.adopt = true
		case "--continue-legacy":
			return initArguments{}, errors.New("--continue-legacy was removed; run yard init instead")
		case "--configs":
			if request.mode == initReset || request.profile != "" {
				return initArguments{}, errors.New("--configs, --reset and --profile cannot be used together")
			}
			request.mode = initConfigs
		case "--reset":
			if request.mode == initConfigs || request.profile != "" {
				return initArguments{}, errors.New("--configs, --reset and --profile cannot be used together")
			}
			request.mode = initReset
		case "--profile":
			if index+1 >= len(arguments) {
				return initArguments{}, errors.New("--profile needs a value")
			}
			index++
			if request.profile != "" {
				return initArguments{}, errors.New("--profile may be specified only once")
			}
			if request.mode != initReconcile {
				return initArguments{}, errors.New("--configs, --reset and --profile cannot be used together")
			}
			request.profile = arguments[index]
			if !domain.SafeName(request.profile) {
				return initArguments{}, fmt.Errorf("invalid profile %q", request.profile)
			}
		default:
			return initArguments{}, fmt.Errorf("unknown option %q", argument)
		}
	}
	if request.consentFD >= 0 && request.mode != initConfigs {
		return initArguments{}, errors.New("--config-consent-fd is only for init --configs")
	}
	if request.adopt && (request.mode != initReconcile || request.profile != "") {
		return initArguments{}, errors.New("--adopt cannot be combined with --configs, --reset or --profile")
	}
	return request, nil
}

// errYardNameIDShape keeps yard names apart from stable yard IDs.
var errYardNameIDShape = errors.New("a new yard name cannot have the form of a stable yard ID (a UUID); choose another name")

func (cli *CLI) loadInitContext(
	yard string,
	explicit bool,
	arguments []string,
) (config.Loaded, *initBootstrap, error) {
	request, err := parseInitArguments(arguments)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	if request.profile == "" {
		loaded, err := cli.loadContext(yard)
		if errors.Is(err, config.ErrUnknownYard) && explicit && yard != "" && yard != "default" && request.mode == initReconcile && !request.adopt {
			if domain.YardIDShape(yard) {
				return config.Loaded{}, nil, errYardNameIDShape
			}
			return cli.loadEmptyNamedYard(yard)
		}
		if err == nil && request.adopt && loaded.Context.AccessKind != domain.AccessLocal {
			return config.Loaded{}, nil, errors.New("--adopt must run locally through the installed owner launcher")
		}
		return loaded, nil, err
	}
	pkg, err := profile.ResolvePackage(cli.options.RepositoryRoot, request.profile)
	if errors.Is(err, os.ErrNotExist) {
		return config.Loaded{}, nil, domain.UsageError{Cause: fmt.Errorf("unknown profile %q", request.profile)}
	}
	if err != nil {
		return config.Loaded{}, nil, fmt.Errorf("inspect profile preset: %w", err)
	}
	if !explicit || yard == "" || yard == "default" {
		return config.Loaded{}, nil, errors.New("--profile requires selecting a non-default yard with -Y")
	}
	if pkg.PresetError != nil {
		return config.Loaded{}, nil, fmt.Errorf("inspect profile preset: %w", pkg.PresetError)
	}
	if pkg.Preset == nil {
		return config.Loaded{}, nil, &config.SourceError{Key: "YARD_TEMPLATE", Role: "init profile", Reason: "selected profile has no named-yard preset"}
	}
	source := pkg.Preset.Path
	content, err := pkg.Preset.Read()
	if err != nil {
		return config.Loaded{}, nil, fmt.Errorf("read profile preset: %w", err)
	}
	operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
	if operatorHome == "" {
		operatorHome = cli.env["HOME"]
	}
	configHome, err := config.ResolveConfigHome(operatorHome, cli.env)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	target := filepath.Join(configHome, "yards", yard, "config.env")
	existingPath, existingErr := config.FindYardRegistrationFile(configHome, yard)
	if existingErr == nil {
		existing, err := cli.resolveContextWithYardSettings(yard, existingPath)
		if err != nil {
			return config.Loaded{}, nil, err
		}
		if existing.Context.AccessKind != domain.AccessLocal {
			return config.Loaded{}, nil, errors.New("--profile is only supported for local yards")
		}
		preset, err := cli.resolveContextWithYardSettings(yard, source)
		if err != nil {
			return config.Loaded{}, nil, err
		}
		if preset.Context.AccessKind != domain.AccessLocal {
			return config.Loaded{}, nil, errors.New("--profile is only supported for local yards")
		}
		if name := cli.firstInitProfileConflict(existing, existingPath, preset, source); name != "" {
			return config.Loaded{}, nil, fmt.Errorf(
				"named yard %q conflicts with profile %q at setting %s; use plain init for an intentionally customized yard",
				yard, request.profile, name,
			)
		}
		if name := cli.firstInitProfileOverride(existing, preset, source); name != "" {
			return config.Loaded{}, nil, fmt.Errorf(
				"command environment overrides profile %q at setting %s",
				request.profile, name,
			)
		}
		cli.adoptContext(existing)
		return existing, nil, nil
	} else if !errors.Is(existingErr, config.ErrUnknownYard) {
		return config.Loaded{}, nil, fmt.Errorf("inspect named-yard definition: %w", existingErr)
	} else if domain.YardIDShape(yard) {
		return config.Loaded{}, nil, errYardNameIDShape
	}
	loaded, err := cli.loadContextWithYardSettings(yard, source)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return config.Loaded{}, nil, errors.New("--profile is only supported for local yards")
	}
	if name := cli.firstInitProfileOverride(loaded, loaded, source); name != "" {
		return config.Loaded{}, nil, fmt.Errorf(
			"command environment overrides profile %q at setting %s",
			request.profile, name,
		)
	}
	return loaded, &initBootstrap{
		profile: request.profile, sourcePath: source, targetPath: target, content: content, source: pkg.Preset,
	}, nil
}

func (cli *CLI) firstInitProfileOverride(
	loaded config.Loaded,
	preset config.Loaded,
	presetPath string,
) string {
	presetValues := yardAssignments(preset, presetPath)
	names := make([]string, 0, len(presetValues))
	for name := range presetValues {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if cli.initProfileEndpointSetting(preset, name) {
			for _, resolution := range loaded.Settings[name].Resolutions {
				if resolution.Scope == string(config.ScopeYard) && resolution.Status != "unset" {
					presetValues[name] = resolution.Value
				}
			}
		}
		if loaded.Environment[name] != presetValues[name] {
			return name
		}
	}
	return ""
}

func (cli *CLI) firstInitProfileConflict(
	existing config.Loaded,
	existingPath string,
	preset config.Loaded,
	presetPath string,
) string {
	existingValues := yardAssignments(existing, existingPath)
	presetValues := yardAssignments(preset, presetPath)
	names := make([]string, 0, len(presetValues))
	for name := range presetValues {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if cli.initProfileEndpointSetting(preset, name) {
			continue
		}
		if value, ok := existingValues[name]; !ok || value != presetValues[name] {
			return name
		}
	}
	return ""
}

func yardAssignments(loaded config.Loaded, path string) map[string]string {
	values := map[string]string{}
	path = filepath.Clean(path)
	for name, trace := range loaded.Settings {
		for _, resolution := range trace.Resolutions {
			if resolution.Scope == string(config.ScopeYard) &&
				resolution.Status != "unset" && filepath.Clean(resolution.Path) == path {
				values[name] = resolution.Value
			}
		}
	}
	return values
}

func (cli *CLI) initPlatform(loaded config.Loaded, powerYards []domain.Context) ports.InitPlatform {
	return cli.initPlatformWithDispatcher(loaded, powerYards, cli.options.DispatcherPath)
}

// setupPlatform is initPlatform as init plans and runs it.
func (cli *CLI) setupPlatform(loaded config.Loaded, powerYards []domain.Context) ports.InitPlatform {
	return asSetupPlatform(cli.initPlatform(loaded, powerYards))
}

func asSetupPlatform(platform ports.InitPlatform) ports.InitPlatform {
	if runtime, ok := platform.(reconcileruntime.Runtime); ok {
		return reconcileruntime.SetupPlatform{Runtime: runtime}
	}
	return platform
}

func (cli *CLI) initPlatformWithDispatcher(
	loaded config.Loaded,
	powerYards []domain.Context,
	dispatcherPath string,
) ports.InitPlatform {
	if cli.options.InitPlatform != nil {
		return cli.options.InitPlatform
	}
	environment := structuredCommandContext(loaded)
	if cli.retainedAdapterCompatibility {
		config.AddLegacySettingAliases(environment)
	}
	environment["SUBYARD_DISPATCHER_PATH"] = dispatcherPath
	environment["SUBYARD_POWER_ENGINE_SOURCE"] = dispatcherPath
	networkYards := powerYards
	if len(networkYards) == 0 {
		networkYards = []domain.Context{loaded.Context}
	}
	incusPort, executor := cli.statusPorts()
	configWriter, _ := incusPort.(ports.InstanceConfigWriter)
	networkPolicy := cli.networkService(networkYards)
	if networkPolicy != nil {
		networkPolicy.DefaultOn = cli.initDefaultIsolation
	}
	if networkPolicy != nil && networkPolicy.PairSource == nil {
		// Under isolation, the network-policy stage saves the pairs that this
		// yard's profiles declare; other yards keep their saved pairs.
		self := networkYard(loaded.Context)
		networkPolicy.PairSource = func(yard yardnetwork.Yard) ([]yardnetwork.Pair, bool, error) {
			if yard != self {
				return nil, false, nil
			}
			pairs, err := cli.declaredPairs(yard.Name, loaded)
			return pairs, err == nil, err
		}
	}
	if networkPolicy != nil && networkPolicy.ServiceSource == nil {
		// Likewise this yard's host and LAN services; saving them applies
		// the host egress rules through the root helper at once.
		self := networkYard(loaded.Context)
		networkPolicy.ServiceSource = func(yard yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
			if yard != self {
				return nil, false, nil
			}
			services, err := cli.declaredServices(yard.Name, loaded)
			return services, err == nil, err
		}
		if networkPolicy.ApplyEgressAsRoot == nil {
			networkPolicy.ApplyEgressAsRoot = cli.applyEgressAsRoot
		}
	}
	return cli.activation.runtime(reconcileruntime.Runtime{
		Profiles:          loaded.Catalog.Profiles(),
		Integrations:      loaded.Catalog.Integrations(),
		RepositoryRoot:    cli.options.RepositoryRoot,
		Environment:       environmentList(cli.env, environment),
		LaunchEnvironment: environmentList(cli.baseEnv, nil),
		Stdin:             cli.options.Stdin,
		Stdout:            cli.options.Stderr,
		Stderr:            cli.options.Stderr,
		Incus:             incusPort,
		NetworkPolicy:     networkPolicy,
		ConfigWriter:      configWriter,
		Executor:          executor,
		Yard:              loaded.Context,
		PowerYards:        powerYards,
		SRVPool:           loaded.Environment["SRV_POOL"],
		SRVVolume:         loaded.Environment["SRV_VOLUME"],
		PersistFinishOnly: cli.releaseTransitionChild || cli.activation != nil,
		UnreadInstalled:   loaded.Integrations.Unread,
	})
}

func (cli *CLI) powerYardContexts(current config.Loaded) ([]domain.Context, error) {
	return cli.powerYardContextsLocked(current, false)
}

// powerYardContextsLocked returns every registered local yard and refuses,
// naming each yard that does not load, when it cannot: what plans or applies
// a change needs the complete set. Only reports use reportYardContexts.
func (cli *CLI) powerYardContextsLocked(current config.Loaded, locked bool) ([]domain.Context, error) {
	contexts, unread, err := cli.readYardContexts(current, locked)
	refusals := yardnetwork.UnreadRefusals(unread, func(names []string, cause error) error {
		for index, name := range names {
			names[index] = strconv.Quote(name)
		}
		return fmt.Errorf("load power context %s: %w", strings.Join(names, ", "), cause)
	})
	if err := domain.CollectOrderedRefusals(append(refusals, err)...); err != nil {
		return nil, err
	}
	return contexts, nil
}

// readYardContexts returns the registered local yards that load and, apart,
// each registered yard that does not. The error says that some registrations
// could not be listed.
func (cli *CLI) readYardContexts(current config.Loaded, locked bool) ([]domain.Context, []yardnetwork.UnreadYard, error) {
	configHome := current.Context.Paths.ConfigHome
	// A broken registration keeps its name here, and loading it says why.
	names, namesErr := config.LocalBatchYardNames(configHome)
	var unread []yardnetwork.UnreadYard
	operatorHome := current.Context.Paths.OperatorHome
	result := make([]domain.Context, 0, len(names))
	for _, name := range names {
		environment := make(map[string]string, len(cli.baseEnv))
		for key, value := range cli.baseEnv {
			environment[key] = value
		}
		environment["SUBYARD_OPERATOR_HOME"] = operatorHome
		environment["SUBYARD_CONFIG_HOME"] = current.Context.Paths.ConfigHome
		environment["SUBYARD_HOME"] = current.Context.Paths.DataHome
		loaded, err := config.Load(config.LoadOptions{
			Catalog:        &cli.catalog,
			RepositoryRoot: cli.options.RepositoryRoot,
			OperatorHome:   operatorHome,
			YardName:       name,
			Environment:    environment,
			ConfigLocked:   locked,
		})
		if err != nil {
			unread = append(unread, yardnetwork.UnreadYard{Name: name, Err: err})
			continue
		}
		if loaded.Context.AccessKind != domain.AccessRemote {
			result = append(result, loaded.Context)
		}
	}
	return result, unread, namesErr
}

func (execution *initExecution) prepareStageObservations(ctx context.Context, stages []application.ReconcileStage, batchReady bool, diagnostics io.Writer) error {
	runtime, nativeRuntime := execution.platform.(setup.Platform)
	runtimeStage := slices.IndexFunc(stages, func(stage application.ReconcileStage) bool { return stage.ID == ports.ReconcileStageProfileRuntimes })
	prepareRuntimeStage := nativeRuntime && execution.mode != initReset && runtimeStage > 0 && runtimeStage == len(stages)-1 && stages[runtimeStage].Label != ""
	planningStages := stages
	if prepareRuntimeStage {
		planningStages = stages[:len(stages)-1]
	}
	// The network-policy stage is planned once: its observation, its
	// disclosure and its refusals. A conditional stage or a reset refuses
	// only a foreign port on the yard's bridge.
	observations := map[ports.ReconcileStageID]ports.ReconcileStageObservation{}
	var stageRefusal, bridgeRefusal error
	execution.networkStage, execution.networkStageErr = yardnetwork.StagePlan{}, nil
	if nativeRuntime && runtime.HasNetworkPolicy() {
		execution.networkStage, execution.networkStageErr = runtime.NetworkStage(ctx)
		if execution.networkStageErr == nil {
			converged, err := runtime.NetworkStageConverged(ctx, execution.networkStage)
			observations[ports.ReconcileStageNetworkPolicy] = ports.ReconcileStageObservation{Converged: converged && err == nil}
			stageRefusal, bridgeRefusal = err, execution.networkStage.Bridge
		}
	}
	stageErr := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("check init stage %q: %w", ports.ReconcileStageNetworkPolicy, err)
	}
	if execution.mode == initReset {
		execution.plan.Steps = make([]application.ReconcileStep, 0, len(stages))
		for _, stage := range stages {
			execution.plan.Steps = append(execution.plan.Steps, application.ReconcileStep{Stage: stage, Conditional: true})
		}
	} else {
		var err error
		var runner ports.ReconcileStageRunner = execution.platform
		if batchReady {
			runner = initReadyStageObserver(ctx, runtime, execution.loaded.Context, diagnostics, planningStages, observations)
		}
		execution.plan, err = (application.Reconciler{Stages: planningStages, Runner: runner}).PlanObserved(ctx, observations)
		if err != nil {
			return domain.CollectRefusals(err, stageErr(bridgeRefusal))
		}
	}
	if slices.ContainsFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
		return step.Stage.ID == ports.ReconcileStageNetworkPolicy && !step.Conditional
	}) {
		bridgeRefusal = stageRefusal
	}
	// Every other assessment still runs: init reports all its refusals.
	networkRefusal := stageErr(bridgeRefusal)
	execution.approvedFinalize = application.ReconcilePlan{Steps: []application.ReconcileStep{{Stage: application.FinalizeStage(), Conditional: true}}}
	if nativeRuntime {
		unavailable := len(execution.plan.Steps) != 0 && !execution.plan.Steps[0].Converged
		dependent := slices.ContainsFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
			return step.Stage.ID == ports.ReconcileStageProvision && !step.Converged
		})
		var err error
		execution.runtimePlan, err = runtime.PrepareProfileRuntimes(ctx, unavailable, execution.mode == initReset, dependent)
		if err != nil {
			if prepareRuntimeStage && execution.plan.Pending() == 0 {
				err = fmt.Errorf("check init stage %q: %w", ports.ReconcileStageProfileRuntimes, err)
			}
			return domain.CollectRefusals(networkRefusal, err)
		}
		if prepareRuntimeStage {
			step := application.ReconcileStep{Stage: stages[len(stages)-1], Conditional: execution.plan.Pending() != 0}
			if !step.Conditional {
				step.Converged = runtime.PreparedProfileRuntimesConverged(execution.runtimePlan)
			}
			execution.plan.Steps = append(execution.plan.Steps, step)
		}
		if err := execution.assessExtrasDetach(ctx, runtime); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		if err := execution.assessRouteRemoval(ctx, runtime); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		if err := domain.CollectRefusals(networkRefusal, execution.recordNetworkStage(runtime)); err != nil {
			return err
		}
		if err := domain.CollectRefusals(execution.assessHostPackages(runtime), execution.assessBridgeConversion(ctx, runtime)); err != nil {
			return domain.CollectRefusals(networkRefusal, err)
		}
		execution.platform = runtime.WithRuntimePlan(execution.runtimePlan)
	}
	if networkRefusal != nil {
		return networkRefusal
	}
	execution.approvedPlan = application.ReconcilePlan{Steps: slices.Clone(execution.plan.Steps)}
	return nil
}

func (cli *CLI) prepareInitExecution(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
	bootstrap *initBootstrap,
) (*initExecution, error) {
	owners, ownershipErr := cli.observeInitNativeOwner(ctx, loaded, arguments)
	if err := domain.CollectRefusals(cli.checkNativeTargets(loaded, false, owners), ownershipErr); err != nil {
		return nil, err
	}
	return cli.prepareInitExecutionPlan(ctx, loaded, arguments, bootstrap, false)
}

func (cli *CLI) prepareInitExecutionPlan(ctx context.Context, loaded config.Loaded, arguments []string, bootstrap *initBootstrap, ordinary bool) (*initExecution, error) {
	request, err := parseInitArguments(arguments)
	if err != nil {
		return nil, err
	}
	projectName := loaded.Context.IncusProject
	// Incus further restricts the lowercase names accepted by the setting catalog.
	if len(projectName) < 2 || len(projectName) > 64 || !domain.SafeName(projectName) || strings.ContainsRune(projectName, '_') || projectName[len(projectName)-1] == '-' {
		return nil, fmt.Errorf("invalid effective INCUS_PROJECT %q for yard %q: must use lowercase letters, digits or hyphens, start and end with a letter or digit, and be 2-64 bytes long; set a valid INCUS_PROJECT override", projectName, loaded.Context.YardName)
	}
	mode := request.mode
	baseline, err := captureInitIntegrationBaseline(loaded)
	if err != nil {
		return nil, err
	}
	var selection *initIntegrationSelection
	// The durable release transition owns restricted-role registration bytes and
	// paths until verification. Public init can adopt them after it completes.
	transitionOwnsRegistration := cli.releaseTransitionChild && !loaded.Integrations.AllowsCodingTools
	if mode != initConfigs && !transitionOwnsRegistration {
		loaded, selection, err = cli.prepareInitIntegrationSelection(ctx, loaded, bootstrap)
		if err != nil {
			return nil, err
		}
	}
	if mode != initConfigs {
		if selectionErr := reconcileruntime.ValidateBubblewrapSelection(loaded.Environment["BWRAP_APPARMOR"], loaded.Environment["CODING_TOOL_INTEGRATIONS"]); selectionErr != nil {
			_, provisionErr := cli.setupPlatform(loaded, nil).CheckStage(ctx, ports.ReconcileStageProvision)
			if errors.Is(provisionErr, selectionErr) {
				return nil, provisionErr
			}
			return nil, domain.CollectRefusals(selectionErr, provisionErr)
		}
	}
	var platform ports.InitPlatform
	var powerYards []domain.Context
	if cli.options.InitPlatform != nil {
		platform = asSetupPlatform(cli.options.InitPlatform)
	} else {
		powerYards, err = cli.powerYardContexts(loaded)
		if err != nil {
			return nil, err
		}
		platform = cli.setupPlatform(loaded, powerYards)
	}
	execution := &initExecution{
		requestedProfile: request.profile, loaded: loaded, mode: mode, bootstrap: bootstrap, platform: platform, powerYards: powerYards,
		integrationSelection: selection, integrationBaseline: baseline, configConsent: cli.configConsent,
	}
	if request.consentFD >= 0 {
		if execution.configConsent, err = readConfigConsent(request.consentFD); err != nil {
			return nil, err
		}
	}
	if mode != initConfigs {
		execution.powerPaths, err = cli.catalog.PlanCommandPowerPathsWrite(loaded, cli.baseEnv)
		if err != nil {
			return nil, err
		}
	}
	if runtime, ok := execution.platform.(setup.Platform); ok {
		if mode == initReset {
			execution.resetBaseline, err = cli.teardown().PrepareReset(ctx, loaded)
			if err != nil {
				return nil, err
			}
			execution.teardownResources = execution.resetBaseline.Resources()
		}
		execution.platform = runtime.WithInitApproval(execution.approval())
	}
	if mode == initReconcile && cli.options.InitPlatform == nil {
		execution.orphanIngress, err = cli.resourceService().PrepareOrphanIngress(ctx, loaded)
		if errors.Is(err, resources.ErrOrphanIngressDeferred) {
			execution.orphanIngressDeferred = true
		} else if err != nil {
			return nil, fmt.Errorf("inspect deselected public ingress: %w", err)
		}

	}
	if bootstrap == nil && mode == initReconcile && slices.Equal(baseline.Selection.Requested, loaded.Integrations.Requested) {
		execution.platform, execution.integrationAdoption, err = prepareSetupIntegrationAdoption(ctx, baseline.Selection, execution.platform)
		if err != nil {
			return nil, err
		}
		if runtime, ok := execution.platform.(setup.Platform); ok && loaded.Integrations.AllowsCodingTools {
			execution.integrationWarnings, err = runtime.IntegrationOwnershipNotices(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	execution.hostID, execution.hostIDPending, err = configsync.ResolveHostID(
		loaded.Context.Paths.ConfigHome, loaded.Environment,
	)
	if err != nil {
		return nil, err
	}
	if err := cli.prepareYardAdoption(ctx, execution, request, ordinary); err != nil {
		return nil, err
	}
	if mode == initConfigs {
		if err := execution.checkReleaseConfigOwnership(ctx, cli); err != nil {
			return nil, err
		}
		converged, err := execution.platform.ConfigsConverged(ctx)
		if err != nil {
			return nil, fmt.Errorf("inspect agent configuration: %w", err)
		}
		execution.configsChanged = !converged
		return execution, nil
	}
	if err := execution.prepareStageObservations(ctx, application.InitStages(loaded.Context), ordinary && cli.initBatchEligible(execution), cli.options.Stderr); err != nil {
		return nil, err
	}
	if runtime, ok := execution.platform.(setup.Platform); ok {
		// An approved instance repair can temporarily boot an intentionally stopped
		// yard. Capture bounded conditional hooks before that prerequisite runs.
		unavailable := len(execution.plan.Steps) != 0 && !execution.plan.Steps[0].Converged
		temporaryPower := slices.ContainsFunc(execution.approvedPlan.Steps, func(step application.ReconcileStep) bool {
			return step.Stage.ID == ports.ReconcileStageInstance && !step.Converged
		})
		execution.hookPlan, err = runtime.PrepareProjectHooks(ctx, unavailable || mode == initReset, temporaryPower)
		if err != nil {
			return nil, err
		}
		store, err := state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
		if err != nil {
			return nil, err
		}
		execution.hookProjects, err = store.List(ctx)
		if err != nil {
			return nil, err
		}
		execution.hookPlan.CaptureOwnerProjects(execution.hookProjects)
		runtime = runtime.WithHookPlan(execution.hookPlan)
		if err := runtime.PrepareProjectMetadata(ctx); err != nil {
			return nil, err
		}
		execution.platform = runtime
	}
	// While the Incus stage needs repair no runtime is observed now; every
	// recorded owner is planned for conditional retirement, which observes it
	// afresh after the repair.
	if len(execution.plan.Steps) == 0 || execution.plan.Steps[0].Converged {
		execution.pendingRecords, execution.refreshingRecords, err = execution.pendingRecordStates(ctx, cli)
	} else if loaded.Context.AccessKind == domain.AccessLocal {
		execution.refreshingRecords, err = yardActivationPendingRecords(loaded.Context.Paths.ConfigHome, loaded.Context.YardName, cli.yardScopedRuntimeIDs())
	}
	if err != nil {
		return nil, err
	}
	if execution.hooksOnly() {
		execution.hooksApplicable, err = execution.projectHooksApplicable(ctx, cli, true)
		if err != nil {
			return nil, err
		}
	}
	if execution.plan.Pending() != 0 || bootstrap != nil {
		if err := execution.platform.Preflight(ctx, mode == initReset); err != nil {
			return nil, fmt.Errorf("host preflight failed: %w", err)
		}
	}
	return execution, nil
}

func (execution *initExecution) consequences() []string {
	if execution.hooksOnly() {
		return []string{"restore missing registered project metadata and retry installed project hooks once for active resources"}
	}
	hostIDConsequences := execution.profileProvisionConsequences()
	if execution.adopting() {
		hostIDConsequences = append(hostIDConsequences, "register the assessed existing yard, then reconcile the approved init stages", "allow a later yard teardown --full to delete this project with its workloads and data; unproven shared infrastructure and host namespaces gain no deletion ownership", "remove any legacy continuation record of this yard after verified registration")
	}
	if execution.legacyLeftover {
		hostIDConsequences = append(hostIDConsequences, "remove the unused legacy continuation record of this registered yard")
	}
	hostIDConsequences = append(hostIDConsequences, integrationAdoptionConsequences(execution.loaded.Context.YardName, execution.integrationAdoption)...)
	hostIDConsequences = append(hostIDConsequences, execution.profileSetup.consequences()...)
	if execution.integrationSelection != nil {
		hostIDConsequences = append(hostIDConsequences, "record the selected yard's requested integration set")
	}
	if execution.powerPaths != nil {
		hostIDConsequences = append(hostIDConsequences, "persist effective command power paths as desired host settings; retain them if later initialization fails")
	}
	if execution.bootstrap != nil {
		hostIDConsequences = append(hostIDConsequences, execution.bootstrap.description())
	}
	if execution.hostIDPending {
		hostIDConsequences = append(hostIDConsequences, "record owner HostID "+execution.hostID)
	}
	hostIDConsequences = append(hostIDConsequences, execution.orphanIngress.Consequences()...)
	if execution.mode == initReconcile {
		if execution.runtimePlan != nil {
			hostIDConsequences = append(hostIDConsequences, execution.runtimePlan.Consequences()...)
		}
	}
	if execution.orphanIngressDeferred {
		hostIDConsequences = append(hostIDConsequences,
			"restore owner Incus access and inspect deselected public ingress; any discovered route requires a new init approval")
	}
	switch execution.mode {
	case initConfigs:
		return append(hostIDConsequences, "refresh in-yard agent instructions and default configs")
	case initReset:
		result := []string{"delete the yard instance and its disk data"}
		for _, step := range execution.plan.Steps {
			result = execution.appendStageConsequences(result, step)
		}
		return append(hostIDConsequences, result...)
	default:
		result := make([]string, 0, execution.plan.Pending())
		for _, step := range execution.plan.Steps {
			if !step.Converged {
				result = execution.appendStageConsequences(result, step)
			}
		}
		return append(hostIDConsequences, result...)
	}
}

func (execution *initExecution) appendStageConsequences(
	result []string,
	step application.ReconcileStep,
) []string {
	result = append(result, step.Stage.Label)
	if step.Stage.ID == ports.ReconcileStageIncus {
		if disclosure := execution.hostPackagesConsequence(); disclosure != "" {
			result = append(result, disclosure)
		}
		if disclosure := execution.bridgeConversionConsequence(); disclosure != "" {
			result = append(result, disclosure)
		}
	}
	if step.Stage.ID == ports.ReconcileStageProvision {
		if disclosure := execution.bubblewrapProvisionConsequence(); disclosure != "" {
			result = append(result, disclosure)
		}
	}
	if step.Stage.ID == ports.ReconcileStageSSH && execution.loaded.Context.ForwardSSHAgent {
		result = append(result, forwardedSSHAgentConsequence)
	}
	return result
}

func (execution *initExecution) actionPlan() (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil {
		return "", domain.ActionDelta{}, errors.New("init execution is required")
	}
	action := domain.ActionID("yard.init.reconcile")
	changed := execution.powerPaths != nil || execution.adopting() || execution.legacyLeftover || execution.profileSetup != nil || execution.profileProvisionChanged() || execution.plan.Pending() != 0 || execution.bootstrap != nil || execution.hostIDPending || execution.integrationSelection != nil || execution.orphanIngress != nil || execution.orphanIngressDeferred
	switch execution.mode {
	case initReconcile:
		if execution.hooksOnly() {
			action, changed = "yard.init.project-hooks", execution.hooksApplicable || len(execution.pendingRecords) != 0
		}
	case initConfigs:
		action = "yard.init.configs"
		changed = execution.configsChanged || execution.bootstrap != nil || execution.hostIDPending
	case initReset:
		action = "yard.init.reset"
		changed = true
	default:
		return "", domain.ActionDelta{}, errors.New("invalid init mode")
	}
	delta := domain.ActionDelta{Changed: changed}
	if changed {
		delta.Consequences = execution.consequences()
	}
	return action, delta, nil
}

// profileRuntimeObserver observes one profile runtime afresh.
type profileRuntimeObserver interface {
	ProfileRuntimeObservation(ctx context.Context, activationID string) (ports.RuntimeObservation, error)
}

// pendingRecordStates sorts this yard's pending activation records by a fresh
// observation of their owner runtime: resolved owners are current or absent;
// refreshing owners are stale, so this init applies them and their
// record goes only if they then converge. A deferred owner (a stopped yard or an
// Incus this init still has to repair) was not observed; its record stays.
func (execution *initExecution) pendingRecordStates(ctx context.Context, cli *CLI) (resolved, refreshing []string, err error) {
	if execution.loaded.Context.AccessKind != domain.AccessLocal {
		return nil, nil, nil
	}
	owners, err := yardActivationPendingRecords(execution.loaded.Context.Paths.ConfigHome, execution.loaded.Context.YardName, cli.yardScopedRuntimeIDs())
	if err != nil || len(owners) == 0 {
		return nil, nil, err
	}
	observer, ok := execution.platform.(profileRuntimeObserver)
	if !ok {
		return nil, nil, nil
	}
	var refusals []error
	for _, owner := range owners {
		observation, err := observer.ProfileRuntimeObservation(ctx, owner)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("observe profile runtime %s for its pending activation record: %w", owner, err))
			continue
		}
		switch observation.State {
		case ports.RuntimeStateCurrent, ports.RuntimeStateAbsent:
			resolved = append(resolved, owner)
		case ports.RuntimeStateStale:
			refreshing = append(refreshing, owner)
		}
	}
	// Every owner's failure is reported, not only the first.
	if err := domain.CollectRefusals(refusals...); err != nil {
		return nil, nil, err
	}
	return resolved, refreshing, nil
}

// resolvedPendingRecords are the records whose owner runtime a fresh
// observation shows current or absent.
func (execution *initExecution) resolvedPendingRecords(ctx context.Context, cli *CLI) ([]string, error) {
	resolved, _, err := execution.pendingRecordStates(ctx, cli)
	return resolved, err
}

// retireResolvedPendingRecords retires, on every converged init path, the
// records whose owner runtime this init observed converged; they must not match
// a later state again.
func (execution *initExecution) retireResolvedPendingRecords(ctx context.Context, cli *CLI) error {
	owners, err := execution.resolvedPendingRecords(ctx, cli)
	if err != nil {
		return fmt.Errorf("pending activation records were kept: %w", err)
	}
	var refusals []error
	for _, owner := range owners {
		if err := removeActivationPendingRecord(execution.loaded.Context.Paths.ConfigHome, execution.loaded.Context.YardName, owner); err != nil {
			refusals = append(refusals, fmt.Errorf("retire the pending activation record of %s: %w", owner, err))
		}
	}
	return domain.CollectRefusals(refusals...)
}

func (execution *initExecution) hooksOnly() bool {
	return execution.powerPaths == nil && !execution.adopting() && !execution.legacyLeftover && execution.profileSetup == nil && !execution.profileProvisionChanged() && execution.mode == initReconcile && execution.plan.Pending() == 0 &&
		execution.bootstrap == nil && !execution.hostIDPending && execution.integrationSelection == nil && execution.orphanIngress == nil && !execution.orphanIngressDeferred
}

func (execution *initExecution) actionFacts(action domain.ActionID) string {
	actionLabel, mode, firstPending := "unknown", "unknown", "none"
	switch action {
	case "yard.init.reconcile", "yard.init.project-hooks", "yard.init.configs", "yard.init.reset":
		actionLabel = string(action)
	}
	switch execution.mode {
	case initReconcile:
		mode = "reconcile"
	case initConfigs:
		mode = "configs"
	case initReset:
		mode = "reset"
	}
	for _, step := range execution.plan.Steps {
		if step.Converged {
			continue
		}
		firstPending = "unknown"
		for _, stage := range application.InitStages(execution.loaded.Context) {
			if step.Stage.ID == stage.ID {
				firstPending = string(stage.ID)
				break
			}
		}
		break
	}
	return fmt.Sprintf("action=%s hooks_only=%t setup=%t provision_changed=%t mode=%s pending=%d first_pending=%s bootstrap=%t host_id_pending=%t selection=%t ingress=%t ingress_deferred=%t",
		actionLabel, execution.hooksOnly(), execution.profileSetup != nil, execution.profileProvisionChanged(), mode, execution.plan.Pending(), firstPending,
		execution.bootstrap != nil, execution.hostIDPending, execution.integrationSelection != nil, execution.orphanIngress != nil, execution.orphanIngressDeferred)
}

func (execution *initExecution) projectHooksApplicable(ctx context.Context, cli *CLI, allowNoWork bool) (bool, error) {
	if allowNoWork && execution.hookPlan != nil && execution.hookPlan.NoProjectHookWork() {
		return false, nil
	}
	return execution.platform.ProjectHooksApplicable(ctx)
}

func (execution *initExecution) refreshAssessment(ctx context.Context, cli *CLI) error {
	if execution == nil {
		return errors.New("init execution is required")
	}
	if err := execution.checkRegistration(ctx, cli, false); err != nil {
		return err
	}
	if err := execution.checkHookProjects(ctx); err != nil {
		return err
	}
	if err := execution.checkNativePlans(ctx, true); err != nil {
		return err
	}
	if err := execution.profileSetup.check(); err != nil {
		return err
	}
	if err := execution.checkIntegrationAdoption(ctx); err != nil {
		return err
	}
	hostID, pending, err := configsync.ResolveHostID(
		execution.loaded.Context.Paths.ConfigHome, execution.loaded.Environment,
	)
	if err != nil {
		return err
	}
	if hostID != execution.hostID {
		return fmt.Errorf("%w: owner HostID changed after planning", domain.ErrPlanStale)
	}
	execution.hostID = hostID
	execution.hostIDPending = pending
	switch execution.mode {
	case initConfigs:
		converged, err := execution.platform.ConfigsConverged(ctx)
		if err != nil {
			return fmt.Errorf("inspect agent configuration: %w", err)
		}
		execution.configsChanged = !converged
	case initReconcile:
		stages := application.InitStages(execution.loaded.Context)
		approved := execution.approvedPlan
		runtime, native := execution.platform.(setup.Platform)
		reuseRuntime := native && execution.runtimePlan != nil && len(approved.Steps) == len(stages) &&
			stages[len(stages)-1].ID == ports.ReconcileStageProfileRuntimes &&
			approved.Steps[len(stages)-1].Stage == stages[len(stages)-1] &&
			!(approved.Steps[len(stages)-1].Converged && approved.Steps[len(stages)-1].Conditional)
		if reuseRuntime {
			stages = stages[:len(stages)-1]
			approved.Steps = approved.Steps[:len(approved.Steps)-1]
		}
		var runner ports.ReconcileStageRunner = execution.platform
		boundary, _ := ctx.Value(initExecutionLockKey{}).(*initExecutionBoundary)
		if cli.initBatchEligible(execution) && boundary != nil && boundary.active && boundary.execution == execution && execution.hooksOnly() &&
			slices.EqualFunc(approved.Steps, stages, func(step application.ReconcileStep, stage application.ReconcileStage) bool {
				return step.Stage == stage && step.Converged && !step.Conditional
			}) {
			runner = initReadyStageObserver(ctx, runtime, execution.loaded.Context, cli.options.Stderr, stages, nil)
		}
		plan, err := (application.Reconciler{
			Stages: stages, Runner: runner,
		}).RefreshApproved(ctx, approved)
		if err != nil {
			return err
		}
		if reuseRuntime {
			stage := application.InitStages(execution.loaded.Context)[len(stages)]
			plan.Steps = append(plan.Steps, application.ReconcileStep{Stage: stage,
				Converged: plan.Pending() == 0 && runtime.CheckedProfileRuntimesConverged(execution.runtimePlan), Conditional: plan.Pending() != 0})
		}
		execution.plan = plan
		if execution.hooksOnly() {
			boundary, _ := ctx.Value(initExecutionLockKey{}).(*initExecutionBoundary)
			locked := boundary != nil && boundary.active && boundary.execution == execution
			execution.hooksApplicable, err = execution.projectHooksApplicable(ctx, cli, locked)
			if err != nil {
				return err
			}
		}
	case initReset:
	default:
		return errors.New("invalid init mode")
	}
	return nil
}

func (cli *CLI) printInitIntegrationWarnings(execution *initExecution) {
	for _, warning := range execution.integrationWarnings {
		fmt.Fprintf(cli.options.Stdout, "  Warning: yard %s: %s\n", execution.loaded.Context.YardName, warning)
	}
}

func (cli *CLI) printInitPlan(execution *initExecution) {
	if execution.mode == initConfigs {
		fmt.Fprintln(cli.options.Stdout, "init --configs: refresh agent configuration")
		return
	}
	fmt.Fprintln(cli.options.Stdout, "\nSubyard init")
	for _, consequence := range integrationAdoptionConsequences(execution.loaded.Context.YardName, execution.integrationAdoption) {
		fmt.Fprintf(cli.options.Stdout, "  [do  ] %s\n", consequence)
	}
	cli.printInitIntegrationWarnings(execution)
	for _, consequence := range execution.orphanIngress.Consequences() {
		fmt.Fprintf(cli.options.Stdout, "  [do  ] %s\n", consequence)
	}
	if execution.orphanIngressDeferred {
		fmt.Fprintln(cli.options.Stdout, "  [do  ] restore owner Incus access and inspect deselected public ingress before continuing")
	}
	for _, step := range execution.plan.Steps {
		state := "do"
		if step.Converged {
			state = "skip"
		}
		fmt.Fprintf(cli.options.Stdout, "  [%-4s] %s\n", state, step.Stage.Label)
	}
}

func (execution *initExecution) run(ctx context.Context, cli *CLI, output io.Writer) error {
	ctx, unlock, err := execution.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	boundary, _ := ctx.Value(initExecutionLockKey{}).(*initExecutionBoundary)
	assessed := boundary != nil && boundary.active && boundary.execution == execution && boundary.assessed
	if assessed {
		boundary.assessed = false
	}
	if err := execution.checkBeforeInitWritesWithAssessment(ctx, cli, assessed); err != nil {
		return err
	}
	if !assessed && execution.hooksOnly() && len(execution.approvedPlan.Steps) != 0 {
		// A broader approval may have shrunk to hooks. Keep its newly
		// converged stages fresh when no same-lock assessment preceded run.
		approved := execution.plan
		stages := make([]application.ReconcileStage, len(approved.Steps))
		for index, step := range approved.Steps {
			stages[index] = step.Stage
		}
		if err := (application.Reconciler{Stages: stages, Runner: execution.platform}).CheckApproved(ctx, approved); err != nil {
			return err
		}
	}
	if execution.adopting() {
		if err := execution.adoption.apply(ctx, cli, execution); err != nil {
			return err
		}
	}
	if cli.options.InitPlatform == nil && execution.mode == initReconcile {
		if err := execution.refreshOrphanIngress(ctx, cli); err != nil {
			return err
		}
	}
	if execution.hooksOnly() {
		execution.refreshProfiles(ctx, output)
		// Every stage, profile runtimes included, was verified current above. A
		// retirement that cannot observe its owner keeps the record and never
		// skips the hook retry; it is reported afterwards.
		retired := execution.retireResolvedPendingRecords(ctx, cli)
		if err := execution.retryProjectHooks(ctx); err != nil {
			return errors.Join(err, retired)
		}
		return retired
	}
	if err := execution.integrationSelection.check(ctx, cli, execution); err != nil {
		return err
	}
	if execution.mode == initReconcile {
		incusStage := application.InitStages(execution.loaded.Context)[0]
		if err := (application.Reconciler{Stages: []application.ReconcileStage{incusStage},
			Runner: execution.platform, Reporter: initReporter{output: output}}).Apply(ctx, execution.approvedStages(incusStage)); err != nil {
			return err
		}
		// Planning may have deferred the owner check until this stage granted
		// access. Repeat it strictly before any instance stage or yard write.
		owners, ownershipErr := cli.observeNativeOwner(ctx, execution.loaded)
		if err := domain.CollectRefusals(cli.checkNativeTargets(execution.loaded, false, owners), ownershipErr, cli.checkSingleInstallation(ctx, execution.loaded, true)); err != nil {
			return err
		}
		// The installer activates access in this process. Keep the approved
		// inputs and native plans, and reject drift before publishing yard state.
		if err := execution.checkBeforeInitWrites(ctx, cli); err != nil {
			return err
		}
		if err := (application.Reconciler{Stages: application.InitStages(execution.loaded.Context), Runner: execution.platform}).CheckApproved(ctx, execution.approvedPlan); err != nil {
			return err
		}
		if err := execution.integrationSelection.check(ctx, cli, execution); err != nil {
			return err
		}
		if err := execution.finishDeferredOrphanIngress(ctx, cli, output); err != nil {
			return err
		}
	}
	if !execution.orphanIngressDeferred {
		if err := execution.orphanIngress.Apply(ctx, cli.resourceService(), execution.loaded, execution.operationID); err != nil {
			return fmt.Errorf("close deselected public ingress: %w", err)
		}
	}
	if err := execution.integrationSelection.apply(execution); err != nil {
		return err
	}
	if err := execution.powerPaths.Apply(); err != nil {
		return err
	}
	if execution.bootstrap != nil {
		if err := execution.publishRegistration(ctx, cli); err != nil {
			return fmt.Errorf("create named-yard definition: %w", err)
		}
	}
	hostID, err := configsync.EnsureHostID(
		execution.loaded.Context.Paths.ConfigHome, execution.loaded.Environment,
	)
	if err != nil {
		return fmt.Errorf("initialize owner HostID: %w", err)
	}
	fmt.Fprintf(output, "  [ ok ] owner HostID: %s\n", hostID)
	if hostID != execution.hostID {
		return fmt.Errorf("%w: owner HostID changed during initialization", domain.ErrPlanStale)
	}
	if err := cli.initYardID(ctx, execution.loaded, false); err != nil {
		return fmt.Errorf("initialize stable yard ID: %w", err)
	}
	if err := execution.profileSetup.apply(ctx, execution, output); err != nil {
		return err
	}
	if execution.mode == initConfigs {
		if err := execution.checkReleaseConfigOwnership(ctx, cli); err != nil {
			return err
		}
		// Consent comes from a config apply parent. Without one, init --configs,
		// like full init on a running, stopped or uninitialized yard, refreshes
		// under its own confirmation over the bytes it observes right before
		// writing.
		err := execution.platform.RefreshConfigs(ctx, execution.configConsent)
		if err != nil {
			cli.reportConfigRefusals(err)
		}
		return err
	}
	if execution.mode == initReset {
		if reconcileruntime.MissingJQ(cli.hostToolPath(), "") != nil {
			// The teardown scripts need jq, which this stage installs.
			incusStage := application.InitStages(execution.loaded.Context)[0]
			if err := (application.Reconciler{Stages: []application.ReconcileStage{incusStage},
				Runner: execution.platform, Reporter: initReporter{output: output}}).Apply(ctx, execution.approvedStages(incusStage)); err != nil {
				return err
			}
		}
		if execution.resetBaseline != nil {
			if err := execution.resetBaseline.Check(ctx, cli.teardown()); err != nil {
				return err
			}
		}
		if err := execution.platform.Teardown(ctx); err != nil {
			return fmt.Errorf("teardown before reset: %w", err)
		}
		if execution.resetBaseline != nil {
			if err := execution.resetBaseline.Verify(ctx, cli.teardown()); err != nil {
				return fmt.Errorf("verify teardown before reset: %w", err)
			}
		}
	}
	reconciler := application.Reconciler{
		Stages: application.InitStages(execution.loaded.Context), Runner: execution.platform,
		Reporter: initReporter{output: output},
	}
	approved := execution.approvedPlan
	if execution.mode == initReconcile {
		reconciler.Stages = reconciler.Stages[1:]
		approved.Steps = approved.Steps[1:]
	}
	if err := reconciler.Apply(ctx, approved); err != nil {
		return err
	}
	if cli.options.InitPlatform == nil {
		if err := cli.initYardID(ctx, execution.loaded, true); err != nil {
			return fmt.Errorf("mark yard with its stable ID: %w", err)
		}
	}
	execution.refreshProfiles(ctx, output)
	// A retirement that cannot observe its owner keeps the record but never skips
	// the hook retry or finalize (a stopped yard booted for repair must stop
	// again); it is reported after finalize.
	retired := execution.retireResolvedPendingRecords(ctx, cli)
	if err := execution.retryProjectHooks(ctx); err != nil {
		return errors.Join(err, retired)
	}
	if execution.profileProvision == nil {
		if err := cli.printInitProvisionHint(ctx, execution, output); err != nil {
			return err
		}
	}
	if !cli.releaseTransitionChild {
		if err := cli.publishAppliedIdentityHint(ctx, execution.loaded); err != nil {
			return err
		}
	}
	finalizer := application.Reconciler{
		Stages: []application.ReconcileStage{application.FinalizeStage()},
		Runner: execution.platform, Reporter: initReporter{output: output},
	}
	if err := finalizer.Apply(ctx, execution.approvedFinalize); err != nil {
		return errors.Join(err, retired)
	}
	if execution.legacyLeftover {
		retired = errors.Join(retired, teardown.RetireLegacyRecord(execution.loaded.Context))
	}
	return retired
}

// Inspection follows every lifecycle effect, including profile provisioning.
// Release-transition children leave completion to their protected owner. Other
// yards' pending configuration, which waits for their own inits, is returned for
// the operation boundary to report.
func (cli *CLI) verifyInitReleaseReadiness(ctx context.Context, yard string) ([]releasetransition.Blocker, error) {
	outcome, inspection, err := cli.inspectMutationGateInspection(ctx, yard)
	if err != nil {
		return nil, fmt.Errorf("inspect release readiness after init: %w", err)
	}
	if outcome == nil {
		return nil, nil
	}
	// Other yards' findings wait for their own repair; this init needs only
	// its own yard converged in a clean completed release.
	if gate, ok := cli.yardScopedGate(outcome, inspection); ok {
		if state := gate.State(yard); !state.RepairOnly() && !state.Pending {
			return gate.OtherYardFindings(yard), nil
		}
	}
	// One text line: the release state, its first cause and next step.
	text := strings.TrimPrefix(mutationGateRefusalText(outcome, inspection), mutationGateRefusalPrefix+" ")
	text = strings.Replace(strings.TrimSpace(strings.ReplaceAll(text, "\nyard: ", "; ")), "; this command is not run", "", 1)
	return nil, fmt.Errorf("release readiness after init: %s", text)
}

func (execution *initExecution) checkBeforeInitWrites(ctx context.Context, cli *CLI) error {
	return execution.checkBeforeInitWritesWithAssessment(ctx, cli, false)
}

func (execution *initExecution) checkBeforeInitWritesWithAssessment(ctx context.Context, cli *CLI, assessed bool) error {
	if err := execution.checkRegistration(ctx, cli, false); err != nil {
		return err
	}
	if execution.bootstrap != nil && execution.bootstrap.source != nil {
		if _, err := execution.bootstrap.source.Read(); err != nil {
			return fmt.Errorf("%w: profile preset changed", domain.ErrPlanStale)
		}
	}
	if assessed {
		// The hooks-only assessment ran under this same still-held yard lock.
		// No provisioning, privilege prompt or repair-lock wait intervened.
		return nil
	}
	if err := execution.adoption.check(ctx, cli, execution); err != nil {
		return err
	}
	if err := execution.checkNativePlans(ctx, true); err != nil {
		return err
	}
	if err := execution.checkHookProjects(ctx); err != nil {
		return err
	}
	if err := execution.inputBaseline.check(ctx, cli); err != nil {
		return err
	}
	if err := execution.checkIntegrationBaseline(cli); err != nil {
		return err
	}
	if err := execution.profileSetup.check(); err != nil {
		return err
	}
	if err := execution.checkIntegrationAdoption(ctx); err != nil {
		return err
	}
	return nil
}

func (execution *initExecution) retryProjectHooks(ctx context.Context) error {
	if err := execution.platform.RunProjectHooks(ctx); err != nil {
		return fmt.Errorf("project hook verification failed; retry init: %w", err)
	}
	return nil
}

// refreshProfiles runs after the profile stage on every init, converged or not,
// except init --configs. It is best effort: a failure is a warning and never
// changes the plan, readiness or the init result.
func (execution *initExecution) refreshProfiles(ctx context.Context, output io.Writer) {
	if execution.mode == initConfigs {
		return
	}
	if err := execution.platform.RefreshProfiles(ctx); err != nil {
		fmt.Fprintf(output, "  Warning: yard %s: profile refresh did not complete: %v\n", execution.loaded.Context.YardName, err)
	}
}

func (execution *initExecution) checkNativePlans(ctx context.Context, beforeWrites bool) error {
	runtime, ok := execution.platform.(setup.Platform)
	if !ok {
		return nil
	}

	if err := runtime.CheckProfileRuntimePlan(ctx); err != nil {
		return err
	}
	return runtime.CheckProjectHookPlan(ctx, beforeWrites)
}

func (cli *CLI) printInitProvisionHint(
	ctx context.Context,
	execution *initExecution,
	output io.Writer,
) error {
	project, err := cli.projects().PrepareInventory(ctx, execution.loaded)
	if err != nil {
		return err
	}
	provision, err := cli.prepareProvisionExecution(execution.loaded, nil, project)
	if err != nil {
		return err
	}
	profiles := provision.Profiles
	hint := cli.yardHint(execution.loaded.Context)
	if len(profiles) == 0 {
		fmt.Fprintf(output, "  %s provision -l\n", hint)
		return nil
	}
	fmt.Fprintf(output, "  %s provision    # %s\n", hint, strings.Join(profiles, " "))
	return nil
}

type initAdapter struct {
	execution *initExecution
	cli       *CLI
	output    io.Writer
}

func (adapter initAdapter) Run(
	ctx context.Context,
	request domain.AdapterRequest,
	_ io.Reader,
) (domain.AdapterResult, string, error) {
	if request.Adapter != "init" || request.Action != "reconcile" || adapter.execution == nil {
		return domain.AdapterResult{}, "", errors.New("invalid init adapter request")
	}
	adapter.execution.operationID = request.OperationID
	if err := adapter.execution.run(ctx, adapter.cli, adapter.output); err != nil {
		return domain.AdapterResult{}, "", err
	}
	return domain.AdapterResult{
		Schema: 1, OperationID: request.OperationID, Status: "ok",
		Output: map[string]any{"pending": adapter.execution.plan.Pending()},
	}, "", nil
}

func prepareSetupIntegrationAdoption(ctx context.Context, selection config.IntegrationSelection, platform ports.InitPlatform) (ports.InitPlatform, setup.IntegrationAdoption, error) {
	runtime, ok := platform.(setup.Platform)
	if !ok || !setup.AdoptsIntegrations(selection) {
		return platform, setup.IntegrationAdoption{}, nil
	}
	return runtime.PrepareLegacyIntegrationAdoption(ctx)
}

func prepareLegacyIntegrationAdoption(ctx context.Context, selection config.IntegrationSelection, platform ports.InitPlatform) (ports.InitPlatform, reconcileruntime.IntegrationPlan, error) {
	runtime, ok := platform.(reconcileruntime.Runtime)
	if !ok || !setup.AdoptsIntegrations(selection) {
		return platform, reconcileruntime.IntegrationPlan{}, nil
	}
	return runtime.PrepareLegacyIntegrationAdoption(ctx)
}

func integrationAdoptionConsequences(yard string, plan setup.IntegrationAdoption) []string {
	result := make([]string, 0, len(plan.Paths))
	for _, path := range plan.Paths {
		result = append(result, fmt.Sprintf("yard %s: take matching legacy path under integration management: %s", yard, path))
	}
	return result
}

func (execution *initExecution) checkIntegrationAdoption(ctx context.Context) error {
	if execution.integrationAdoption.Fingerprint == "" {
		return nil
	}
	runtime, ok := execution.platform.(setup.Platform)
	if !ok {
		return errors.New("legacy integration adoption runtime is unavailable")
	}
	plan, err := runtime.LegacyIntegrations(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
	}
	if plan.Fingerprint != execution.integrationAdoption.Fingerprint {
		return fmt.Errorf("%w: legacy integration adoption changed after planning", domain.ErrPlanStale)
	}
	return nil
}

// Release activation must enroll legacy wiring before its config-only child can
// replace files. Ordinary explicit config refresh keeps its existing contract.
func (execution *initExecution) checkReleaseConfigOwnership(ctx context.Context, cli *CLI) error {
	if !cli.releaseTransitionChild {
		return nil
	}
	if runtime, ok := execution.platform.(setup.Platform); ok {
		if _, err := runtime.LegacyIntegrations(ctx); err != nil {
			return fmt.Errorf("cannot refresh release configs before integration ownership is established: %w", err)
		}
	}
	return nil
}

func (execution *initExecution) rebuildPlatform(cli *CLI) {
	execution.platform = cli.setupPlatform(execution.loaded, execution.powerYards)
	execution.approvePlatform()
}

// approvePlatform hands what this plan approves so far to its platform.
func (execution *initExecution) approvePlatform() {
	if runtime, ok := execution.platform.(setup.Platform); ok {
		execution.platform = runtime.WithInitApproval(execution.approval())
	}
}

func (execution *initExecution) approval() ports.InitApproval {
	approval := ports.InitApproval{Runtimes: execution.runtimePlan, Hooks: execution.hookPlan, Persist: execution.approvedPersist,
		LegacyIntegrations: execution.integrationAdoption.Fingerprint,
		Profile:            execution.requestedProfile, ProvisionProfile: execution.provisionProfile,
		ResourceCommand: execution.resourceCommand, ResourceArguments: execution.resourceArguments}
	if execution.mode == initReset {
		approval.Reset = execution.resetBaseline.Approval()
	}
	return approval
}

// authorizeRoot asks for root before the first change of init when a step is
// known to use it. Root work that shows up later asks right before it.
func (execution *initExecution) authorizeRoot(ctx context.Context, cli *CLI, diagnostics io.Writer, operation string) error {
	if execution.mode == initConfigs || execution.hooksOnly() {
		return nil
	}
	if err := cli.authorizeRootSteps(ctx, diagnostics, operation, execution.rootSteps(ctx, cli)); err != nil {
		return err
	}
	if cli.options.InitPlatform != nil {
		return nil
	}
	execution.rebuildPlatform(cli)
	if runtime, ok := execution.platform.(setup.Platform); ok {
		execution.platform = runtime.WithRootAuthorization(func(ctx context.Context, why string) error {
			return cli.authorizeRootSteps(ctx, diagnostics, operation, []rootStep{{why: why}})
		})
	}
	return nil
}

func (execution *initExecution) checkHookProjects(ctx context.Context) error {
	if execution.hookPlan == nil {
		return nil
	}
	store, err := state.OpenProjectsReadOnly(execution.loaded.Context.Paths.StateDir)
	if err != nil {
		return err
	}
	records, err := store.List(ctx)
	if err != nil {
		return err
	}
	if appoperation.StateDigest(records) != appoperation.StateDigest(execution.hookProjects) {
		return fmt.Errorf("%w: captured project hook owner records changed", domain.ErrPlanStale)
	}
	return nil
}
