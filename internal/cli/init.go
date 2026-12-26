package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func parseInitArguments(arguments []string) (setup.Request, error) {
	request := setup.Request{Mode: setup.Reconcile}
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "-y", "--yes":
		case "--config-consent-fd":
			fd, err := strconv.Atoi(strings.Join(arguments[index+1:min(index+2, len(arguments))], ""))
			if err != nil || fd < 3 || request.ConsentFD != 0 {
				return setup.Request{}, errors.New("--config-consent-fd needs one open descriptor")
			}
			request.ConsentFD = fd
			index++
		case "--adopt":
			if request.Adopt {
				return setup.Request{}, errors.New("--adopt may be specified only once")
			}
			request.Adopt = true
		case "--continue-legacy":
			return setup.Request{}, errors.New("--continue-legacy was removed; run yard init instead")
		case "--configs":
			if request.Mode == setup.Reset || request.Profile != "" {
				return setup.Request{}, errors.New("--configs, --reset and --profile cannot be used together")
			}
			request.Mode = setup.Configs
		case "--reset":
			if request.Mode == setup.Configs || request.Profile != "" {
				return setup.Request{}, errors.New("--configs, --reset and --profile cannot be used together")
			}
			request.Mode = setup.Reset
		case "--profile":
			if index+1 >= len(arguments) {
				return setup.Request{}, errors.New("--profile needs a value")
			}
			index++
			if request.Profile != "" {
				return setup.Request{}, errors.New("--profile may be specified only once")
			}
			if request.Mode != setup.Reconcile {
				return setup.Request{}, errors.New("--configs, --reset and --profile cannot be used together")
			}
			request.Profile = arguments[index]
			if !domain.SafeName(request.Profile) {
				return setup.Request{}, fmt.Errorf("invalid profile %q", request.Profile)
			}
		default:
			return setup.Request{}, fmt.Errorf("unknown option %q", argument)
		}
	}
	if request.ConsentFD != 0 && request.Mode != setup.Configs {
		return setup.Request{}, errors.New("--config-consent-fd is only for init --configs")
	}
	if request.Adopt && (request.Mode != setup.Reconcile || request.Profile != "") {
		return setup.Request{}, errors.New("--adopt cannot be combined with --configs, --reset or --profile")
	}
	return request, nil
}

// errYardNameIDShape keeps yard names apart from stable yard IDs.
var errYardNameIDShape = errors.New("a new yard name cannot have the form of a stable yard ID (a UUID); choose another name")

func (cli *CLI) loadInitContext(
	yard string,
	explicit bool,
	arguments []string,
) (config.Loaded, *setup.Draft, error) {
	request, err := parseInitArguments(arguments)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	if request.Profile == "" {
		loaded, err := cli.loadContext(yard)
		if errors.Is(err, config.ErrUnknownYard) && explicit && yard != "" && yard != "default" && request.Mode == setup.Reconcile && !request.Adopt {
			if domain.YardIDShape(yard) {
				return config.Loaded{}, nil, errYardNameIDShape
			}
			return cli.loadEmptyNamedYard(yard)
		}
		if err == nil && request.Adopt && loaded.Context.AccessKind != domain.AccessLocal {
			return config.Loaded{}, nil, errors.New("--adopt must run locally through the installed owner launcher")
		}
		return loaded, nil, err
	}
	pkg, err := profile.ResolvePackage(cli.options.RepositoryRoot, request.Profile)
	if errors.Is(err, os.ErrNotExist) {
		return config.Loaded{}, nil, domain.UsageError{Cause: fmt.Errorf("unknown profile %q", request.Profile)}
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
				yard, request.Profile, name,
			)
		}
		if name := cli.firstInitProfileOverride(existing, preset, source); name != "" {
			return config.Loaded{}, nil, fmt.Errorf(
				"command environment overrides profile %q at setting %s",
				request.Profile, name,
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
			request.Profile, name,
		)
	}
	return loaded, &setup.Draft{
		Profile: request.Profile, SourcePath: source, TargetPath: target, Content: content, Source: pkg.Preset,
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

func (cli *CLI) printInitProvisionHint(
	ctx context.Context,
	loaded config.Loaded,
	output io.Writer,
) error {
	project, err := cli.projects().PrepareInventory(ctx, loaded)
	if err != nil {
		return err
	}
	provision, err := cli.prepareProvisionExecution(loaded, nil, project)
	if err != nil {
		return err
	}
	profiles := provision.Profiles
	hint := cli.yardHint(loaded.Context)
	if len(profiles) == 0 {
		fmt.Fprintf(output, "  %s provision -l\n", hint)
		return nil
	}
	fmt.Fprintf(output, "  %s provision    # %s\n", hint, strings.Join(profiles, " "))
	return nil
}

func prepareLegacyIntegrationAdoption(ctx context.Context, selection config.IntegrationSelection, platform ports.InitPlatform) (ports.InitPlatform, reconcileruntime.IntegrationPlan, error) {
	runtime, ok := platform.(reconcileruntime.Runtime)
	if !ok || !setup.AdoptsIntegrations(selection) {
		return platform, reconcileruntime.IntegrationPlan{}, nil
	}
	return runtime.PrepareLegacyIntegrationAdoption(ctx)
}

// Only init supplies this draft. Ordinary context loading still requires a
// registered name, and all freshness checks continue to inspect native inputs.
func (cli *CLI) loadEmptyNamedYard(yard string) (config.Loaded, *setup.Draft, error) {
	home := cli.env["SUBYARD_OPERATOR_HOME"]
	if home == "" {
		home = cli.env["HOME"]
	}
	configHome, err := config.ResolveConfigHome(home, cli.env)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	bootstrap := &setup.Draft{TargetPath: filepath.Join(configHome, "yards", yard, "config.env")}
	// Clear the independent selections, including an inherited yard preset.
	bootstrap.Content = []byte("YARD_TEMPLATE=''\nENVIRONMENT_PROFILES=''\nCODING_TOOL_INTEGRATIONS=''\nSSH_PORT=2222\n")
	files := &config.ProspectiveFiles{Root: configHome, ReadSnapshot: func(path string) (config.PersistentFileSnapshot, error) {
		return config.ReadPersistentFileSnapshot(configHome, path)
	}}
	files.ReadPreparedInput = func(path string) (config.PersistentFileSnapshot, bool, error) {
		if path != bootstrap.TargetPath {
			return config.PersistentFileSnapshot{}, false, nil
		}
		return config.PersistentFileSnapshot{Exists: true, Content: bootstrap.Content}, true, nil
	}
	load := func() (config.Loaded, error) {
		return config.Load(config.LoadOptions{Catalog: &cli.catalog, Resources: cli.operationResourceRegistry,
			RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: home, YardName: yard,
			Environment: cli.env, ProspectiveFiles: files})
	}
	loaded, err := load()
	if err != nil {
		return config.Loaded{}, nil, err
	}
	peers, err := cli.powerYardContexts(loaded)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	used := map[int]bool{}
	for _, peer := range peers {
		used[peer.SSHPort] = true
	}
	port := 2222
	for ; port <= 65535; port++ {
		if !used[port] && setup.AvailableSSHPort(port) == nil {
			break
		}
	}
	if port > 65535 {
		return config.Loaded{}, nil, errors.New("no available owner-local SSH port for named yard")
	}
	bootstrap.Content = []byte("YARD_TEMPLATE=''\nENVIRONMENT_PROFILES=''\nCODING_TOOL_INTEGRATIONS=''\nSSH_PORT=" + strconv.Itoa(port) + "\n")
	loaded, err = load()
	if err != nil {
		return config.Loaded{}, nil, err
	}
	for name, desired := range map[string]string{"YARD_TEMPLATE": "", "ENVIRONMENT_PROFILES": "", "CODING_TOOL_INTEGRATIONS": "", "SSH_PORT": strconv.Itoa(port)} {
		if loaded.Environment[name] != desired {
			return config.Loaded{}, nil, fmt.Errorf("command environment overrides new named yard at setting %s", name)
		}
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return config.Loaded{}, nil, errors.New("new named yard init requires local access")
	}
	cli.adoptContext(loaded)
	return loaded, bootstrap, nil
}

func (cli *CLI) initProfileEndpointSetting(preset config.Loaded, name string) bool {
	for _, contract := range cli.resources.ProxyContracts(strings.Fields(preset.Environment["ENVIRONMENT_PROFILES"])) {
		if contract.IsOwnerIPv4Ingress() && (name == contract.AdvertiseHostSetting || name == contract.OwnerInterfaceSetting || name == contract.HostPortSetting) {
			return true
		}
	}
	return false
}

// setup initializes yards with this invocation's current call state.
func (cli *CLI) setup() *setup.Service {
	return &setup.Service{
		Catalog: cli.catalog, Registry: cli.resources, RepositoryRoot: cli.options.RepositoryRoot,
		BaseEnvironment: cli.baseEnv, Output: cli.options.Stdout, Diagnostics: cli.options.Stderr,
		Open: cli.setupPlatform, Supplied: cli.options.InitPlatform != nil,
		ParallelReads: cli.options.InitPlatform == nil && cli.options.Incus == nil && cli.options.Executor == nil && cli.options.NetworkPolicy == nil &&
			cli.options.IntegrationRuntime == nil && cli.options.ProfileRuntime == nil && !cli.retainedAdapterCompatibility,
		ReleaseChild: cli.releaseTransitionChild, Migrated: cli.registeredInitMigrated,
		Incus:     func() ports.IncusReader { incus, _ := cli.statusPorts(); return incus },
		Resources: cli.resourceService, Profiles: cli.profileService, Teardown: cli.teardown, Power: cli.lifecyclePowerService,
		Endpoints: func() resourceendpoint.Manager {
			return cli.native().HostProcesses().Endpoints(cli.baseEnv["PATH"])
		},
		OwnerAddresses: cli.ownerAddresses(),
		Peers:          cli.powerYardContextsLocked,
		CaptureInputs: func(loaded config.Loaded, preset string, peers []domain.Context) (setup.Inputs, error) {
			inputs, err := cli.captureOwnerInputs(loaded, preset, peers)
			if err != nil {
				return nil, err
			}
			return boundSetupInputs{inputs, cli}, nil
		},
		CheckOwner: func(ctx context.Context, loaded config.Loaded, request setup.Request) error {
			owners, ownershipErr := cli.observeInitNativeOwner(ctx, loaded, request.Mode == setup.Reconcile)
			return domain.CollectRefusals(cli.checkNativeTargets(loaded, false, owners), ownershipErr)
		},
		CheckGrantedOwner: func(ctx context.Context, loaded config.Loaded) error {
			owners, ownershipErr := cli.observeNativeOwner(ctx, loaded)
			return domain.CollectRefusals(cli.checkNativeTargets(loaded, false, owners), ownershipErr, cli.checkSingleInstallation(ctx, loaded, true))
		},
		AdoptionSource: cli.adoptionSource, MissingTools: cli.missingJQBeforeInit,
		LacksJQ:      func() bool { return reconcileruntime.MissingJQ(cli.hostToolPath(), "") != nil },
		CheckSandbox: reconcileruntime.ValidateBubblewrapSelection,
		ConfigConsent: func(descriptor int) (*ports.ConfigConsent, error) {
			if descriptor == 0 {
				return cli.configConsent, nil
			}
			return readConfigConsent(descriptor)
		},
		ReportRefusals: cli.reportConfigRefusals,
		PendingRecords: func(yard domain.Context) ([]string, error) {
			return yardActivationPendingRecords(yard.Paths.ConfigHome, yard.YardName, cli.yardScopedRuntimeIDs())
		},
		RetirePendingRecord: func(yard domain.Context, owner string) error {
			return removeActivationPendingRecord(yard.Paths.ConfigHome, yard.YardName, owner)
		},
		EnsureYardID: cli.initYardID, ProvisionHint: cli.printInitProvisionHint,
		VerifyRelease: func(ctx context.Context, yard string, diagnostics io.Writer) error {
			pending, err := cli.verifyInitReleaseReadiness(ctx, yard)
			reportStillPending(diagnostics, pending)
			return err
		},
		AuthorizeRoot: cli.authorizeRootSteps, SudoPreauthorized: cli.sudoPreauthorized,
		StartRoot: cli.provisionRootSteps, ProvisionRoot: cli.provisionPlanRootSteps,
		Provision: func(ctx context.Context, orchestrator *application.Orchestrator, loaded config.Loaded, plan domain.OperationPlan, provision *profiles.Provision, output io.Writer) (domain.AdapterResult, error) {
			definition := command.Definition{Family: command.FamilyProvision}
			orchestrator.Runner = cli.operationOrchestrator(plan.OperationID, loaded, nil, &definition).Runner
			return cli.executeProvision(ctx, orchestrator, loaded, plan, provision, output)
		},
		Hold: lockIntegrationYard,
		HoldRegistrations: func(ctx context.Context, loaded config.Loaded) (func(), error) {
			return lockOwnerOperation(ctx, loaded.Context.Paths.ConfigHome, "yard-registration.lock")
		},
	}
}

// boundSetupInputs checks captured inputs with the invocation that read them.
type boundSetupInputs struct {
	baseline *ownerInputBaseline
	cli      *CLI
}

func (inputs boundSetupInputs) Binding() string { return inputs.baseline.binding() }

func (inputs boundSetupInputs) Check(ctx context.Context, locked bool) error {
	return inputs.baseline.checkLocked(ctx, inputs.cli, locked)
}

func (cli *CLI) hostToolPath() string {
	return firstNonempty(cli.env["PATH"], os.Getenv("PATH"))
}

func (cli *CLI) missingJQBeforeInit(yard string) error {
	return reconcileruntime.MissingJQBeforeInit(cli.hostToolPath(), yard)
}
