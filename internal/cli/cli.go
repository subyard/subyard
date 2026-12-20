package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/credentialmeta"
	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/adapters/projectruntime"
	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/adapters/shelladapter"
	"github.com/Subyard/Subyard/internal/adapters/statusruntime"
	"github.com/Subyard/Subyard/internal/adapters/transport"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/clientprojects"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestreset"
	"github.com/Subyard/Subyard/internal/migration"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/sshidentity"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/keyanswer"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var Version = "0.1.0-dev"
var operationCounter atomic.Uint64

type Options struct {
	RepositoryRoot       string
	DispatcherPath       string
	Program              string
	Arguments            []string
	Environment          []string
	WorkingDir           string
	Stdin                io.Reader
	Stdout               io.Writer
	Stderr               io.Writer
	Incus                reconcileruntime.IncusReader
	NetworkPolicy        *yardnetwork.Service
	Executor             ports.InstanceExecutor
	ProjectData          ports.YardExecutor
	ProjectDevices       ports.InstanceDeviceManager
	ProjectArchive       ports.DirectoryArchiver
	ProjectExports       ports.ProjectExportStore
	ProjectVSCode        ports.VSCode
	ProjectObserver      ports.ProjectObserver
	StatusFacts          ports.StatusFactsReader
	LocalAddresses       func() ([]netip.Addr, error)
	Credentials          ports.CredentialMetadataReader
	AdapterRunner        ports.AdapterRunner
	InitPlatform         ports.InitPlatform
	IntegrationRuntime   func(config.Loaded) IntegrationRuntime
	ProfileRuntime       func(config.Loaded) ProfileServiceRuntime
	ObserveCoreProducers func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error)
	RemoteControl        ports.RemoteControl
	Prompt               ports.Prompter
	Config               ports.ConfigApplier
	Clock                ports.Clock
	Audit                ports.AuditSink
	ClientProjects       func(context.Context, string, clientprojects.Export, string) (clientprojects.Plan, error)
	ClientYardProbe      func(context.Context, domain.Context, domain.OwnerYard) error
	// YardStateWorker is the engine executable that runs the detached yard
	// state refresh; empty starts none.
	YardStateWorker string
	// yardRenameInterrupt cuts a yard rename at a named step in tests.
	yardRenameInterrupt func(string) error
}

type CLI struct {
	// A direct update follow-up may repair only this already active release.
	releaseRepairTarget  releasetransition.ReleaseID
	serviceExpectedOwner string
	serviceRemote        *config.Loaded
	serviceSelection     *serviceSelection

	// yardStateRefresh replaces the detached refresh worker start in tests.
	yardStateRefresh func(change string) bool
	// yardStateSystemd, when set, runs the user-manager commands that arm the
	// next refresh.
	yardStateSystemd   func(ctx context.Context, arguments ...string) error
	yardStateRequested bool
	yardStateDispatch  *yardStateDispatch
	// yardStateBumped: an execution recorded its change under the barrier.
	// It is set atomically, since RPC requests may execute concurrently.
	yardStateBumped int32

	registeredInitMigrated       bool
	catalog                      config.Catalog
	provisionEndpointAddresses   func() ([]hostruntime.OwnerIPv4, error)
	options                      Options
	env                          map[string]string
	baseEnv                      map[string]string
	commandInputs                releaseruntime.CommandInputs
	manifest                     command.Manifest
	resources                    resource.Registry
	configResources              *resource.Registry
	configResourcesRoot          string
	inventoryRoutes              map[string]config.Loaded
	discoveredOwners             map[string]ownerinventory.Connection
	coreActions                  *domain.ActionRegistry
	promptInputTerminal          func() bool
	operatorTerminal             func() bool
	openTerminal                 func() (*os.File, error)
	effectiveUID                 func() int
	findNFT                      func() (string, bool)
	retainedAdapterCompatibility bool
	updateProgress               io.Writer
	releaseTransitionChild       bool
	// initDefaultIsolation lets yard init, as the operator runs it, turn
	// isolation on for a new host.
	initDefaultIsolation bool
	// migrationOperatorInput is the descriptor of the operator terminal a
	// release engine receives with its grant, for the live work question only.
	migrationOperatorInput int
	// operationAssumeYes is the confirmed command's --yes, which a release
	// controller passes on to its engine.
	operationAssumeYes bool
	// configConsent is the consent an in-process init --configs child of a
	// confirmed config apply writes with.
	configConsent *ports.ConfigConsent
	// configRefusals is where an init --configs child reports the files it
	// refused to its config apply parent.
	configRefusals *os.File
	// gateAdmitted records how a non-ready release gate admitted this
	// invocation; a repair admission is rechecked once after consent.
	gateAdmitted *gateAdmission
	// sourceBinding replaces the installed-source proof of repair admissions
	// in tests whose fixture CLI is not a published runtime.
	sourceBinding             func(context.Context, releasetransition.JournalRecord) (string, string, error)
	allowResetYard            bool
	resourceSessionTransport  string
	resourceWire              string
	fullTeardownRecovery      string
	ownerMutationLock         *uninstall.Tree
	ownerMutationLockExpected *uninstall.Tree
	ownerAdmission            *ownerWriteAdmission
	ownerAdmissionMutex       *sync.Mutex
	localMetadataDiagnostics  bool
	// configGitSSH shares one SSH connection across a configuration command.
	configGitSSH *configGitSSHSession

	// profileOfferSuppressed keeps init-embedded migration from offering provisioning.
	profileOfferSuppressed bool

	// nestedCommand replaces same-host follow-up commands in tests.
	nestedCommand func(context.Context, []string, io.Writer) int
	activation    *releaseConfiguration
	// coldNative marks a release-activation operation of an installation that
	// owns no native yard state; its Incus reads observe an absent server.
	coldNative bool
}

func (cli *CLI) rpcOperation(operationID string) *CLI {
	operation := *cli
	operation.updateProgress = nil
	operation.localMetadataDiagnostics = false
	operation.configResources, operation.configResourcesRoot = nil, ""
	// The session owns framed stdin; native children must see EOF, not RPC frames.
	operation.options.Stdin = strings.NewReader("")
	operation.env = maps.Clone(cli.env)
	operation.env["SUBYARD_OPERATION_ID"] = operationID
	operation.inventoryRoutes = maps.Clone(cli.inventoryRoutes)
	operation.discoveredOwners = maps.Clone(cli.discoveredOwners)
	return &operation
}

func (cli *CLI) runReleaseTransitionYardCommand(
	ctx context.Context,
	yard string,
	output io.Writer,
	arguments ...string,
) error {
	return cli.runReleaseTransitionYardCommandIO(
		ctx, yard, output, output, arguments...,
	)
}

func (cli *CLI) runReleaseTransitionYardCommandIO(
	ctx context.Context,
	yard string,
	stdout io.Writer,
	stderr io.Writer,
	arguments ...string,
) error {
	operationID := cli.ensureOperationID()
	operation := cli.rpcOperation(operationID)
	environment := cli.freshMigrationEnvironment(cli.baseEnv, cli.options.RepositoryRoot)
	operation.env = maps.Clone(environment)
	operation.env["SUBYARD_OPERATION_ID"] = operationID
	operation.baseEnv = maps.Clone(environment)
	for _, environment := range []map[string]string{operation.env, operation.baseEnv} {
		delete(environment, "SUBYARD_CONFIG_LOADED")
		environment["SUBYARD_ENGINE_CONTEXT"] = "1"
		environment["SUBYARD_ENGINE_CONTEXT_SCHEMA"] = "1"
		environment["SUBYARD_INTERNAL_MIGRATION_CHILD"] = "1"
	}
	operation.options.Arguments = append([]string{"-Y", yard}, arguments...)
	operation.options.DispatcherPath = filepath.Join(cli.options.RepositoryRoot, "bin", "yard-engine")
	operation.options.Stdin = strings.NewReader("")
	operation.options.Stdout = stdout
	operation.options.Stderr = stderr
	operation.releaseTransitionChild = true
	if operation.activation != nil {
		if _, err := operation.resolveReleaseTransitionContext(ctx, yard, operation.activation.request.ConfigHome); err != nil {
			return err
		}
	}
	// The parent's admission is the one of record; it holds the owner barrier
	// and rechecked its repair before this in-process child runs.
	operation.gateAdmitted = &gateAdmission{kind: admissionExempt}
	if slices.Equal(arguments, []string{"init", "--configs", "--yes"}) {
		// Keep the native execution error in process. Only the outer command
		// boundary renders it or converts it to an exit status.
		loaded, bootstrap, err := operation.loadInitContext(yard, true, arguments[1:])
		if err != nil {
			return err
		}
		definition, ok := operation.manifest.Lookup("init")
		if !ok {
			return errors.New("release config init command is unavailable")
		}
		prepared, err := operation.prepareCommand(ctx, prepareCommandRequest{
			Loaded: loaded, Definition: definition, Arguments: arguments[1:],
			ExplicitYard: true, Bootstrap: bootstrap, InteractiveSetup: true,
		})
		if err != nil {
			return err
		}
		defer prepared.Close()
		orchestrator := operation.operationOrchestrator(operationID, loaded, nil, &definition)
		_, err = prepared.Confirm(ctx, orchestrator, true)
		if err != nil {
			return err
		}
		result, err := prepared.Execute(ctx, orchestrator, stdout)
		if err != nil {
			return err
		}
		if result.Status != "ok" {
			return errors.New("release config init adapter failed")
		}
		return nil
	}
	if code := operation.Run(ctx); code != 0 {
		return fmt.Errorf("yard command exited with status %d", code)
	}
	return nil
}

type mutationGateOutcome struct {
	Status      releasetransition.PublicStatus       `json:"status"`
	Code        releasetransition.OutcomeCode        `json:"code"`
	Active      releasetransition.ReleaseID          `json:"active"`
	Previous    *releasetransition.ReleaseID         `json:"previous"`
	Target      releasetransition.ReleaseID          `json:"target"`
	Transaction *releasetransition.TransactionID     `json:"transaction"`
	Message     string                               `json:"message,omitempty"`
	Action      string                               `json:"action"`
	Decisions   []releasetransition.RedactedDecision `json:"decisions,omitempty"`
	Blockers    []releasetransition.Blocker          `json:"blockers,omitempty"`
}

func publicMutationGateOutcome(outcome releasetransition.Outcome) mutationGateOutcome {
	return mutationGateOutcome{
		Status: outcome.Status, Code: outcome.Code,
		Active: outcome.Active, Previous: outcome.Previous, Target: outcome.Target,
		Transaction: outcome.Transaction, Message: outcome.Message,
		Action: releaseruntime.CurrentReleaseRetry(outcome),
	}
}

// publicInspectedMutationGateOutcome retains diagnostics only for the exact
// refused observation. Recovery may replace the outcome with a different gate.
func publicInspectedMutationGateOutcome(outcome *releasetransition.Outcome, inspection *releasetransition.Inspection) mutationGateOutcome {
	result := publicMutationGateOutcome(*outcome)
	if inspection != nil && inspection.Outcome == outcome {
		result.Decisions = append([]releasetransition.RedactedDecision(nil), inspection.Decisions...)
		result.Blockers = append([]releasetransition.Blocker(nil), inspection.Blockers...)
	}
	return result
}

func (cli *CLI) mutationGateReleaseOptions() (migration.ReleaseOptions, bool, error) {
	operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
	if operatorHome == "" {
		operatorHome = cli.env["HOME"]
	}
	if operatorHome == "" {
		return migration.ReleaseOptions{}, false, nil
	}
	configHome, err := config.ResolveConfigHome(operatorHome, cli.env)
	if err != nil {
		return migration.ReleaseOptions{}, false, err
	}
	dataHome := cli.env["SUBYARD_HOME"]
	if dataHome == "" {
		dataHome = filepath.Join(operatorHome, ".subyard")
	}
	runtimeRoot := cli.env["YARD_RUNTIME_ROOT"]
	if runtimeRoot == "" {
		runtimeRoot = filepath.Join(dataHome, "runtime")
	}
	if !filepath.IsAbs(dataHome) || filepath.Clean(dataHome) == string(filepath.Separator) {
		return migration.ReleaseOptions{}, false,
			errors.New("mutation gate operator data home must be an absolute non-root path")
	}
	if !filepath.IsAbs(runtimeRoot) || filepath.Clean(runtimeRoot) == string(filepath.Separator) {
		return migration.ReleaseOptions{}, false,
			errors.New("mutation gate runtime root must be an absolute non-root path")
	}
	runtimeRoot = runtimeRootForRepository(cli.options.RepositoryRoot, filepath.Clean(runtimeRoot))
	return migration.ReleaseOptions{
		RegistryPath:   filepath.Join(cli.options.RepositoryRoot, "config", "migrations.json"),
		RepositoryRoot: cli.options.RepositoryRoot,
		RuntimeRoot:    runtimeRoot,
		ConfigHome:     configHome,
		DataHome:       filepath.Clean(dataHome),
		Version:        Version,
		Executable:     cli.options.DispatcherPath,
		Incus:          "incus",
		Environment:    environmentList(cli.env, nil),
		Diagnostics:    cli.options.Stderr,
		Stderr:         cli.options.Stderr,
	}, true, nil
}

func (cli *CLI) inspectMutationGate(ctx context.Context, yard string) (*releasetransition.Outcome, error) {
	outcome, _, err := cli.inspectMutationGateInspection(ctx, yard)
	return outcome, err
}

func (cli *CLI) inspectMutationGateInspection(
	ctx context.Context,
	yard string,
) (*releasetransition.Outcome, *releasetransition.Inspection, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return nil, nil, err
	}
	runtime := releaseruntime.New(cli.releaseRuntimeConfig(releaseruntime.RuntimeContext{OperatorHome: firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), DataHome: options.DataHome, ConfigHome: options.ConfigHome, RuntimeRoot: options.RuntimeRoot, OperationID: cli.env["SUBYARD_OPERATION_ID"]}))
	defer runtime.Close()
	v2, err := runtime.InspectMutationGateInspection(
		ctx, options.RuntimeRoot, options.ConfigHome, "default",
	)
	if err != nil {
		return nil, nil, err
	}
	if v2 != nil && v2.Outcome.Status != releasetransition.StatusReady {
		return v2.Outcome, v2, nil
	}
	return nil, nil, nil
}

// RPC error codes for release gate refusals that do not carry an outcome code.
const (
	rpcMutationGateFailedCode = rpc.CodeMutationGateFailed
	rpcTransitionRequiredCode = rpc.CodeTransitionRequired
)

func New(options Options) (*CLI, error) {
	root, err := filepath.Abs(options.RepositoryRoot)
	if err != nil {
		return nil, err
	}
	options.RepositoryRoot = filepath.Clean(root)
	if options.Program == "" {
		options.Program = "yard"
	}
	if options.DispatcherPath == "" {
		options.DispatcherPath = options.Program
	}
	if options.Stdin == nil {
		options.Stdin = strings.NewReader("")
	}
	if options.Stdout == nil {
		options.Stdout = io.Discard
	}
	if options.Stderr == nil {
		options.Stderr = io.Discard
	}
	manifestFile, err := os.Open(filepath.Join(root, "config", "commands.registry"))
	if err != nil {
		return nil, fmt.Errorf("open command manifest: %w", err)
	}
	manifest, parseErr := command.Parse(manifestFile)
	closeErr := manifestFile.Close()
	if parseErr != nil {
		return nil, parseErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	for _, definition := range manifest.Commands() {
		if _, err := resolveCoreCommand(definition); err != nil {
			return nil, err
		}
	}
	settings, err := config.LoadCatalog(root)
	if err != nil {
		return nil, err
	}
	for _, definition := range settings.Profiles() {
		if definition.Runtime == nil {
			continue
		}
		switch definition.Runtime.ActivationID {
		case "materialized-config", "test-vm-broker", "host-power":
			return nil, fmt.Errorf("profile runtime activation ID conflicts with core: %s", definition.Runtime.ActivationID)
		}
	}
	resources, err := resource.Load(root)
	if err != nil {
		return nil, err
	}
	coreActions, err := application.NewCoreActionRegistry()
	if err != nil {
		return nil, fmt.Errorf("create core action registry: %w", err)
	}
	coreActions, err = coreActions.With(resources.ActionDefinitions())
	if err != nil {
		return nil, fmt.Errorf("compose resource action registry: %w", err)
	}
	for _, definition := range resources.Definitions() {
		if _, conflict := manifest.Lookup(definition.Command); conflict {
			return nil, fmt.Errorf("profile resource command conflicts with core command: %s", definition.Command)
		}
	}
	baseEnvironment := environmentMap(options.Environment)
	delete(baseEnvironment, "SUBYARD_SUDO_PREAUTHORIZED")
	delete(baseEnvironment, "SUBYARD_PRESERVE_VM_REPORTING")
	delete(baseEnvironment, releaseruntime.BootstrapDraftInput)
	configRefusals := inheritedConfigRefusals(baseEnvironment)
	activeEnvironment := make(map[string]string, len(baseEnvironment))
	for name, value := range baseEnvironment {
		activeEnvironment[name] = value
	}
	cli := &CLI{
		catalog: settings, options: options, env: activeEnvironment, baseEnv: baseEnvironment, ownerAdmissionMutex: &sync.Mutex{},
		commandInputs: releaseruntime.CaptureCommandInputs(options.Environment, func(name string) bool { _, ok := settings.LookupSetting(name); return ok }),
		manifest:      manifest, resources: resources, inventoryRoutes: make(map[string]config.Loaded),
		discoveredOwners: make(map[string]ownerinventory.Connection), coreActions: coreActions, configRefusals: configRefusals,
	}
	cli.promptInputTerminal = func() bool { return terminalStream(options.Stdin) }
	cli.operatorTerminal = func() bool {
		return terminalStream(options.Stdin) &&
			terminalStream(options.Stdout) &&
			terminalStream(options.Stderr)
	}
	cli.openTerminal = func() (*os.File, error) {
		return os.OpenFile("/dev/tty", os.O_RDWR, 0)
	}
	cli.effectiveUID = os.Geteuid
	cli.findNFT = hostruntime.FindNFT
	return cli, nil
}

func (cli *CLI) Run(ctx context.Context) int {
	code := cli.run(ctx)
	cli.afterDispatchYardState(ctx)
	return code
}

func (cli *CLI) run(ctx context.Context) int {
	cli.localMetadataDiagnostics = !cli.releaseTransitionChild
	cli.configResources, cli.configResourcesRoot = nil, ""
	// No admission until a path decides one: each path before the release
	// gate sets exempt where it dispatches, and the gate sets the rest below.
	cli.gateAdmitted = nil
	cli.updateProgress = cli.options.Stdout
	arguments := append([]string(nil), cli.options.Arguments...)
	yard, explicit, yes, remaining, err := parseGlobals(arguments, cli.env["SUBYARD_YARD"])
	if err != nil {
		cli.errorf("%v", err)
		return 2
	}
	// Credential assignments may address a local yard by its stable ID.
	if domain.YardIDShape(yard) {
		if configHome, homeErr := config.ResolveConfigHome(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), cli.env); homeErr == nil {
			if yard, err = config.ResolveYardSelector(configHome, yard); err != nil {
				cli.errorf("%v", err)
				return 1
			}
		}
	}
	if len(remaining) == 0 {
		cli.usage()
		return 0
	}
	if code, handled := cli.globalQuery(remaining); handled {
		return code
	}
	name := remaining[0]
	if name == "_vm-start-policy" {
		cli.errorf("_vm-start-policy must be invoked directly without global options")
		return 2
	}
	if name == "_installation" {
		return cli.runInstallation(ctx, remaining[1:])
	}
	if name == yardStateRefreshCommand && len(remaining) == 1 {
		return cli.runYardStateRefresh(ctx, "")
	}
	if name == yardStateRefreshCommand && len(remaining) == 3 && remaining[1] == "--changed" &&
		(remaining[2] == yardStateHostChange || domain.YardIDShape(remaining[2])) {
		return cli.runYardStateRefresh(ctx, remaining[2])
	}
	if name == "_uninstall-resume" {
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt} // the recovery owns its admission
		code, noStore := cli.runFullTeardownRecovery(ctx, remaining[1:])
		if noStore {
			cli.errorf("No saved full uninstall plan. Run 'yard teardown --full' again.")
			return 1
		}
		return code
	}
	commandArguments := append([]string(nil), remaining[1:]...)
	if yes {
		commandArguments = append([]string{"--yes"}, commandArguments...)
	}
	definition, core := cli.manifest.Lookup(name)
	if code, done := cli.admitTeardownInvocation(ctx, definition, core, yard, commandArguments); done {
		return code
	}
	resourceDefinition, profileResource := cli.resources.Lookup(name)
	if !core && !profileResource {
		cli.errorf("unknown command %q\nTry %q.", name, cli.options.Program+" --help")
		return 2
	}
	// A migration child addresses its exact yard; registration may not exist yet.
	if core && !cli.releaseTransitionChild && (definition.Handler == "@service" || definition.Handler == "@test-vms" && !testVMLogsInvocation(commandArguments)) && !commandHelpRequested(commandArguments) {
		selected, arguments, selectionErr := cli.selectServiceInvocation(ctx, definition, commandArguments)
		if selectionErr != nil {
			return cli.reportServiceError(commandArguments, selectionErr)
		}
		yard, explicit, commandArguments = selected, true, arguments
	}
	admission := cli.admission(definition, core, resourceDefinition, profileResource, commandArguments, explicit)
	readOnlyInvocation := admission.readOnly
	sharedChange := sharedOwnerChange(definition, commandArguments)
	// A full uninstall binds the data home: it starts no refresh that could
	// write there.
	fullUninstall := definition.Handler == "@teardown" && slices.Contains(commandArguments, "--full")
	if !commandHelpRequested(commandArguments) && admission.early != earlyRPC && !fullUninstall {
		cli.yardStateDispatch = &yardStateDispatch{readOnly: readOnlyInvocation, host: sharedChange}
	}
	identityRecovery := false
	// Schema validation only reads configuration and reports its own root refusals.
	if !readOnlyInvocation && definition.Handler != "@release-transition" && admission.early != earlyConfigValidate {
		var err error
		identityRecovery, err = cli.admitDeveloperIdentity(ctx, yard, definition.Handler, commandArguments)
		if err != nil {
			cli.errorf("developer identity: %v", err)
			if definition.Handler == "@config" {
				cli.reportConfigNext(err)
			}
			return 1
		}
	}
	if !readOnlyInvocation && !commandHelpRequested(commandArguments) && sharedChange {
		home := firstNonempty(cli.env["SUBYARD_HOME"], filepath.Join(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), ".subyard"))
		pending, err := hardCleanupJournalPaths(home)
		if err != nil || len(pending) > 0 {
			cli.errorf("hard cleanup is pending; finish selected-yard recovery before changing shared owner configuration or runtime")
			return 1
		}
	}
	if code, refused := cli.refusePendingYardRename(definition.Handler, readOnlyInvocation || commandHelpRequested(commandArguments)); refused {
		return code
	}
	if admission.early != earlyNone {
		// Early dispatch owns its release admission.
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	}
	switch admission.early {
	case earlyNetworkHelp:
		cli.networkUsage()
		return 0
	case earlyProfileCompletion:
		packages, err := profile.Packages(cli.options.RepositoryRoot)
		if err != nil {
			cli.errorf("profile catalog: %v", err)
			return 1
		}
		for _, pkg := range packages {
			fmt.Fprintln(cli.options.Stdout, pkg.Name)
		}
		return 0
	}
	if explicit {
		cli.env["SUBYARD_YARD_EXPLICIT"] = "1"
	}
	cli.env["SUBYARD_YARD"] = yard
	if admission.early != earlyNone {
		// Early dispatch owns its release admission.
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	}
	switch admission.early {
	case earlyCurrentMigration:
		return cli.runCurrentMigration(ctx, definition, commandArguments, explicit, yes)
	case earlyHostRename:
		if code, handled := cli.runRegisteredHostRename(ctx, yard, commandArguments, yes); handled {
			return code
		}
	case earlyYardRename:
		return cli.runYardRename(ctx, yard, commandArguments, yes)
	case earlyConfigRepairAlias:
		return cli.runConfigAliasRepair(ctx, yard, admission.earlyArguments, yes)
	case earlyConfigReduceSelection:
		return cli.runSelectionSourceRepair(ctx, yard, admission.earlyArguments, yes)
	case earlyConfigValidate:
		return cli.runConfigValidate(yard, admission.earlyArguments)
	case earlyInstallationCheck:
		return cli.runInstallationCheck(ctx, explicit, commandArguments)
	case earlyHelp:
		if cli.env["SUBYARD_NO_AUDIT"] == "" {
			cli.audit(name, commandArguments, yard, "")
		}
		cli.usage()
		return 0
	case earlyRPC:
		cli.localMetadataDiagnostics = false
		if cli.env["SUBYARD_NO_AUDIT"] == "" {
			cli.audit(name, commandArguments, yard, "")
		}
		return cli.serveRPC(ctx, yard, commandArguments)
	case earlyMigrate:
		return cli.runMigration(ctx, yard, commandArguments)
	case earlyReleaseTransition:
		return cli.runReleaseTransition(ctx, commandArguments)
	case earlyHostLogs:
		if cli.env["SUBYARD_NO_AUDIT"] == "" {
			cli.audit(name, commandArguments, "", "")
		}
		return cli.runHostLogs(commandArguments)
	}
	if !identityRecovery && !readOnlyInvocation && !cli.releaseTransitionChild && core && definition.Handler == "@init" {
		code, err := cli.finishRegisteredInitMigrations(ctx, yard, commandArguments, yes)
		if err != nil {
			cli.errorf("init compatibility migrations: %v", err)
			cli.recordSetupRefusal(definition, commandArguments, readOnlyInvocation, yard, "init_migration_failed", err)
			return 1
		}
		if code > 0 {
			cli.recordSetupRefusal(definition, commandArguments, readOnlyInvocation, yard, "init_migration_refused", nil)
			return code
		}
		if code == 0 {
			cli.registeredInitMigrated = true
		}
	}
	// Every invocation carries an explicit admission kind to its prepared command.
	switch {
	case admission.gate == gateRequired && !cli.releaseTransitionChild && !identityRecovery:
		if code, done := cli.admitReleaseGate(ctx, yard, admission, resourceDefinition, commandArguments, yes); done {
			if core && code != 0 {
				cli.recordSetupRefusal(definition, commandArguments, readOnlyInvocation, yard, "release_gate_refused", nil)
			}
			return code
		}
	case admission.gate == gateSkipRead && admission.handler == "@client-projects":
		// Desktop client integration writes only host-local client files and
		// never yard or release state; the gate exempts it as on master.
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	case admission.gate == gateSkipRead:
		cli.gateAdmitted = &gateAdmission{kind: admissionRead}
	default:
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	}
	ownerDataHome := cli.env["SUBYARD_HOME"]
	if ownerDataHome == "" {
		operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
		if operatorHome == "" {
			operatorHome = cli.env["HOME"]
		}
		if operatorHome != "" {
			ownerDataHome = filepath.Join(operatorHome, ".subyard")
		}
	}
	if ownerDataHome != "" && admission.ownerRecovery {
		configHome, err := config.ResolveConfigHome(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), cli.env)
		if err != nil {
			cli.errorf("owner recovery context: %v", err)
			return 1
		}
		owner := config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{DataHome: ownerDataHome, ConfigHome: configHome}}}
		if _, err := cli.originalOwnerWrite(owner); err != nil {
			cli.errorf("owner recovery context: %v", err)
			return 1
		}
		root := filepath.Join(ownerDataHome, "owner-inventory")
		// An absent controller store has no transaction to recover. Do not create
		// the installation merely by dispatching an ordinary command.
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
			release, err := cli.admitOwnerWrite(ctx, owner)
			if err == nil {
				err = (ownerinventory.Connections{Root: root}).Recover()
				release()
			}
			if err != nil {
				cli.errorf("recover owner inventory transaction: %v", err)
				return 1
			}
		}
	}
	configSyncHome := ""
	trust := cli.sshTrust(ownerDataHome, yes || cli.env["ASSUME_YES"] == "1" || commandAssumeYes(commandArguments))
	trust.ReadOnly = core && definition.Handler == "@client-projects"
	defer trust.Close()
	ctx = transport.WithSSHTrust(ctx, trust.Options)
	configSyncPending := false
	if core && definition.Handler == "@config" {
		if admission.configSync {
			operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
			if operatorHome == "" {
				operatorHome = cli.env["HOME"]
			}
			configSyncHome, err = config.ResolveConfigHome(operatorHome, cli.env)
			if err != nil {
				cli.errorf("config sync: %v", err)
				return 2
			}
			configSyncPending, err = config.PendingConfigurationTransaction(configSyncHome)
			if err != nil {
				cli.errorf("config sync: %v", err)
				return 1
			}
		}
	}
	remotePlane := command.RemoteForward
	if core {
		remotePlane = definition.Remote
	} else if profileResource {
		invocation, _ := parseResourceInvocation(commandArguments)
		remotePlane = command.RemotePlane(resourceDefinition.RemotePolicy(invocation.verb))
	}
	var loaded config.Loaded
	var bootstrap *initBootstrap
	if cli.serviceRemote != nil {
		loaded = *cli.serviceRemote
	} else if core && definition.Handler == "@service" && !commandHelpRequested(commandArguments) {
		loaded, bootstrap, err = cli.loadServiceContext(yard, commandArguments)
	} else if core && definition.Handler == "@test-vms" && !testVMLogsInvocation(commandArguments) && !commandHelpRequested(commandArguments) {
		loaded, err = cli.loadServiceYard(yard)
	} else if core && definition.Handler == "@client-projects" {
		loaded, err = cli.loadContext("default")
	} else if core && definition.Handler == "@init" && !commandHelpRequested(commandArguments) {
		loaded, bootstrap, err = cli.loadInitContext(yard, explicit, commandArguments)
	} else if configSyncPending {
		loaded, err = cli.resolveContextAllowPending(yard)
	} else {
		loaded, err = cli.loadContext(yard)
		var refusal *domain.ConfigRefusal
		configArgs := configArguments(commandArguments)
		if core && definition.Handler == "@config" && cli.activation == nil &&
			errors.As(err, &refusal) && refusal.Code() == domain.ConfigTransactionInterrupted &&
			len(configArgs) > 0 && configArgs[0] == "set" {
			requests, parseErr := parseConfigAuthoringRequests("set", configArgs[1:], false)
			if parseErr == nil && len(requests) > 1 && !requests[0].git {
				// The batch must collect the storage refusal alongside its
				// assignment refusals before it can prepare any write.
				if pending, pendingErr := cli.resolveContextAllowPending(yard); pendingErr == nil && pending.Context.AccessKind == domain.AccessLocal {
					loaded, err = pending, nil
				}
			}
		}
	}
	if err == nil && loaded.Context.AccessKind == domain.AccessLocal && !readOnlyInvocation && definition.Handler != "@cleanup" && !commandHelpRequested(commandArguments) {
		if err := pendingHardCleanup(loaded.Context); err != nil {
			cli.errorf("%v", err)
			return 1
		}
	}
	if core && (definition.Handler == "@list" || definition.Handler == "@status" ||
		definition.Handler == "@yards") && strings.Contains(yard, "/") {
		cli.env["SUBYARD_INVENTORY_SELECTOR"] = yard
		yard = "default"
		cli.env["SUBYARD_YARD"] = yard
		loaded, err = cli.loadContext(yard)
	}
	if cli.serviceRemote == nil && strings.Contains(yard, "/") && !(core && (definition.Handler == "@list" ||
		definition.Handler == "@status" || definition.Handler == "@yards" || definition.Handler == "@client-projects")) {
		canonical := yard
		base, baseErr := cli.loadContext("default")
		if baseErr != nil {
			err = baseErr
		} else {
			if admission.registrationRepair {
				hostID, yardName, _ := strings.Cut(canonical, "/")
				localHostID, _, hostErr := configsync.ResolveHostID(base.Context.Paths.ConfigHome, base.Environment)
				if hostErr == nil && hostID != localHostID && domain.SafeName(hostID) && domain.SafeName(yardName) {
					cli.errorf("config repair-registration must run on the registration owner")
					return 2
				}
			}
			readOnlyRoute := admission.readOnlyRoute
			var results []ownerInventoryResult
			if readOnlyInvocation && !commandHelpRequested(commandArguments) && !(core && definition.Handler == "@test-vms" && testVMLogsInvocation(commandArguments)) {
				results = cli.allOwnerInventoriesForQueries(ctx, base, false)
			} else if readOnlyRoute {
				results = cli.allOwnerInventoriesReadOnly(ctx, base, false)
			} else {
				results = cli.allOwnerInventories(ctx, base, false)
			}
			selected, _, selectErr := selectOwnerYards(results, canonical)
			if selectErr != nil {
				err = selectErr
			} else if core && definition.Handler == "@project" && errors.Is(selected[0].err, ownerinventory.ErrIntegrity) {
				err = fmt.Errorf("resolve canonical project owner: %w", selected[0].err)
			} else {
				hostID := selected[0].inventory.HostID
				yardName := selected[0].inventory.Yards[0].Name
				var routeName string
				var routeErr error
				if readOnlyRoute {
					routeName, _, routeErr = cli.ownerYardRouteReadOnly(ctx, base, hostID, yardName)
				} else {
					routeName, _, routeErr = cli.ownerYardRoute(ctx, base, hostID, yardName)
				}
				if routeErr != nil {
					err = routeErr
				} else if dynamic, ok := cli.inventoryRoutes[routeName]; ok {
					loaded, err = dynamic, nil
				} else {
					loaded, err = cli.loadInventoryLoaded(routeName, base)
				}
			}
		}
	}
	if err != nil && core && !explicit &&
		(definition.Handler == "@list" || definition.Handler == "@yards") &&
		config.IsRetiredYardTemplate(err) {
		yard = "default"
		cli.env["SUBYARD_YARD"] = yard
		loaded, err = cli.loadContext(yard)
	}
	if err != nil {
		operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
		if operatorHome == "" {
			operatorHome = cli.env["HOME"]
		}
		configHome, _ := config.ResolveConfigHome(operatorHome, cli.env)
		if core && definition.Handler == "@config" && cli.activation == nil {
			action, argumentErr, loadErr := cli.collectConfigAuthoringRefusals(configHome, yard, commandArguments, err)
			if argumentErr != nil {
				cli.reportConfigRefusal("config "+action, configHome, argumentErr)
			}
			err = loadErr
		}
		integrity := config.KnownCause{Err: ownerinventory.ErrIntegrity, Text: "owner inventory integrity validation failed: owner HostID mismatch or unverified response", Next: "repair the verified owner connection"}
		diagnostic := config.Diagnose(configHome, err, integrity)
		if len(diagnostic.Refusals) == 1 && !diagnostic.Unclassified && config.IsRetiredYardTemplate(err) {
			// The retired schema guidance, with the yard file relative to the config home.
			cli.errorf("%s", diagnostic.Refusals[0])
		} else if len(diagnostic.Refusals) == 1 && !diagnostic.Unclassified && errors.Is(err, ownerinventory.ErrIntegrity) {
			cli.errorf("%s; %s", integrity.Text, integrity.Next)
		} else {
			label := "yard " + yard
			// The yard comes from arguments or SUBYARD_YARD; print only validated names.
			if parts := strings.Split(yard, "/"); len(parts) > 2 || slices.ContainsFunc(parts, func(part string) bool { return !domain.SafeName(part) }) {
				label = "selected yard"
			}
			cli.errorf("%s, config inspection: %s", label, diagnostic.Message("an input is invalid or unavailable; run config validate for scoped schema diagnostics"))
			// Config next steps belong to config commands; the alias repair retry
			// applies to every command that loads the conflicting source.
			next := diagnostic.Next
			if definition.Handler != "@config" {
				next = nil
			}
			if retry := config.SourceAliasRepairRetry(configHome, yard, err); retry != "" {
				next = append([]string{retry}, next...)
			}
			for _, step := range next {
				cli.errorf("Next: %s", step)
			}
		}
		if core {
			cli.recordSetupRefusal(definition, commandArguments, readOnlyInvocation, yard, "configuration_invalid", err)
		}
		return 2
	}
	if admission.ownerRecovery {
		if err := cli.recoverLocalHostRename(ctx, loaded); err != nil {
			cli.errorf("recover owner HostID rename: %v", err)
			return 1
		}
	}
	loadedContext := loaded.Context
	if cli.yardStateDispatch != nil {
		cli.yardStateDispatch.yard = &loadedContext
	}
	if admission.teardownScope {
		commandArguments, err = cli.chooseTeardownScope(loaded.Context, commandArguments)
		if err != nil {
			cli.errorf("teardown: %v", err)
			return 2
		}
		if slices.Contains(commandArguments, "--full") {
			cli.env["SUBYARD_NO_AUDIT"] = "1"
			cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
		} else if !cli.releaseTransitionChild {
			if code, done := cli.admitTeardownGate(ctx, yard, commandArguments); done {
				return code
			}
		}
	}
	cli.ensureOperationID()
	if core && definition.Handler == "@test-vms" && testVMLogsInvocation(commandArguments) {
		orchestrator := cli.operationOrchestrator(
			cli.env["SUBYARD_OPERATION_ID"], loaded, nil, &definition,
		)
		plan, planErr := orchestrator.PlanAction(
			ctx, loaded.Context, definition.Name, domain.RemotePolicy(definition.Remote),
			"test-vms.logs", domain.ActionDelta{}, yes || cli.env["ASSUME_YES"] == "1",
		)
		if planErr != nil {
			cli.errorf("plan test-vms logs: %v", planErr)
			return 1
		}
		remote := ""
		if loaded.Context.AccessKind == domain.AccessRemote {
			remote = loaded.Context.OwnerEndpoint
		}
		if cli.env["SUBYARD_NO_AUDIT"] == "" {
			cli.audit(name, commandArguments, yard, remote)
		}
		if plan.Target == domain.TargetRemoteOwner {
			return cli.forwardRemote(ctx, loaded.Context, definition.Name, commandArguments)
		}
		return cli.runTestVMLogs(ctx, commandArguments)
	}
	if configSyncPending && loaded.Context.AccessKind == domain.AccessLocal {
		switch {
		case admission.syncCheck:
			cli.errorf("config sync --check: interrupted transaction requires recovery by a normal config sync")
			return 1
		case admission.syncStatus:
			return cli.runPendingConfigSyncStatus(ctx, configSyncHome, configSyncStatusArguments(commandArguments))
		default:
			if recoveryErr := resumeInterruptedConfigSync(configSyncHome); recoveryErr != nil {
				cli.errorf("config sync recovery: %v", recoveryErr)
				return 1
			}
			loaded, err = cli.loadContext(yard)
			if err != nil {
				cli.errorf("%v", err)
				return 2
			}
			loadedContext = loaded.Context
		}
	}
	if core && !commandHelpRequested(commandArguments) {
		if definition.Handler == "@update" && loaded.Context.AccessKind == domain.AccessRemote {
			// The owner must assess and confirm each update phase. A controller
			// prompt cannot become general --yes consent for a later owner plan.
			if (yes || cli.env["ASSUME_YES"] == "1") && !commandAssumeYes(commandArguments) {
				commandArguments = append(slices.Clone(commandArguments), "--yes")
			}
			if cli.env["SUBYARD_NO_AUDIT"] == "" {
				cli.audit(name, commandArguments, yard, loaded.Context.OwnerEndpoint)
			}
			return cli.forwardRemote(ctx, loaded.Context, definition.Name, commandArguments)
		}
		behavior, resolveErr := resolveCoreCommand(definition)
		if resolveErr != nil {
			cli.errorf("%v", resolveErr)
			return 2
		}
		if behavior.prepare != nil && definition.Handler != "@resource" && (definition.Handler != "@keys" || credentialExactInvocation(definition, commandArguments)) && (definition.Handler != "@config" || configExactInvocation(loaded, commandArguments)) {
			prepared, prepareErr := cli.prepareCommand(ctx, prepareCommandRequest{
				Loaded: loaded, Definition: definition, Arguments: commandArguments,
				ExplicitYard: explicit, ReadOnly: readOnlyInvocation, Bootstrap: bootstrap, InteractiveSetup: true,
				OnResolved: func(resolved config.Loaded, arguments []string) {
					remote := ""
					if resolved.Context.AccessKind == domain.AccessRemote {
						remote = resolved.Context.OwnerEndpoint
					}
					if cli.env["SUBYARD_NO_AUDIT"] == "" &&
						!(definition.Handler == "@client-projects" && slices.Contains(arguments, "--check")) {
						cli.audit(name, arguments, yard, remote)
					}
				},
			})
			if prepareErr != nil {
				if definition.Handler == "@update" &&
					!slices.Contains(commandArguments, "--check") &&
					!commandHelpRequested(commandArguments) {
					operationID := cli.ensureOperationID()
					status, code := "failure", "preparation_failed"
					if errors.Is(prepareErr, context.Canceled) || errors.Is(prepareErr, context.DeadlineExceeded) {
						status, code = "interrupted", "context_cancelled"
					}
					var execution *releaseExecution
					if verified, ok := releaseruntime.VerifiedPreparation(prepareErr); ok {
						execution = &releaseExecution{prepared: verified}
					}
					if historyErr := cli.recordUpdateTerminal(
						commandArguments, operationID, "prepare", status, code, execution,
					); historyErr != nil {
						cli.errorf("update history: %v", historyErr)
					}
				}
				cli.recordSetupRefusal(definition, commandArguments, readOnlyInvocation, loaded.Context.YardName, "preparation_failed", prepareErr)
				exit := cli.reportPreparationError(definition, prepareErr)
				if !readOnlyInvocation && !slices.Contains(commandArguments, "--check") {
					cli.publishAfterCommand(ctx, definition, loaded, commandArguments)
				}
				return exit
			}
			defer prepared.Close()
			exit := cli.runPreparedCommand(ctx, prepared, yes || cli.env["ASSUME_YES"] == "1")
			if !readOnlyInvocation && !slices.Contains(commandArguments, "--check") {
				cli.publishAfterCommand(ctx, definition, prepared.Loaded, commandArguments)
			}
			return exit
		}
	}
	var projectRun *projectExecution
	if !commandHelpRequested(commandArguments) {
		projectRun, err = cli.prepareProjectExecution(
			ctx, loaded, definition, commandArguments, explicit, readOnlyInvocation,
		)
		if err != nil {
			cli.errorf("prepare %s: %v", name, err)
			return 1
		}

	}
	if projectRun != nil {
		defer cli.abortProjectExecution(context.Background(), projectRun)
		loaded = projectRun.Loaded
		loadedContext = loaded.Context
		commandArguments = projectRun.Arguments
		for key, value := range projectRun.Environment {
			cli.env[key] = value
		}
	}
	remote := ""
	if loadedContext.AccessKind == domain.AccessRemote {
		remote = loadedContext.OwnerEndpoint
	}
	if name != "_info" && cli.env["SUBYARD_NO_AUDIT"] == "" {
		cli.audit(name, commandArguments, yard, remote)
	}

	target, routeErr := application.Route(loadedContext, domain.RemotePolicy(remotePlane))
	if routeErr != nil {
		if remotePlane == command.RemoteDeny {
			if name == "ssh-agent" {
				cli.errorf("ssh-agent must run on the yard's owner host, where the key and terminal are available")
			} else {
				fmt.Fprintf(cli.options.Stderr, "%s is host-local — use sync or clone\n", name)
			}
		} else {
			cli.errorf("route %s: %v", name, routeErr)
		}
		return 1
	}
	releaseProject, projectErr := cli.beginProjectMutation(ctx, projectRun)
	if projectErr != nil {
		cli.errorf("prepare %s: %v", name, projectErr)
		return 1
	}
	defer func() {
		cli.abortProjectExecution(context.Background(), projectRun)
		releaseProject()
	}()
	if target == domain.TargetRemoteOwner {
		if profileResource && cli.resourceExactInvocation(resourceDefinition, commandArguments) {
			definition := resourceCommandDefinition(resourceDefinition)
			prepared, err := cli.prepareCommand(ctx, prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: commandArguments, ExplicitYard: explicit, ReadOnly: true})
			if err != nil {
				return cli.reportPreparationError(definition, err)
			}
			defer prepared.Close()
			return cli.runPreparedCommand(ctx, prepared, yes || cli.env["ASSUME_YES"] == "1")
		}
		if core && definition.Name == "keys" {
			return cli.runRemoteKeys(ctx, loaded, definition, commandArguments)
		}
		return cli.forwardRemote(ctx, loadedContext, name, commandArguments)
	}
	if core && definition.Handler == "@logs" && hostLogInvocation(commandArguments) {
		return cli.runHostLogs(commandArguments)
	}
	if admission.configSync {
		configSyncTarget, configSyncRouteErr := application.Route(
			loadedContext, domain.RemoteOnOwner,
		)
		if configSyncRouteErr != nil {
			cli.errorf("route config sync: %v", configSyncRouteErr)
			return 1
		}
		if configSyncTarget == domain.TargetRemoteOwner {
			return cli.forwardRemote(ctx, loadedContext, name, commandArguments)
		}
	}
	switch definition.Handler {
	case "@client-projects":
		cli.clientProjectsUsage(definition)
		return 0
	case "@check":
		return cli.runHostCheck(ctx, loaded, commandArguments)
	case "@security":
		return cli.runSecurity(ctx, loaded, commandArguments)
	case "@keys":
		return cli.runKeys(ctx, loaded, definition, commandArguments)
	case "@ssh-agent":
		return cli.runSSHAgent(ctx, loaded, definition, commandArguments)
	case "@update":
		return cli.runUpdate(ctx, loaded, definition, commandArguments)
	case "@integration":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s integration enable|disable <id> | status [id] [--json]\n", cli.options.Program)
		return 0
	case "@profile":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s profile list [--json] | enable|disable|setup|status <id> [--yes] [--json]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "Manage a profile that declares an owner service, without general yard initialization.")
		fmt.Fprintln(cli.options.Stdout, "Enable and disable require an existing running yard; only that profile's owner/guest hook runs.")
		fmt.Fprintln(cli.options.Stdout, "Enable offers missing setup interactively. Setup prepares the owner connection separately, even while the yard is stopped.")
		fmt.Fprintln(cli.options.Stdout, "Run setup on the owner host. --yes and non-interactive commands require an existing protected connection.")
		fmt.Fprintln(cli.options.Stdout, "Disable preserves shared credentials. Status reports selection, connection and observed runtime; --json applies only to status.")
		return 0
	case "@config":
		return cli.runConfig(ctx, loaded, commandArguments)
	case "@status":
		return cli.runStatus(ctx, loaded, explicit, commandArguments)
	case "@space":
		return cli.runSpace(ctx, loaded, explicit, commandArguments)
	case "@info":
		return cli.runOwnerInfo(ctx, loaded)
	case "@yards":
		return cli.runYards(ctx, loaded, commandArguments)
	case "@host":
		return cli.runHost(ctx, loaded, commandArguments)
	case "@authorize":
		return cli.runAuthorize(ctx, loaded, commandArguments)
	case "@logs":
		return cli.runLogs(ctx, loaded, commandArguments)
	case "@usage":
		return cli.runUsage(ctx, loaded, commandArguments)
	case "@shell":
		return cli.runShell(ctx, loaded, commandArguments, projectRun)
	case "@list":
		return cli.runProjectList(ctx, loaded, explicit, commandArguments)
	case "@state":
		return cli.runProjectState(ctx, loaded, commandArguments, false)
	case "@project-state":
		return cli.runProjectState(ctx, loaded, commandArguments, true)
	case "@remote":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s remote add <name> <user@host> [--yard <yard>] | repair-key <name> | remove <name> | list\n", cli.options.Program)
		return 0
	case "@project", "@project-env":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s %s\n", cli.options.Program, definition.Display)
		return 0
	case "@init":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s init [--configs | --reset | --profile <name> | --continue-legacy | --adopt] [--yes]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "\nWith -Y <new-name>, plain init creates a local yard with no environment profiles or coding tools and chooses an available owner-local SSH port.\nExisting yards retain their saved settings and selections; --profile creates a new yard from a named-yard preset.")
		fmt.Fprintln(cli.options.Stdout, "\n--adopt registers an assessed existing local yard, then completes ordinary initialization under the same reviewed plan and confirmation. Compatibility migrations retain persistent data and desired power; any required temporary restart asks for separate later confirmation. Unproven shared infrastructure and host namespaces remain preserved.\n--continue-legacy assesses a protected local legacy yard for normal reconciliation only; it grants no reset or full removal ownership.\nInteractive init offers initial setup declared by selected profiles.\nLeave a setup field empty to skip; --yes and non-interactive runs leave profile settings unchanged.")
		return 0
	case "@lifecycle":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s %s\n", cli.options.Program, definition.Display)
		return 0
	case "@provision":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s provision [profile | --list]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "With a profile, reconcile prerequisites and install its toolchain under one confirmation.")
		fmt.Fprintln(cli.options.Stdout, "A new profile is added to this yard's local selection, including with a registered Git source.")
		fmt.Fprintln(cli.options.Stdout, "Use config set ENVIRONMENT_PROFILES with --scope yard --git to save the selection in Git explicitly.")
		fmt.Fprintln(cli.options.Stdout, "Existing profiles are preserved. Profiles without an install hook only reconcile the yard; dedicated-role restrictions still apply.")
		fmt.Fprintln(cli.options.Stdout, "Without a profile, install the selected toolchains without changing profile selection. --list lists available install hooks.")
		return 0
	case "@service":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s service <register|install|start|stop|update|remove> ID [--owner ID] [--pool ID] [--yard NAME] [--yes]\n", cli.options.Program)
		return 0
	case "@test-vms":
		fmt.Fprintf(cli.options.Stdout,
			"Usage: %s test-vms [--owner ID] [--pool ID] <logs [-n N] [-f] [--slot N] | status [--json] | refresh subyard-pair|android-test [--image debian-13|ubuntu-24.04|ubuntu-26.04] | revoke --slot N | recover --slot N | retire-legacy --slot N>\n",
			cli.options.Program)
		return 0
	case "@teardown":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s teardown [--keep-data | --reset-config | --full] [--yes]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "  --reset-config  remove selected local settings after cleanup; suppress previous nonlocal yard fallback")
		return 0
	case "@cleanup":
		fmt.Fprintf(cli.options.Stdout, "Usage: %s cleanup [--soft | --hard] [--yes]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "Default --soft clears only explicitly declared disposable profile caches in the selected live yard. Cache roots and permissions remain. An active build may need a retry.")
		fmt.Fprintln(cli.options.Stdout, "--hard independently backs up registered projects, deletes and recreates the selected environment, then restores projects and registrations. Other guest data is discarded. An interruption retains the backup and recovery checkpoint.")
		return 0
	}
	if profileResource {
		return cli.runResourceCommand(
			ctx, loaded, resourceDefinition, commandArguments,
			yes || cli.env["ASSUME_YES"] == "1",
		)
	}
	if definition.Handler == "@resource" {
		resourceArguments := commandArguments
		if yes && len(resourceArguments) != 0 && resourceArguments[0] == "--yes" {
			resourceArguments = resourceArguments[1:]
		}
		if len(resourceArguments) == 0 {
			cli.errorf("'svc' needs a resource name or command (see '%s --resources')", cli.options.Program)
			return 2
		}
		selected, ok := cli.resources.Lookup(resourceArguments[0])
		if !ok {
			cli.errorf("unknown resource %q (see '%s --resources')", resourceArguments[0], cli.options.Program)
			return 2
		}
		return cli.runResourceCommand(
			ctx, loaded, selected, resourceArguments[1:],
			yes || cli.env["ASSUME_YES"] == "1",
		)
	}
	path := filepath.Join(cli.options.RepositoryRoot, "scripts", definition.Handler)
	handlerArguments := commandArguments
	if definition.Arg0 != "" {
		handlerArguments = append([]string{definition.Arg0}, handlerArguments...)
	}
	code := cli.runCommand(ctx, path, handlerArguments, cli.handlerEnvironment(definition.Name, definition.Arg0))
	if code == 0 && projectRun != nil {
		if err := cli.commitProjectExecution(ctx, projectRun); err != nil {
			cli.errorf("commit %s: %v", name, err)
			return 1
		}
	}
	return code
}

// resumeInterruptedConfigSync is continuation of a prior apply, not mutation in
// the next command's preflight. configsync.Apply writes the validated journal
// only after its operation was authorized. Recover either finishes cleanup for
// that exact committed manifest or rolls back exact journal entries, refusing
// external drift. It must finish before config.Load can build the next exact
// owner-side action plan.
func resumeInterruptedConfigSync(configHome string) error {
	return configsync.Recover(configHome)
}

func configSyncInvocation(arguments []string) (bool, bool, bool) {
	if len(arguments) != 0 && (arguments[0] == "-y" || arguments[0] == "--yes") {
		arguments = arguments[1:]
	}
	if len(arguments) == 0 {
		return false, false, false
	}
	switch arguments[0] {
	case "sync":
		if len(arguments) >= 2 {
			switch arguments[1] {
			case "status":
				return true, false, true
			case "help", "--help", "-h", "path":
				return false, false, false
			case "pull", "push", "connect":
				// Only the bare sync parser has --check; these verbs read it, if
				// at all, as an option value, such as push -m --check.
				return true, false, false
			}
		}
		// The bare sync parser takes no option values: a --check token is the
		// flag. A shape it would refuse is no reader.
		check := false
		for _, argument := range arguments[1:] {
			switch argument {
			case "--check":
				check = true
			case "--adopt", "--apply", "-y", "--yes":
			default:
				if strings.HasPrefix(argument, "-") {
					return true, false, false
				}
			}
		}
		return true, check, false
	default:
		return false, false, false
	}
}

func configSyncStatusArguments(arguments []string) []string {
	if len(arguments) != 0 && (arguments[0] == "-y" || arguments[0] == "--yes") {
		arguments = arguments[1:]
	}
	if len(arguments) >= 2 && arguments[0] == "sync" && arguments[1] == "status" {
		return arguments[2:]
	}
	return nil
}

func (cli *CLI) projectObserver() ports.ProjectObserver {
	if cli.options.ProjectObserver != nil {
		return cli.options.ProjectObserver
	}
	incusPort, executor := cli.statusPorts()
	return projectruntime.Runtime{Incus: incusPort, Executor: executor}
}

func (cli *CLI) projectDataPlane() ports.YardExecutor {
	if cli.options.ProjectData != nil {
		return cli.options.ProjectData
	}
	_, executor := cli.statusPorts()
	streamer, _ := executor.(ports.InstanceStreamExecutor)
	return projectruntime.Runtime{
		Executor: executor, Streamer: streamer,
		Environment: environmentList(cli.env, nil), Timeout: 10 * time.Minute, MaxBytes: 64 << 20,
	}
}

func (cli *CLI) projectArchiver() ports.DirectoryArchiver {
	if cli.options.ProjectArchive != nil {
		return cli.options.ProjectArchive
	}
	return projectruntime.TarArchiver{Environment: environmentList(cli.env, nil)}
}

func (cli *CLI) projectExportStore(loaded config.Loaded) ports.ProjectExportStore {
	if cli.options.ProjectExports != nil {
		return cli.options.ProjectExports
	}
	return projectruntime.PatchStore{Directory: filepath.Join(loaded.Context.Paths.DataHome, "exports")}
}

func (cli *CLI) projectVSCode(loaded config.Loaded) ports.VSCode {
	if cli.options.ProjectVSCode != nil {
		return cli.options.ProjectVSCode
	}
	program, err := exec.LookPath("code")
	if err != nil {
		return nil
	}
	return transport.Process{Program: program, Env: environmentList(cli.env, nil), MaxBytes: 4 << 20}
}

func (cli *CLI) projectDeviceManager() ports.InstanceDeviceManager {
	if cli.options.ProjectDevices != nil {
		return cli.options.ProjectDevices
	}
	incusPort, _ := cli.statusPorts()
	manager, _ := incusPort.(ports.InstanceDeviceManager)
	return manager
}

func openProjectStore(ctx context.Context, directory string) (*state.FileStore, error) {
	store, err := state.NewFileStore(directory)
	if err != nil {
		return nil, err
	}
	if _, err := store.RepairLegacyPermissions(ctx); err != nil {
		return nil, err
	}
	if _, err := store.MigrateLegacyNames(ctx); err != nil {
		return nil, err
	}
	return store, nil
}

type readOnlyProjectStore struct{ store *state.FileStore }

func openProjectStoreReadOnly(directory string) (readOnlyProjectStore, error) {
	store, err := state.NewFileStore(directory)
	if err != nil {
		return readOnlyProjectStore{}, err
	}
	return readOnlyProjectStore{store: store}, nil
}

func (store readOnlyProjectStore) List(ctx context.Context) ([]domain.ProjectRecord, error) {
	return store.store.ListReadOnly(ctx)
}

func (store readOnlyProjectStore) Get(ctx context.Context, id string) (domain.ProjectRecord, error) {
	return store.store.GetReadOnly(ctx, id)
}

func (store readOnlyProjectStore) Put(context.Context, domain.ProjectRecord) error {
	return errors.New("read-only project store")
}

func (store readOnlyProjectStore) Delete(context.Context, string) error {
	return errors.New("read-only project store")
}

func (cli *CLI) statusPorts() (reconcileruntime.IncusReader, ports.InstanceExecutor) {
	if cli.coldNative {
		absent := incusclient.NewAbsent()
		return absent, absent
	}
	incusPort := cli.options.Incus
	executor := cli.options.Executor
	if incusPort == nil || executor == nil {
		client := incusclient.New(cli.env["SUBYARD_INCUS_SOCKET"], "projects")
		client.PreserveReportingVMConfig = cli.env["SUBYARD_PRESERVE_VM_REPORTING"] == "1"
		if incusPort == nil {
			incusPort = client
		}
		if executor == nil {
			executor = client
		}
	}
	return incusPort, executor
}

// localStatusFacts reads status for this controller: repair hints carry the
// yard selector. An owner answering a remote status keeps bare hints, since
// its yard name need not select that yard on the controller.
func (cli *CLI) localStatusFacts(loaded config.Loaded, egress *egressAudit) ports.StatusFactsReader {
	return cli.auditedStatusFacts(loaded, cli.yardHint(loaded.Context), egress)
}

func (cli *CLI) statusFacts(loaded config.Loaded, program string) ports.StatusFactsReader {
	return cli.auditedStatusFacts(loaded, program, nil)
}

// auditedStatusFacts also keeps the security audit's host egress check in
// egress, when given, for the read's egress drift line.
func (cli *CLI) auditedStatusFacts(loaded config.Loaded, program string, egress *egressAudit) ports.StatusFactsReader {
	if cli.options.StatusFacts != nil {
		return cli.options.StatusFacts
	}
	environment := make(map[string]string, len(loaded.Environment)+5)
	for key, value := range loaded.Environment {
		environment[key] = value
	}
	environment["SUBYARD_CONFIG_LOADED"] = "1"
	environment["SUBYARD_ENGINE_CONTEXT"] = "1"
	environment["SUBYARD_ENGINE_CONTEXT_SCHEMA"] = "1"
	environment["SUBYARD_REPOSITORY_ROOT"] = cli.options.RepositoryRoot
	environment["PROG"] = cli.options.Program
	definitions := cli.resources.Definitions()
	profiles := strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])
	definitions = slices.DeleteFunc(definitions, func(definition resource.Definition) bool {
		return !slices.Contains(profiles, definition.Profile)
	})
	incusPort, executor := cli.statusPorts()
	return statusruntime.Runtime{
		Environment: environment, Resources: definitions, Integrations: loaded.Catalog.Integrations(), Profiles: loaded.Catalog.Profiles(), Program: program,
		Incus: incusPort, Executor: executor, Security: cli.auditedSecurityChecker(loaded, io.Discard, io.Discard, egress),
	}
}

func (cli *CLI) runStatus(
	ctx context.Context,
	loaded config.Loaded,
	explicit bool,
	arguments []string,
) int {
	all, refresh := !cli.yardSelectionExplicit(loaded, explicit), false
	for _, argument := range arguments {
		switch argument {
		case "--all":
			all = true
		case "--refresh":
			refresh = true
		case "-h", "--help":
			fmt.Fprintf(cli.options.Stdout, `Usage: %s status [--all] [--refresh]

Without a yard selector, show the owner-inventory summary for all known yards.
With -Y/--yard or @<yard>, show detailed status for that one yard.
--all explicitly requests the summary and overrides a yard selector.
--refresh rechecks a local yard's readiness instead of showing recorded checks.
`, cli.options.Program)
			return 0
		case "--yes":
		default:
			cli.errorf("unknown option %q", argument)
			return 2
		}
	}
	if !all {
		if selector := cli.env["SUBYARD_INVENTORY_SELECTOR"]; selector != "" {
			results := cli.allOwnerInventoriesForStatus(ctx, loaded)
			selected, _, err := selectOwnerYards(results, selector)
			if err != nil {
				cli.errorf("status: %v", err)
				return 1
			}
			if errors.Is(selected[0].err, ownerinventory.ErrIntegrity) {
				cli.errorf("status: %v", selected[0].err)
				return 1
			}
			hostID := selected[0].inventory.HostID
			yard := selected[0].inventory.Yards[0]
			localHostID := results[0].inventory.HostID
			if hostID == localHostID {
				local, loadErr := cli.loadInventoryLoaded(yard.Name, loaded)
				if loadErr != nil {
					cli.errorf("status: %v", loadErr)
					return 1
				}
				return cli.printYardStatus(ctx, local, refresh)
			}
			status, ownerEndpoint, statusErr := cli.remoteOwnerYardStatus(ctx, loaded, hostID, yard.Name)
			if statusErr != nil {
				cli.errorf("remote status: %v", statusErr)
				return 1
			}
			fmt.Fprintf(cli.options.Stdout, "%s/%s  %s\n", hostID, yard.Name, displayYardState(status.State, status.StartState))
			cli.printAddressWait(status.WaitingForAddresses)
			for _, endpoint := range status.DeferredPublications {
				fmt.Fprintf(cli.options.Stdout, "  publication waiting for address: %s\n", endpoint)
			}
			fmt.Fprintf(cli.options.Stdout, "  projects %d\n", status.ProjectCount)
			fmt.Fprintf(cli.options.Stdout, "  ssh      %s:%d\n",
				status.Context.DevUser, status.Context.SSHPort)
			cli.printRemoteStatusFacts(status, ownerEndpoint)
			cli.printReleaseReadiness(cli.remoteReleaseReadiness(ctx, ownerEndpoint), ownerEndpoint)
			return 0
		}
		if loaded.Context.AccessKind == domain.AccessRemote {
			status, err := cli.remoteYardStatus(ctx, loaded.Context)
			if err != nil {
				cli.errorf("remote status: %v", err)
				return 1
			}
			fmt.Fprintf(cli.options.Stdout, "%s/%s  %s\n",
				loaded.Context.OwnerEndpoint, status.Context.YardName, displayYardState(status.State, status.StartState))
			cli.printAddressWait(status.WaitingForAddresses)
			for _, endpoint := range status.DeferredPublications {
				fmt.Fprintf(cli.options.Stdout, "  publication waiting for address: %s\n", endpoint)
			}
			fmt.Fprintf(cli.options.Stdout, "  projects %d\n", status.ProjectCount)
			fmt.Fprintf(cli.options.Stdout, "  ssh      %s:%d\n",
				status.Context.DevUser, status.Context.SSHPort)
			cli.printRemoteStatusFacts(status, loaded.Context.OwnerEndpoint)
			cli.printReleaseReadiness(cli.remoteReleaseReadiness(ctx, loaded.Context.OwnerEndpoint), loaded.Context.OwnerEndpoint)
			return 0
		}
		return cli.printYardStatus(ctx, loaded, refresh)
	}
	results := cli.allOwnerInventoriesForStatus(ctx, loaded)
	releases := cli.summaryReleaseReadiness(ctx, loaded, results)
	var localGate yardGate
	yardScoped := false
	if len(releases) != 0 {
		localGate, yardScoped = cli.statusYardGate(ctx, releases[0])
	}
	if yardScoped {
		fmt.Fprintln(cli.options.Stdout, localGate.releaseLine())
	}
	cli.printSummaryCredentialRotationHint(ctx, loaded)
	code := 0
	first := true
	for index, result := range results {
		if result.err != nil {
			code = 1
			fmt.Fprintf(cli.options.Stderr, "Warning: owner inventory refresh: %v\n", result.err)
		}
		for _, yard := range result.inventory.Yards {
			if !first {
				fmt.Fprintln(cli.options.Stdout)
			}
			first = false
			fmt.Fprintf(cli.options.Stdout, "%s/%s  %s\n",
				result.inventory.HostID, yard.Name, displayYardState(yard.State, yard.StartState))
			cli.printAddressWait(yard.WaitingForAddresses)
			for _, endpoint := range yard.DeferredPublications {
				fmt.Fprintf(cli.options.Stdout, "  publication waiting for address: %s\n", endpoint)
			}
			fmt.Fprintf(cli.options.Stdout, "  instance %s (%s)\n", yard.Instance, yard.Kind)
			fmt.Fprintf(cli.options.Stdout, "  ssh      %s:%d\n", yard.DevUser, yard.SSHPort)
			fmt.Fprintf(cli.options.Stdout, "  projects %d\n", len(yard.Projects))
			owner := ""
			if index != 0 {
				owner = result.inventory.HostID
				if yard.Readiness != nil {
					cli.printYardReadinessRow(*yard.Readiness, "refresh on the owner",
						cli.options.Program+" -Y "+owner+"/"+yard.Name+" status")
				}
			} else if local, err := cli.loadInventoryLoaded(yard.Name, loaded); err == nil {
				fmt.Fprintln(cli.options.Stdout, sudoStatusLine(local.Environment["DEV_SUDO"]))
				printIgnoredAssignments(cli.options.Stdout, "  ", "", local)
				cli.printYardStateSummary(ctx, local.Context)
			}
			if index == 0 && yardScoped {
				cli.printYardAttention(localGate, yard.Name)
				continue
			}
			cli.printReleaseReadiness(releases[index], owner)
		}
		if index == 0 {
			// The first inventory is this host's, whatever yard the selector
			// names; its egress rules are read even when the inventory is not.
			label := result.inventory.HostID
			if label == "" {
				label = "local"
			}
			cli.printEgressDrift(ctx, loaded, label+"  ", nil)
		}
	}
	cli.printNetworkManagerRebootReminder()
	return code
}

// printEgressDrift names this host's egress rules that differ from its saved
// network policy, such as a removed service still applied after an
// interrupted command, and a foreign port on the yard's bridge. It reads
// only; neither is a failure. A remote host reports its own drift in its own
// status. A security audit earlier in the same status read may have checked
// the rules already; audited holds that.
func (cli *CLI) printEgressDrift(ctx context.Context, loaded config.Loaded, indent string, audited *egressAudit) {
	var err error
	if audited != nil && audited.checked {
		err = audited.err
	} else {
		service := cli.networkService([]domain.Context{loaded.Context})
		if service == nil || service.Egress == nil {
			return
		}
		err = service.CheckEgress(ctx, loaded.Context.IncusBridge)
	}
	if finding := (*yardnetwork.BridgePortError)(nil); errors.As(err, &finding) {
		fmt.Fprintf(cli.options.Stdout, "%snetwork  %v\n", indent, finding)
	}
	if errors.Is(err, yardnetwork.ErrEgressNotConverged) || errors.Is(err, yardnetwork.ErrEgressHostNetworksChanged) {
		fmt.Fprintf(cli.options.Stdout, "%snetwork  host egress rules drift: %v\n", indent, err)
	}
}

// printGuestResetRefusal names a stopped VM yard that Incus left stopped at a guest reboot and
// the host guest-reset watcher did not start. Only a stopped yard that should run costs a read.
func (cli *CLI) printGuestResetRefusal(ctx context.Context, incus ports.Incus, yard domain.Context, status domain.YardStatus) {
	if status.State != "STOPPED" || status.Desired != string(domain.PowerRunning) || yard.YardKind != domain.YardVM {
		return
	}
	reader, ok := incus.(interface {
		QMPLog(context.Context, string, string) (string, bool, error)
	})
	if !ok {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	instance, err := incus.Instance(readCtx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return
	}
	log, _, err := reader.QMPLog(readCtx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return
	}
	var clock ports.Clock = wallClock{}
	if cli.options.Clock != nil {
		clock = cli.options.Clock
	}
	if line := guestreset.StatusLine(instance, log, clock.Now(), yard.YardName); line != "" {
		fmt.Fprintf(cli.options.Stdout, "  reboot   %s\n", line)
	}
}

// sudoStatusLine names the configured DEV_SUDO mode of a local yard.
func sudoStatusLine(mode string) string {
	switch mode {
	case "yes":
		return "  sudo     yes  (passwordless)"
	case "no":
		return "  sudo     no"
	default:
		return "  sudo     prompt  (passwordless; coding agents ask before sudo)"
	}
}

func (cli *CLI) printYardStatus(ctx context.Context, loaded config.Loaded, refresh bool) int {
	store, err := openProjectStoreReadOnly(loaded.Context.Paths.StateDir)
	if err != nil {
		cli.errorf("open project state: %v", err)
		return 1
	}
	incusPort, executor := cli.statusPorts()
	var egress egressAudit
	facts, recordYardState := cli.observeYardState(ctx, loaded.Context, cli.localStatusFacts(loaded, &egress), refresh)
	service := application.StatusService{
		Incus: incusPort, Executor: executor, Store: store, Facts: facts,
		LocalAddresses: cli.localAddresses,
	}
	status, err := service.Read(ctx, loaded.Context)
	if err != nil {
		cli.errorf("status: %v", err)
		return 1
	}
	recordedAt := recordYardState()
	label := loaded.Context.YardName
	if label == "default" {
		label = "yard"
	}
	fmt.Fprintf(cli.options.Stdout, "%s  %s\n", label, displayYardState(status.State, status.StartState))
	fmt.Fprintf(cli.options.Stdout, "  desired  %s  (initialized=%s, incus-autostart=%s)\n",
		status.Desired, status.Initialized, status.IncusAutostart)
	cli.printAddressWait(status.WaitingForAddresses)
	for _, endpoint := range status.DeferredPublications {
		fmt.Fprintf(cli.options.Stdout, "  publication waiting for address: %s\n", endpoint)
	}
	cli.printGuestResetRefusal(ctx, incusPort, loaded.Context, status)
	resolvedImage := string(status.ResolvedYardImage)
	if resolvedImage == "" {
		resolvedImage = "unknown"
	}
	fmt.Fprintf(cli.options.Stdout, "  image    desired=%s resolved=%s\n",
		status.Context.YardImageRef, resolvedImage)
	if status.State == "RUNNING" {
		ip := status.IP
		if ip == "" {
			ip = "—"
		}
		fmt.Fprintf(cli.options.Stdout, "  ip       %s\n", ip)
	}
	identityState := sshidentity.Classify(
		status.Context.Paths.OperatorHome, status.Context.Paths.DataHome, status.Context.YardName,
	)
	if status.SSHConfigured {
		fmt.Fprintf(cli.options.Stdout, "  ssh      127.0.0.1:%d  (ssh %s)\n",
			status.Context.SSHPort, status.Context.SSHHost)
	} else {
		fmt.Fprintf(cli.options.Stdout, "  ssh      not set up  (run: %s init)\n",
			cli.yardHint(status.Context))
	}
	fmt.Fprintf(cli.options.Stdout, "  ssh-id   %s\n", identityState)
	mounts := "none"
	if len(status.Mounts) != 0 {
		mounts = strings.Join(status.Mounts, " ")
	}
	fmt.Fprintf(cli.options.Stdout, "  mounts   %s\n", mounts)
	if status.State == "RUNNING" {
		fmt.Fprintf(cli.options.Stdout, "  services ssh/docker = %s\n", status.Services)
		forward := "off"
		if status.Context.ForwardSSHAgent {
			forward = "on"
		}
		fmt.Fprintf(cli.options.Stdout, "  vscode   %s agent-fwd=%s  (yard code <project>)\n",
			status.VSCode, forward)
	}
	fmt.Fprintln(cli.options.Stdout, sudoStatusLine(loaded.Environment["DEV_SUDO"]))
	fmt.Fprintf(cli.options.Stdout, "  projects %d  (%s list)\n", status.ProjectCount, cli.yardHint(status.Context))
	profiles := "all"
	if len(status.Facts.Profiles) != 0 {
		profiles = strings.Join(status.Facts.Profiles, " ")
	}
	fmt.Fprintf(cli.options.Stdout, "  profiles %s\n", profiles)
	if len(status.Facts.Agents) == 0 {
		fmt.Fprintln(cli.options.Stdout, "  agents   none")
	} else {
		fmt.Fprintln(cli.options.Stdout, "  agents:")
		for _, agent := range status.Facts.Agents {
			cli.printAgentStatus(status.Context, agent, "")
		}
	}
	if len(status.Facts.Shared) == 0 {
		fmt.Fprintln(cli.options.Stdout, "  shared   none")
	} else {
		fmt.Fprintln(cli.options.Stdout, "  shared:")
		for _, shared := range status.Facts.Shared {
			detail := shared.Hint
			if shared.URL != "" {
				detail = cli.sharedDashboardDetail(status.Context, shared, "")
			}
			cli.printSharedStatus(shared, detail)
		}
	}
	if !recordedAt.IsZero() {
		fmt.Fprintf(cli.options.Stdout, "  checks   readiness as of %s  (recheck: %s status --refresh)\n",
			yardStateTime(recordedAt, cli.yardStateNow()), cli.yardHint(status.Context))
	}
	switch status.Facts.Security {
	case "live":
		fmt.Fprintln(cli.options.Stdout, "  security ok (live)")
	case "static-only":
		fmt.Fprintln(cli.options.Stdout, "  security static-only")
	default:
		fmt.Fprintf(cli.options.Stdout, "  security FAIL  (inspect: %s security)\n", cli.yardHint(status.Context))
	}
	fmt.Fprintf(cli.options.Stdout, "  space    %s\n", status.Facts.Space)
	cli.printEgressDrift(ctx, loaded, "  ", &egress)
	printIgnoredAssignments(cli.options.Stdout, "  ", "", loaded)
	cli.printCredentialRotationHint(ctx, loaded, "  ")
	readiness := cli.releaseReadiness(ctx)
	if gate, ok := cli.statusYardGate(ctx, readiness); ok {
		fmt.Fprintln(cli.options.Stdout, "  "+gate.releaseLine())
		cli.printYardAttention(gate, loaded.Context.YardName)
		cli.printNetworkManagerRebootReminder()
		return 0
	}
	cli.printReleaseReadiness(readiness, "")
	cli.printNetworkManagerRebootReminder()
	return 0
}

// A migrated NetworkManager guard waits for one host reboot; remind until the boot ID changes.
func (cli *CLI) printNetworkManagerRebootReminder() {
	if !hostruntime.LocalNetworkManagerGuardRelevant() {
		return
	}
	switch hostruntime.LocalNetworkManagerGuardState() {
	case "loaded-reboot", "unread-migration":
		fmt.Fprintf(cli.options.Stdout, "Reminder: %s\n", hostruntime.NetworkManagerRebootReminder)
	case "unread-init":
		fmt.Fprintf(cli.options.Stdout, "Reminder: %s\n", hostruntime.NetworkManagerUnreadReminder)
	case "unbound":
		fmt.Fprintf(cli.options.Stdout, "Reminder: %s\n", hostruntime.NetworkManagerUnboundReminder)
	}
}

func integrationTunnelArguments(
	yard domain.Context, agent domain.AgentStatus, ownerEndpoint string,
) []string {
	if parsed, err := url.Parse(agent.URL); err == nil && parsed.Hostname() != "" &&
		parsed.Hostname() != "localhost" && !net.ParseIP(parsed.Hostname()).IsLoopback() {
		return nil
	}
	port := strconv.Itoa(agent.DashboardPort)
	options := []string{"-o", "ExitOnForwardFailure=yes"}
	if yard.YardKind == domain.YardVM && ownerEndpoint != "" && yard.SSHHost != "" {
		nested := shellquote.Command(append(
			[]string{"ssh", "-N"},
			append(options, "-L", port+":127.0.0.1:"+strconv.Itoa(agent.DashboardGuestPort), yard.SSHHost)...,
		))
		outer := append([]string{"ssh", "-T"}, options...)
		outer = append(outer, "-L", port+":127.0.0.1:"+port, ownerEndpoint, nested)
		return outer
	}
	if yard.YardKind == domain.YardVM && yard.SSHHost != "" {
		return append([]string{"ssh", "-N"}, append(options,
			"-L", port+":127.0.0.1:"+strconv.Itoa(agent.DashboardGuestPort), yard.SSHHost)...)
	}
	if agent.URL != "" && ownerEndpoint != "" {
		arguments := append([]string{"ssh", "-N"}, options...)
		return append(arguments, "-L", port+":127.0.0.1:"+port, ownerEndpoint)
	}
	return nil
}

func (cli *CLI) printAgentStatus(
	yard domain.Context, agent domain.AgentStatus, ownerEndpoint string,
) {
	// The closed v1 owner response carries the owner port and URL. Rendering
	// metadata comes from this operation's shipped declaration, including when
	// the response was produced by an older owner.
	for _, definition := range cli.catalog.Integrations() {
		if definition.Name != agent.Name || definition.Dashboard == nil {
			continue
		}
		if agent.DashboardGuestPort == 0 {
			agent.DashboardGuestPort = definition.Dashboard.GuestPort
		}
		if agent.DashboardScheme == "" {
			agent.DashboardScheme = definition.Dashboard.Scheme
		}
		if agent.DashboardPath == "" {
			agent.DashboardPath = definition.Dashboard.Path
		}
		break
	}
	detail := agent.Hint
	if agent.State == "up" && agent.DashboardPort != 0 && agent.DashboardGuestPort != 0 {
		port := strconv.Itoa(agent.DashboardPort)
		openURL := agent.DashboardScheme + "://127.0.0.1:" + port + agent.DashboardPath
		if parsed, err := url.Parse(agent.URL); err == nil && parsed.Hostname() != "" && (parsed.Scheme == "http" || parsed.Scheme == "https") {
			parsed.Host = net.JoinHostPort("127.0.0.1", port)
			openURL = parsed.String()
		}
		if arguments := integrationTunnelArguments(yard, agent, ownerEndpoint); len(arguments) != 0 {
			detail = "open " + openURL + " after: " + shellquote.Command(arguments)
		} else if agent.URL != "" {
			detail = agent.URL
		}
	} else if agent.URL != "" {
		detail = agent.URL
	}
	if detail == "" {
		fmt.Fprintf(cli.options.Stdout, "    %-16s %s\n", agent.Name, agent.State)
		return
	}
	fmt.Fprintf(cli.options.Stdout, "    %-16s %-7s (%s)\n", agent.Name, agent.State, detail)
}

func remoteDashboardDetail(rawURL, ownerEndpoint string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || parsed.Port() == "" {
		return rawURL
	}
	host := parsed.Hostname()
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return rawURL
	}
	local := *parsed
	local.Host = net.JoinHostPort("127.0.0.1", parsed.Port())
	arguments := []string{
		"ssh", "-N", "-o", "ExitOnForwardFailure=yes",
		"-L", parsed.Port() + ":" + net.JoinHostPort(host, parsed.Port()), ownerEndpoint,
	}
	return "open " + local.String() + " after: " + shellquote.Command(arguments)
}

func (cli *CLI) printRemoteStatusFacts(status domain.YardStatus, ownerEndpoint string) {
	profiles := "all"
	if len(status.Facts.Profiles) != 0 {
		profiles = strings.Join(status.Facts.Profiles, " ")
	}
	fmt.Fprintf(cli.options.Stdout, "  profiles %s\n", profiles)
	if len(status.Facts.Agents) == 0 {
		fmt.Fprintln(cli.options.Stdout, "  agents   none")
	} else {
		fmt.Fprintln(cli.options.Stdout, "  agents:")
		for _, agent := range status.Facts.Agents {
			cli.printAgentStatus(status.Context, agent, ownerEndpoint)
		}
	}
	if len(status.Facts.Shared) == 0 {
		fmt.Fprintln(cli.options.Stdout, "  shared   none")
		return
	}
	fmt.Fprintln(cli.options.Stdout, "  shared:")
	for _, shared := range status.Facts.Shared {
		detail := shared.Hint
		if shared.URL != "" {
			detail = cli.sharedDashboardDetail(status.Context, shared, ownerEndpoint)
		}
		cli.printSharedStatus(shared, detail)
	}
}

// printSharedStatus renders one shared resource line, with its published
// owner ingress endpoint before the detail when the resource has one.
func (cli *CLI) printSharedStatus(shared domain.SharedResourceStatus, detail string) {
	state := shared.State
	if shared.Endpoint != "" {
		state = fmt.Sprintf("%-5s %s", state, shared.Endpoint)
	}
	if detail == "" {
		fmt.Fprintf(cli.options.Stdout, "    %-9s %-16s %s\n", shared.Profile, shared.Name, state)
		return
	}
	fmt.Fprintf(cli.options.Stdout, "    %-9s %-16s %-5s (%s)\n", shared.Profile, shared.Name, state, detail)
}

type ownerInfo = domain.RemoteInfo

func (cli *CLI) runOwnerInfo(ctx context.Context, loaded config.Loaded) int {
	yard := loaded.Context
	info := ownerInfo{
		YardName: yard.YardName, AccessKind: string(domain.AccessLocal), Version: Version,
		YardInstanceName: yard.YardInstanceName, IncusProject: yard.IncusProject, State: "UNKNOWN",
		SSHHost: yard.SSHHost, SSHPort: yard.SSHPort, DevUser: yard.DevUser,
	}
	incusPort, _ := cli.statusPorts()
	if _, err := incusPort.Server(ctx); err == nil {
		info.State = "STOPPED"
		if instance, instanceErr := incusPort.Instance(ctx, yard.IncusProject, yard.YardInstanceName); instanceErr == nil {
			if state := strings.ToUpper(strings.TrimSpace(instance.Status)); state != "" {
				info.State = state
			}
		}
	}
	if info.State == "RUNNING" {
		observation, err := cli.projectObserver().Observe(ctx, yard, nil, true)
		if err == nil && observation.Reached {
			ids := make(map[string]struct{}, len(observation.Live))
			for _, record := range observation.Live {
				ids[record.ProjectID] = struct{}{}
			}
			count := len(ids)
			info.Projects = &count
		}
	}
	if err := json.NewEncoder(cli.options.Stdout).Encode(info); err != nil {
		cli.errorf("write owner info: %v", err)
		return 1
	}
	return 0
}

func (cli *CLI) runYards(ctx context.Context, loaded config.Loaded, arguments []string) int {
	verbose, jsonOutput := false, false
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "-v", "--verbose":
			verbose = true
		case "--json":
			jsonOutput = true
		case "-h", "--help":
			fmt.Fprintf(cli.options.Stdout, "Usage: %s yards [--verbose | --json]\n", cli.options.Program)
			return 0
		default:
			cli.errorf("yards accepts only --verbose or --json")
			return 2
		}
	}
	if verbose && jsonOutput {
		cli.errorf("yards --verbose and --json are mutually exclusive")
		return 2
	}
	results := cli.allOwnerInventoriesForQueries(ctx, loaded, false)
	type yardOutput struct {
		Role                 string                   `json:"role,omitempty"`
		Service              string                   `json:"service,omitempty"`
		Pool                 string                   `json:"pool,omitempty"`
		YardRef              domain.YardRef           `json:"yardRef"`
		AccessKind           domain.AccessKind        `json:"accessKind"`
		YardKind             domain.YardKind          `json:"yardKind"`
		YardInstanceName     string                   `json:"yardInstanceName"`
		State                string                   `json:"state"`
		StartState           domain.StartState        `json:"startState,omitempty"`
		WaitingForAddresses  []string                 `json:"waitingForAddresses,omitempty"`
		DeferredPublications []string                 `json:"deferredPublications,omitempty"`
		Projects             int                      `json:"projects"`
		YardImageRef         domain.YardImageRef      `json:"yardImageRef,omitempty"`
		ResolvedYardImage    domain.ResolvedYardImage `json:"resolvedYardImage,omitempty"`
		OwnerEndpoint        string                   `json:"ownerEndpoint,omitempty"`
	}
	var rows []yardOutput
	code := 0
	localHostID := ""
	if len(results) != 0 {
		localHostID = results[0].inventory.HostID
	}
	endpoints := make(map[string]string)
	connections, connectionErr := (ownerinventory.Connections{
		Root: loaded.Context.Paths.DataHome + "/owner-inventory",
	}).ListReadOnly()
	if connectionErr == nil {
		for _, connection := range connections {
			endpoints[connection.HostID] = connection.Destination
		}
	}
	for _, result := range results {
		if result.err != nil {
			code = 1
			owner := result.inventory.HostID
			if owner == "" {
				owner = "unknown owner"
			}
			marker := "unavailable"
			if result.stale {
				marker = "stale, age " + ageHuman(time.Since(result.fetchedAt))
			}
			fmt.Fprintf(cli.options.Stderr, "Warning: %s inventory is %s: %v\n",
				owner, marker, result.err)
		}
		for _, yard := range result.inventory.Yards {
			accessKind := domain.AccessRemote
			if result.inventory.HostID == localHostID {
				accessKind = domain.AccessLocal
			}
			stateValue := yard.State
			if stateValue == "" {
				stateValue = "?"
			}
			rows = append(rows, yardOutput{Role: yard.Role, Service: yard.Service, Pool: yard.Pool,
				YardRef:    domain.YardRef{HostID: result.inventory.HostID, YardName: yard.Name},
				AccessKind: accessKind, YardKind: domain.YardKind(yard.Kind),
				YardInstanceName: yard.Instance, State: stateValue, Projects: len(yard.Projects),
				StartState: yard.StartState, WaitingForAddresses: yard.WaitingForAddresses,
				DeferredPublications: yard.DeferredPublications,
				YardImageRef:         yard.YardImageRef, ResolvedYardImage: yard.ResolvedYardImage,
				OwnerEndpoint: endpoints[result.inventory.HostID],
			})
		}
	}
	if jsonOutput {
		if err := json.NewEncoder(cli.options.Stdout).Encode(rows); err != nil {
			cli.errorf("write yards JSON: %v", err)
			return 1
		}
		return code
	}
	if verbose {
		fmt.Fprintf(cli.options.Stdout, "%-24s %-6s %-9s %-16s %-19s %-8s %-24s %-24s %s\n",
			"NAME", "ACCESS", "KIND", "INSTANCE", "STATE", "PROJECTS", "DESIRED IMAGE", "RESOLVED IMAGE", "OWNER ENDPOINT / ROLE")
		for _, row := range rows {
			fmt.Fprintf(cli.options.Stdout, "%-24s %-6s %-9s %-16s %-19s %-8d %-24s %-24s %s\n",
				row.YardRef.String(), row.AccessKind, row.YardKind, row.YardInstanceName, displayYardState(row.State, row.StartState),
				row.Projects, row.YardImageRef, row.ResolvedYardImage, strings.TrimSpace(row.OwnerEndpoint+" "+row.Role))
		}
		return code
	}
	fmt.Fprintf(cli.options.Stdout, "%-24s %-6s %-9s %-16s %-19s %s\n",
		"NAME", "ACCESS", "KIND", "INSTANCE", "STATE", "PROJECTS / ROLE")
	for _, row := range rows {
		fmt.Fprintf(cli.options.Stdout, "%-24s %-6s %-9s %-16s %-19s %d %s\n",
			row.YardRef.String(), row.AccessKind, row.YardKind, row.YardInstanceName, displayYardState(row.State, row.StartState), row.Projects, row.Role)
	}
	return code
}

func (cli *CLI) runAuthorize(ctx context.Context, loaded config.Loaded, arguments []string) int {
	if len(arguments) != 0 {
		cli.errorf("_authorize takes no arguments")
		return 2
	}
	scanner := bufio.NewScanner(cli.options.Stdin)
	publicKey := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			publicKey = line
			break
		}
	}
	if err := scanner.Err(); err != nil {
		cli.errorf("_authorize: read public key: %v", err)
		return 1
	}
	if _, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(publicKey)); err != nil || len(bytes.TrimSpace(rest)) != 0 {
		cli.errorf("_authorize: stdin does not contain a supported SSH public key")
		return 2
	}
	yard := loaded.Context
	incusPort, executor := cli.statusPorts()
	instance, err := incusPort.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		cli.errorf("_authorize: instance %q is unavailable: %v", yard.YardInstanceName, err)
		return 1
	}
	if !strings.EqualFold(instance.Status, "running") {
		cli.errorf("_authorize: yard %q is not running", yard.YardInstanceName)
		return 1
	}
	result, err := executor.Exec(ctx, yard.IncusProject, yard.YardInstanceName, ports.InstanceExecRequest{
		Command: []string{"sh", "-eu", "-c", `
home="$(getent passwd "$DEV_USER" | cut -d: -f6)"
[ -n "$home" ]
install -d -m 700 -o "$DEV_USER" -g "$DEV_USER" "$home/.ssh"
ak="$home/.ssh/authorized_keys"
touch "$ak"
if grep -qxF "$PUBKEY" "$ak"; then printf already; else printf '%s\n' "$PUBKEY" >> "$ak"; printf added; fi
chmod 600 "$ak"
chown "$DEV_USER:$DEV_USER" "$ak"`},
		Environment: map[string]string{"PUBKEY": publicKey, "DEV_USER": yard.DevUser},
	})
	if err != nil || result.ExitCode != 0 {
		cli.errorf("_authorize: could not update authorized_keys")
		return 1
	}
	action := strings.TrimSpace(string(result.Stdout))
	if action != "added" && action != "already" {
		cli.errorf("_authorize: unexpected guest result")
		return 1
	}
	message := "authorized"
	if action == "already" {
		message = "already authorized"
	}
	fmt.Fprintf(cli.options.Stderr, "  [ ok ] controller key %s for %s in %s\n",
		message, yard.DevUser, yard.YardInstanceName)
	return 0
}

func (cli *CLI) runLogs(ctx context.Context, loaded config.Loaded, arguments []string) int {
	journalArguments, help, err := parseLogArguments(arguments)
	if err != nil {
		cli.errorf("logs: %v", err)
		return 2
	}
	if help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s logs [-f] [-n LINES] [UNIT]\n", cli.options.Program)
		return 0
	}
	yard := loaded.Context
	incusPort, _ := cli.statusPorts()
	instance, err := incusPort.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		cli.errorf("logs: instance %q is unavailable: %v", yard.YardInstanceName, err)
		return 1
	}
	if !strings.EqualFold(instance.Status, "running") {
		cli.errorf("logs: yard is not running")
		return 1
	}
	commandArguments := []string{"exec", yard.YardInstanceName, "--project", yard.IncusProject, "--"}
	commandArguments = append(commandArguments, journalArguments...)
	return cli.runExternal(ctx, "incus", commandArguments)
}

func parseLogArguments(arguments []string) ([]string, bool, error) {
	follow := false
	lines := 200
	unit := ""
	for index := 0; index < len(arguments); index++ {
		switch argument := arguments[index]; argument {
		case "-f":
			follow = true
		case "-n":
			index++
			if index >= len(arguments) {
				return nil, false, errors.New("-n needs a positive number")
			}
			value, err := strconv.Atoi(arguments[index])
			if err != nil || value < 1 {
				return nil, false, errors.New("-n needs a positive number")
			}
			lines = value
		case "-y", "--yes":
		case "-h", "--help":
			return nil, true, nil
		default:
			if strings.HasPrefix(argument, "-") {
				return nil, false, fmt.Errorf("unknown option %q", argument)
			}
			if unit != "" {
				return nil, false, errors.New("logs accepts at most one unit")
			}
			unit = argument
		}
	}
	result := []string{"journalctl", "-n", strconv.Itoa(lines)}
	if unit != "" {
		result = append(result, "-u", unit)
	}
	if follow {
		result = append(result, "-f")
	} else {
		result = append(result, "--no-pager")
	}
	return result, false, nil
}

func (cli *CLI) runUsage(ctx context.Context, loaded config.Loaded, arguments []string) int {
	filtered, help := parseUsageArguments(arguments)
	if help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s usage [CCUSAGE ARG...]\n", cli.options.Program)
		return 0
	}
	yard := loaded.Context
	if !cli.incusCLIYardRunning(ctx, yard) {
		cli.errorf("usage: yard is not running")
		return 1
	}
	probe := exec.CommandContext(ctx, "incus", "exec", yard.YardInstanceName, "--project", yard.IncusProject,
		"--", "sh", "-eu", "-c", "[ -f /usr/local/bin/ccusage ] && [ ! -L /usr/local/bin/ccusage ] && [ -x /usr/local/bin/ccusage ]")
	probe.Env = environmentList(cli.env, nil)
	if err := probe.Run(); err != nil {
		hint := cli.env["SUBYARD_USAGE_REPAIR_HINT"]
		if hint == "" {
			hint = cli.yardHint(yard) + " init"
		}
		cli.errorf("usage: /usr/local/bin/ccusage is missing or not executable; repair with: %s", hint)
		return 1
	}
	return cli.runExternal(ctx, "incus", usageExecArguments(yard, filtered))
}

func parseUsageArguments(arguments []string) ([]string, bool) {
	filtered := make([]string, 0, len(arguments))
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "-h", "--help":
			return nil, true
		default:
			filtered = append(filtered, argument)
		}
	}
	return filtered, false
}

func usageExecArguments(yard domain.Context, arguments []string) []string {
	home := "/home/" + yard.DevUser
	result := []string{
		"exec", yard.YardInstanceName, "--project", yard.IncusProject,
		"--user", strconv.Itoa(yard.DevUID), "--group", strconv.Itoa(yard.DevUID),
		"--cwd", home, "--env", "HOME=" + home, "--env", "USER=" + yard.DevUser,
		"--", "/usr/local/bin/ccusage",
	}
	return append(result, arguments...)
}

func (cli *CLI) runShell(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
	project *projectExecution,
) int {
	root, selector, guestCommand, help, err := parseShellArguments(arguments)
	if err != nil {
		cli.errorf("shell: %v", err)
		return 2
	}
	if help {
		fmt.Fprintf(cli.options.Stdout,
			"Usage: %s shell [--root] [PROJECT] [-- COMMAND...]\n", cli.options.Program)
		return 0
	}
	yard := loaded.Context
	home := "/home/" + yard.DevUser
	cwd := home
	if selector != "" {
		if project == nil || project.Record.YardPath == "" {
			cli.errorf("shell: project %q has no yard path", selector)
			return 1
		}
		cwd = project.Record.YardPath
	}
	if !cli.incusCLIYardRunning(ctx, yard) {
		cli.errorf("shell: yard is not running - start it: %s start", cli.yardHint(yard))
		return 1
	}
	return cli.runExternal(ctx, "incus", shellExecArguments(yard, root, cwd, guestCommand))
}

func shellExecArguments(yard domain.Context, root bool, cwd string, guestCommand []string) []string {
	userArguments := []string{
		"--user", "0", "--group", "0",
		"--env", "HOME=/home/" + yard.DevUser,
		"--env", "SSH_AUTH_SOCK=/home/" + yard.DevUser + "/.ssh/subyard-agent.sock",
	}
	if root {
		userArguments = []string{"--user", "0", "--group", "0", "--env", "HOME=/root"}
	}
	result := []string{"exec", yard.YardInstanceName, "--project", yard.IncusProject}
	result = append(result, userArguments...)
	result = append(result, "--cwd", cwd)
	if len(guestCommand) == 0 {
		if root {
			return append(result, "-t", "--", "bash", "-l")
		}
		return append(result, "-t", "--", "/usr/sbin/runuser", "-u", yard.DevUser, "--", "bash", "-l")
	}
	result = append(result, "--")
	if !root {
		// The developer's commands, such as self-updating coding agents, come first, as in a login shell.
		result = append(result, "/usr/sbin/runuser", "-u", yard.DevUser, "--", "/bin/sh", "-c", devCommandPath, "sh")
	}
	return append(result, guestCommand...)
}

const devCommandPath = `PATH="$HOME/.local/bin:$PATH"; export PATH; exec "$@"`

func (cli *CLI) incusCLIYardRunning(ctx context.Context, yard domain.Context) bool {
	// `incus list NAME` also lists every instance whose name starts with NAME.
	command := exec.CommandContext(ctx, "incus", "list", yard.YardInstanceName,
		"--project", yard.IncusProject, "-f", "csv", "-c", "ns")
	command.Env = environmentList(cli.env, nil)
	rows, err := command.Output()
	return err == nil && strings.EqualFold(incusCSVInstanceColumns(string(rows), yard.YardInstanceName), "running")
}

// incusCSVInstanceColumns returns the remaining CSV columns of exactly the named
// instance from `incus list -c n...` output, or "" when it is absent.
func incusCSVInstanceColumns(rows, instance string) string {
	for _, row := range strings.Split(rows, "\n") {
		if columns, ok := strings.CutPrefix(strings.TrimSpace(row), instance+","); ok {
			return columns
		}
	}
	return ""
}

func parseShellArguments(arguments []string) (root bool, selector string, command []string, help bool, err error) {
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "-y", "--yes":
		case "-h", "--help":
			return false, "", nil, true, nil
		case "--root":
			root = true
		case "--":
			return root, selector, append([]string(nil), arguments[index+1:]...), false, nil
		default:
			if strings.HasPrefix(argument, "-") {
				return false, "", nil, false, fmt.Errorf("unknown option %q", argument)
			}
			if selector != "" {
				return false, "", nil, false,
					errors.New("only one project may be selected; put commands after '--'")
			}
			selector = argument
		}
	}
	return root, selector, nil, false, nil
}

func (cli *CLI) yardHint(yard domain.Context) string {
	if yard.YardName == "default" {
		return cli.options.Program
	}
	return fmt.Sprintf("%s -Y %s", cli.options.Program, yard.YardName)
}

func ageHuman(age time.Duration) string {
	seconds := int64(age.Seconds())
	if seconds < 0 {
		seconds = 0
	}
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%dh", seconds/3600)
	default:
		return fmt.Sprintf("%dd", seconds/86400)
	}
}

func (cli *CLI) yardSelectionExplicit(loaded config.Loaded, explicit bool) bool {
	return explicit || cli.env["SUBYARD_YARD_EXPLICIT"] != "" ||
		loaded.Context.YardName != "default"
}

func (cli *CLI) runProjectList(
	ctx context.Context,
	loaded config.Loaded,
	explicit bool,
	arguments []string,
) int {
	live := false
	completion := ""
	for _, argument := range arguments {
		switch argument {
		case "--live":
			live = true
		case "--complete-yards":
			completion = "yards"
		case "--complete-projects":
			completion = "projects"
		case "-h", "--help":
			fmt.Fprintf(cli.options.Stdout, "Usage: %s list [--live | --complete-yards | --complete-projects | --complete-profiles]\n", cli.options.Program)
			return 0
		case "--yes":
		default:
			cli.errorf("unknown option %q", argument)
			return 2
		}
	}
	var results []ownerInventoryResult
	if completion != "" {
		results = cli.allOwnerInventoriesReadOnly(ctx, loaded, live)
	} else {
		results = cli.allOwnerInventoriesForQueries(ctx, loaded, live)
	}
	if completion != "" {
		printOwnerCompletions(cli.options.Stdout, results, completion)
		return 0
	}
	selector := cli.env["SUBYARD_INVENTORY_SELECTOR"]
	explicit = cli.yardSelectionExplicit(loaded, explicit)
	if selector == "" && explicit {
		selector = loaded.Context.YardName
		if loaded.Context.AccessKind == domain.AccessRemote && loaded.Context.OwnerYardName != "" {
			selector = loaded.Context.OwnerYardName
		}
	}
	selected, _, err := selectOwnerYards(results, selector)
	if err != nil {
		cli.errorf("list projects: %v", err)
		return 1
	}
	type row struct {
		owner, yard string
		project     domain.OwnerProject
	}
	var rows []row
	fatal := false
	for _, result := range selected {
		if result.err != nil {
			if result.inventory.HostID == "" || errors.Is(result.err, ownerinventory.ErrIntegrity) {
				fatal = true
			}
			owner := result.inventory.HostID
			if owner == "" {
				owner = "unknown owner"
			}
			if result.stale {
				fmt.Fprintf(cli.options.Stderr,
					"Warning: %s inventory is stale (age %s): %v\n",
					owner, ageHuman(time.Since(result.fetchedAt)), result.err)
			} else {
				fmt.Fprintf(cli.options.Stderr, "Warning: %s inventory is unavailable: %v\n",
					owner, result.err)
			}
		}
		for _, yard := range result.inventory.Yards {
			for _, project := range yard.Projects {
				rows = append(rows, row{
					owner: result.inventory.HostID, yard: yard.Name, project: project,
				})
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].owner != rows[j].owner {
			return rows[i].owner < rows[j].owner
		}
		if rows[i].yard != rows[j].yard {
			return rows[i].yard < rows[j].yard
		}
		if rows[i].project.Name != rows[j].project.Name {
			return rows[i].project.Name < rows[j].project.Name
		}
		return rows[i].project.ProjectID < rows[j].project.ProjectID
	})
	if len(rows) == 0 {
		fmt.Fprintln(cli.options.Stdout, "No projects in the selected owner inventory.")
		if fatal {
			return 1
		}
		return 0
	}
	fmt.Fprintf(cli.options.Stdout, "%-24s %-6s %-10s %-20s %s\n",
		"NAME", "MODE", "TARGET", "OWNER", "YARD")
	for _, row := range rows {
		target := row.project.Target
		if target == "" {
			target = "yard"
		}
		printProjectListRow(cli.options.Stdout,
			row.project.Name, row.project.Mode, target, row.owner, row.yard)
	}
	if fatal {
		return 1
	}
	return 0
}

func (cli *CLI) loadInventoryContext(name string, loaded config.Loaded) (domain.Context, error) {
	contextLoaded, err := cli.loadInventoryLoaded(name, loaded)
	return contextLoaded.Context, err
}

func (cli *CLI) loadInventoryLoaded(name string, loaded config.Loaded) (config.Loaded, error) {
	environment := make(map[string]string, len(cli.baseEnv))
	for key, value := range cli.baseEnv {
		environment[key] = value
	}
	for _, key := range []string{
		"SUBYARD_YARD", "YARD_NAME", "ACCESS_KIND", "OWNER_ENDPOINT", "OWNER_YARD_NAME",
	} {
		delete(environment, key)
	}
	return config.Load(config.LoadOptions{Resources: cli.operationResourceRegistry,
		Catalog: &cli.catalog, RepositoryRoot: cli.options.RepositoryRoot,
		OperatorHome: loaded.Context.Paths.OperatorHome,
		YardName:     name,
		Environment:  environment,
	})
}

func (cli *CLI) runProjectState(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
	ownerEndpoint bool,
) int {
	if ownerEndpoint && len(arguments) > 0 && arguments[0] == "check-role" {
		if len(arguments) != 1 {
			cli.errorf("internal: _project-state check-role takes no arguments")
			return 2
		}
		if err := requireProjectRole(loaded); err != nil {
			cli.errorf("project state: %v", err)
			return 1
		}
		return 0
	}
	if loaded.Environment["ALLOWS_PROJECTS"] == "false" && projectStateRequiresProjects(arguments, ownerEndpoint) {
		cli.errorf("project state: selected yard role does not accept work projects")
		return 1
	}
	yard := loaded.Context
	var store *state.FileStore
	var err error
	if ownerEndpoint && len(arguments) > 0 && arguments[0] == "preview" {
		store, err = state.NewFileStore(yard.Paths.StateDir)
	} else {
		release, admissionErr := cli.admitOwnerWrite(ctx, loaded)
		if admissionErr != nil {
			cli.errorf("project state: %v", admissionErr)
			return 1
		}
		defer release()
		store, err = openProjectStore(ctx, yard.Paths.StateDir)
	}
	if err != nil {
		cli.errorf("open project state: %v", err)
		return 1
	}
	service := state.Service{Store: store}
	if ownerEndpoint {
		return cli.runOwnerProjectState(ctx, service, yard, arguments)
	}
	if len(arguments) == 0 {
		cli.errorf("internal: _state needs an action")
		return 2
	}
	action := arguments[0]
	arguments = arguments[1:]
	fail := func(err error) int {
		cli.errorf("project state %s: %v", action, err)
		return 1
	}
	switch action {
	case "validate":
		if len(arguments) != 0 {
			return fail(errors.New("validate takes no arguments"))
		}
		if err := service.Validate(ctx); err != nil {
			return fail(err)
		}
	case "ids":
		if len(arguments) != 0 {
			return fail(errors.New("ids takes no arguments"))
		}
		records, err := store.List(ctx)
		if err != nil {
			return fail(err)
		}
		for _, record := range records {
			fmt.Fprintln(cli.options.Stdout, record.ProjectID)
		}
	case "validate-file":
		if len(arguments) != 2 {
			return fail(errors.New("validate-file needs path and expected ID"))
		}
		if err := store.ValidateFile(arguments[0], arguments[1]); err != nil {
			return fail(err)
		}
	case "project-id":
		if len(arguments) != 1 {
			return fail(errors.New("project-id needs a path"))
		}
		path := arguments[0]
		if !filepath.IsAbs(path) && cli.options.WorkingDir != "" {
			path = filepath.Join(cli.options.WorkingDir, path)
		}
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return fail(err)
		}
		realPath, err = filepath.Abs(realPath)
		if err != nil {
			return fail(err)
		}
		records, err := store.List(ctx)
		if err != nil {
			return fail(err)
		}
		matches := recordsBySource(records, realPath)
		if len(matches) != 1 {
			if len(matches) == 0 {
				return fail(fmt.Errorf("project path %q is not registered", arguments[0]))
			}
			return fail(fmt.Errorf("%w: project path %q has %d records",
				state.ErrAmbiguous, arguments[0], len(matches)))
		}
		fmt.Fprintln(cli.options.Stdout, matches[0].ProjectID)
	case "yard-path":
		if len(arguments) != 1 || !domain.SafeID(arguments[0]) {
			return fail(errors.New("yard-path needs a valid project ID"))
		}
		fmt.Fprintln(cli.options.Stdout, state.YardPath(arguments[0]))
	case "device":
		if len(arguments) != 1 || !domain.SafeID(arguments[0]) {
			return fail(errors.New("device needs a valid project ID"))
		}
		record, err := store.Get(ctx, arguments[0])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, state.WorkspaceDeviceFor(record))
	case "valid":
		if len(arguments) != 2 || !validStateValue(arguments[0], arguments[1]) {
			return 1
		}
	case "resolve-local", "resolve-local-soft":
		if len(arguments) != 1 {
			return fail(errors.New("resolve-local needs a selector"))
		}
		match, err := cli.resolveLocalProject(ctx, yard, store, arguments[0])
		if err != nil {
			if action == "resolve-local-soft" {
				return 1
			}
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, match.Record.ProjectID)
	case "resolve-global":
		if len(arguments) != 1 {
			return fail(errors.New("resolve-global needs a selector"))
		}
		match, err := cli.resolveGlobalProject(ctx, yard, arguments[0])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(cli.options.Stdout, "%s\t%s\n", match.Yard, match.Record.ProjectID)
	case "route-sync":
		if len(arguments) != 2 {
			return fail(errors.New("route-sync needs a canonical source and target yard"))
		}
		target, err := cli.routeProjectSource(ctx, yard, arguments[0], arguments[1])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, target)
	case "exists":
		if len(arguments) != 1 {
			return 2
		}
		if _, err := store.Get(ctx, arguments[0]); err != nil {
			if errors.Is(err, state.ErrNotFound) {
				return 1
			}
			return fail(err)
		}
	case "get":
		if len(arguments) != 2 {
			return fail(errors.New("get needs ID and field"))
		}
		record, err := store.Get(ctx, arguments[0])
		if err != nil {
			return fail(err)
		}
		value, err := state.Field(record, arguments[1])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, value)
	case "remove":
		if len(arguments) != 1 {
			return fail(errors.New("remove needs ID"))
		}
		if err := store.Delete(ctx, arguments[0]); err != nil {
			return fail(err)
		}
	case "write":
		if len(arguments) != 6 {
			return fail(errors.New("write needs ID, name, host path, yard path, mode and SSH host"))
		}
		if err := service.Write(ctx, arguments[0], arguments[1], arguments[2], arguments[3],
			domain.ProjectMode(arguments[4]), arguments[5], time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fail(err)
		}
	case "set":
		if len(arguments) != 3 {
			return fail(errors.New("set needs ID, field and value"))
		}
		if err := service.Set(ctx, arguments[0], arguments[1], arguments[2]); err != nil {
			return fail(err)
		}
	case "upsert-yard":
		if len(arguments) != 5 {
			return fail(errors.New("upsert-yard needs ID, name, mode, target and SSH host"))
		}
		if err := service.UpsertYard(ctx, arguments[0], arguments[1], domain.ProjectMode(arguments[2]),
			arguments[3], arguments[4]); err != nil {
			return fail(err)
		}
	default:
		return fail(fmt.Errorf("unknown action %q", action))
	}
	return 0
}

func projectStateRequiresProjects(arguments []string, ownerEndpoint bool) bool {
	if len(arguments) == 0 {
		return false
	}
	if ownerEndpoint {
		switch arguments[0] {
		case "preview", "reserve", "upsert":
			return true
		}
		return false
	}
	switch arguments[0] {
	case "write", "set", "upsert-yard":
		return true
	default:
		return false
	}
}

func (cli *CLI) runMigration(ctx context.Context, yard string, arguments []string) int {
	if len(arguments) != 0 && (arguments[0] == "normalize-yard-config" || arguments[0] == "overlay-manifest") {
		cli.errorf("state migration %s: %s", arguments[0], releaseruntime.LegacyReinstallGuidance)
		return 2
	}

	if len(arguments) != 1 ||
		(arguments[0] != "paths" && arguments[0] != "check" &&
			arguments[0] != "apply" && arguments[0] != "finalize" &&
			arguments[0] != "rollback" && arguments[0] != "cleanup") {
		cli.errorf("internal: invalid _migrate action")
		return 2
	}
	switch arguments[0] {
	case "apply", "finalize", "rollback", "cleanup":
		cli.errorf("state migration %s: %s", arguments[0], releaseruntime.LegacyReinstallGuidance)
		return 2
	}
	repositoryRoot := cli.options.RepositoryRoot
	migrationEnvironment := cli.freshMigrationEnvironment(
		cli.baseEnv,
		repositoryRoot,
	)
	operatorHome := migrationEnvironment["SUBYARD_OPERATOR_HOME"]
	if operatorHome == "" {
		operatorHome = migrationEnvironment["HOME"]
	}
	loaded, err := config.Load(config.LoadOptions{
		RepositoryRoot: repositoryRoot,
		OperatorHome:   operatorHome,
		YardName:       yard,
		Environment:    migrationEnvironment,
	})
	if err != nil {
		cli.errorf("state migration context: %v", err)
		return 1
	}
	environment := loaded.Environment
	operatorHome = environment["SUBYARD_OPERATOR_HOME"]
	if operatorHome == "" {
		operatorHome = environment["HOME"]
	}
	configHome := environment["SUBYARD_CONFIG_HOME"]
	if configHome == "" {
		configHome = filepath.Join(operatorHome, ".config", "subyard")
	}
	projectDirectories := make([]string, 0, 4)
	seenDirectory := make(map[string]struct{})
	addDirectory := func(directory string) {
		directory = filepath.Clean(directory)
		if _, exists := seenDirectory[directory]; exists {
			return
		}
		seenDirectory[directory] = struct{}{}
		projectDirectories = append(projectDirectories, directory)
	}
	addDirectory(filepath.Join(configHome, "projects"))
	if explicit := environment["SUBYARD_STATE_DIR"]; explicit != "" {
		addDirectory(explicit)
	}
	named, _ := filepath.Glob(filepath.Join(configHome, "yards", "*", "projects"))
	for _, directory := range named {
		addDirectory(directory)
	}
	if arguments[0] == "paths" {
		payload := struct {
			OperatorHome       string   `json:"operatorHome"`
			ConfigHome         string   `json:"configHome"`
			DataHome           string   `json:"dataHome"`
			ProjectDirectories []string `json:"projectDirectories"`
		}{
			OperatorHome: operatorHome, ConfigHome: configHome,
			DataHome: environment["SUBYARD_HOME"], ProjectDirectories: projectDirectories,
		}
		if err := json.NewEncoder(cli.options.Stdout).Encode(payload); err != nil {
			cli.errorf("state migration paths: %v", err)
			return 1
		}
		return 0
	}
	if !filepath.IsAbs(configHome) || filepath.Clean(configHome) == string(filepath.Separator) {
		cli.errorf("state migration %s: mutation gate config home must be an absolute non-root path", arguments[0])
		return 1
	}
	outcome := &releasetransition.Outcome{
		Status:  releasetransition.StatusReady,
		Code:    releasetransition.CodeReady,
		Target:  releasetransition.ReleaseID(Version),
		Message: "no unfinished v1 release transition was found",
	}
	if err := json.NewEncoder(cli.options.Stdout).Encode(outcome); err != nil {
		cli.errorf("state migration report: %v", err)
		return 1
	}
	return 0
}

// A release migration is evaluated by the target runtime. The updater that
// launches it may have exported a fully resolved context from the previous
// runtime, including the previous immutable config directory and settings that
// no longer exist. Keep process/bootstrap inputs, but make every migration
// child load the target runtime's shipped config and the operator's persisted
// configuration from scratch.
func (cli *CLI) freshMigrationEnvironment(
	inherited map[string]string,
	repositoryRoot string,
) map[string]string {
	environment := make(map[string]string, len(inherited)+1)
	for name, value := range inherited {
		if _, setting := cli.catalog.LookupSetting(name); setting || cli.catalog.IsLegacySetting(name) {
			continue
		}
		switch name {
		case "E2E_VM_TTL_MINUTES",
			"SUBYARD_CONFIG_DIR",
			serviceLiveWorkAssumeYes,
			"SUBYARD_CONFIG_LOADED",
			"SUBYARD_DISPATCH_ARG0",
			"SUBYARD_DISPATCH_COMMAND",
			"SUBYARD_DISPATCH_PATH",
			"SUBYARD_ENGINE_CONTEXT",
			"SUBYARD_ENGINE_CONTEXT_SCHEMA",
			"SUBYARD_ENGINE_CONTEXT_SOURCED",
			"SUBYARD_SUDO_PREAUTHORIZED",
			"SUBYARD_YARD":
			continue
		}
		environment[name] = value
	}
	environment["SUBYARD_REPOSITORY_ROOT"] = repositoryRoot
	return environment
}

func runtimeRootForRepository(repositoryRoot, fallback string) string {
	releases := filepath.Dir(filepath.Clean(repositoryRoot))
	if filepath.Base(releases) == "releases" {
		return filepath.Dir(releases)
	}
	return filepath.Clean(fallback)
}

func validStateValue(kind, value string) bool {
	switch kind {
	case "id":
		return domain.SafeID(value)
	case "mode":
		return value == string(domain.ProjectSync) || value == string(domain.ProjectGit) ||
			value == string(domain.ProjectBind)
	case "target":
		return value == "" || value == "yard" || domain.SafeName(value)
	case "name":
		return domain.SafeProjectName(value)
	default:
		return false
	}
}

func (cli *CLI) resolveLocalProject(
	ctx context.Context,
	yard domain.Context,
	store ports.ProjectStore,
	selector string,
) (state.Match, error) {
	if !isExplicitProjectPath(selector) {
		return (state.Resolver{
			Stores: map[string]ports.ProjectStore{yard.YardName: store},
		}).Resolve(ctx, selector)
	}
	path := cli.projectSelectorPath(selector)
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return state.Match{}, err
	}
	realPath, err = filepath.Abs(realPath)
	if err != nil {
		return state.Match{}, err
	}
	records, err := store.List(ctx)
	if err != nil {
		return state.Match{}, err
	}
	matches := recordsBySource(records, realPath)
	if len(matches) == 0 {
		return state.Match{}, fmt.Errorf("project path %q is not in yard %s", selector, yard.YardName)
	}
	if len(matches) > 1 {
		return state.Match{}, fmt.Errorf("%w: project path %q has %d records in yard %s",
			state.ErrAmbiguous, selector, len(matches), yard.YardName)
	}
	return state.Match{Yard: yard.YardName, Record: matches[0]}, nil
}

func (cli *CLI) projectStores(ctx context.Context, yard domain.Context) (map[string]ports.ProjectStore, error) {
	names, err := config.YardNames(yard.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	stores := make(map[string]ports.ProjectStore, len(names))
	loaded := config.Loaded{Context: yard}
	for _, name := range names {
		contextForYard, err := cli.loadInventoryContext(name, loaded)
		if err != nil {
			return nil, err
		}
		var store ports.ProjectStore
		if contextForYard.AccessKind == domain.AccessRemote {
			store, err = openProjectStoreReadOnly(contextForYard.Paths.StateDir)
		} else {
			store, err = openProjectStore(ctx, contextForYard.Paths.StateDir)
		}
		if err != nil {
			return nil, err
		}
		if _, err := store.List(ctx); err != nil {
			return nil, err
		}
		stores[name] = store
	}
	return stores, nil
}

func (cli *CLI) projectStoresReadOnly(
	ctx context.Context, yard domain.Context,
) (map[string]ports.ProjectStore, error) {
	names, err := config.YardNames(yard.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	stores := make(map[string]ports.ProjectStore, len(names))
	loaded := config.Loaded{Context: yard}
	for _, name := range names {
		contextForYard, loadErr := cli.loadInventoryContext(name, loaded)
		if loadErr != nil {
			return nil, loadErr
		}
		store, storeErr := openProjectStoreReadOnly(contextForYard.Paths.StateDir)
		if storeErr != nil {
			return nil, storeErr
		}
		if _, listErr := store.List(ctx); listErr != nil {
			return nil, listErr
		}
		stores[name] = store
	}
	return stores, nil
}

func (cli *CLI) resolveGlobalProject(
	ctx context.Context,
	yard domain.Context,
	selector string,
) (state.Match, error) {
	stores, err := cli.projectStores(ctx, yard)
	if err != nil {
		return state.Match{}, err
	}
	return cli.resolveProjectInStores(ctx, stores, selector)
}

func (cli *CLI) resolveGlobalProjectReadOnly(
	ctx context.Context,
	yard domain.Context,
	selector string,
) (state.Match, error) {
	stores, err := cli.projectStoresReadOnly(ctx, yard)
	if err != nil {
		return state.Match{}, err
	}
	return cli.resolveProjectInStores(ctx, stores, selector)
}

func (cli *CLI) resolveProjectInStores(
	ctx context.Context,
	stores map[string]ports.ProjectStore,
	selector string,
) (state.Match, error) {
	resolver := state.Resolver{Stores: stores}
	if !isExplicitProjectPath(selector) {
		return resolver.Resolve(ctx, selector)
	}
	path, err := filepath.EvalSymlinks(cli.projectSelectorPath(selector))
	if err != nil {
		return state.Match{}, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return state.Match{}, err
	}
	matches := make([]state.Match, 0)
	for yardName, store := range stores {
		records, listErr := store.List(ctx)
		if listErr != nil {
			return state.Match{}, listErr
		}
		for _, record := range recordsBySource(records, path) {
			matches = append(matches, state.Match{Yard: yardName, Record: record})
		}
	}
	if len(matches) > 1 {
		return state.Match{}, fmt.Errorf("%w: project path %q is registered in multiple yards",
			state.ErrAmbiguous, selector)
	}
	if len(matches) == 0 {
		return state.Match{}, fmt.Errorf("project path %q is not in any yard", selector)
	}
	return matches[0], nil
}

func isExplicitProjectPath(selector string) bool {
	separator := string(filepath.Separator)
	return filepath.IsAbs(selector) || selector == "." || selector == ".." ||
		strings.HasPrefix(selector, "."+separator) ||
		strings.HasPrefix(selector, ".."+separator)
}

func (cli *CLI) projectSelectorPath(selector string) string {
	if filepath.IsAbs(selector) || cli.options.WorkingDir == "" {
		return selector
	}
	return filepath.Join(cli.options.WorkingDir, selector)
}

func (cli *CLI) routeProjectSource(
	ctx context.Context,
	yard domain.Context,
	source string,
	explicitTarget string,
) (string, error) {
	stores, err := cli.projectStoresReadOnly(ctx, yard)
	if err != nil {
		return "", err
	}
	if cli.env["SUBYARD_YARD_EXPLICIT"] != "" {
		if explicitTarget != "" && explicitTarget != yard.YardName {
			return "", fmt.Errorf("conflicting yard: context is -Y %s but @%s was given", yard.YardName, explicitTarget)
		}
		return yard.YardName, nil
	}
	if explicitTarget != "" {
		if _, ok := stores[explicitTarget]; !ok {
			return "", fmt.Errorf("unknown yard %q", explicitTarget)
		}
		return explicitTarget, nil
	}
	matches := make([]string, 0)
	for name, store := range stores {
		records, err := store.List(ctx)
		if err != nil {
			return "", err
		}
		if len(recordsBySource(records, source)) != 0 {
			matches = append(matches, name)
		}
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return yard.YardName, nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("this path is already in multiple yards (%s) — pick one with @<yard> or -Y <yard>",
			strings.Join(matches, " "))
	}
}

func recordsBySource(
	records []domain.ProjectRecord,
	source string,
) []domain.ProjectRecord {
	result := make([]domain.ProjectRecord, 0)
	for _, record := range records {
		if record.SourceKey == state.SourceKey(source) ||
			record.SourceKey == "" && record.HostPath == source {
			result = append(result, record)
		}
	}
	return result
}

func (cli *CLI) runOwnerProjectState(
	ctx context.Context,
	service state.Service,
	yard domain.Context,
	arguments []string,
) int {
	if len(arguments) == 0 {
		cli.errorf("internal: _project-state expects preview, reserve, finalize, abort, upsert, remove or unregister")
		return 2
	}
	switch arguments[0] {
	case "preview":
		if len(arguments) < 5 {
			cli.errorf("internal: _project-state preview needs <source> <mode> <name> <explicit>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project preview requires the file store")
			return 1
		}
		admission, err := store.PreviewAdmission(
			ctx, arguments[1], domain.ProjectMode(arguments[2]),
			arguments[3], arguments[4] == "1", arguments[5:]...,
		)
		if err != nil {
			cli.errorf("preview owner project identity: %v", err)
			return 1
		}
		response := map[string]any{
			"projectId": admission.ProjectID,
			"name":      admission.Name,
			"existing":  admission.Existing,
		}
		if err := json.NewEncoder(cli.options.Stdout).Encode(response); err != nil {
			cli.errorf("encode owner project preview: %v", err)
			return 1
		}
	case "reserve":
		if len(arguments) < 6 {
			cli.errorf("internal: _project-state reserve needs <operation> <source> <mode> <name> <explicit>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project reservation requires the file store")
			return 1
		}
		admission, err := store.Admit(
			ctx, arguments[1], arguments[2], domain.ProjectMode(arguments[3]),
			arguments[4], arguments[5] == "1", arguments[6:]...,
		)
		if err != nil {
			cli.errorf("reserve owner project identity: %v", err)
			return 1
		}
		response := map[string]any{
			"projectId": admission.ProjectID,
			"name":      admission.Name,
			"reserved":  admission.Reservation != nil,
			"existing":  admission.Existing,
		}
		if err := json.NewEncoder(cli.options.Stdout).Encode(response); err != nil {
			cli.errorf("encode owner project reservation: %v", err)
			return 1
		}
	case "finalize":
		if len(arguments) != 9 {
			cli.errorf("internal: _project-state finalize needs <operation> <id> <name> <mode> <target> <source> <imported-at> <identity-version>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project finalize requires the file store")
			return 1
		}
		identityVersion, err := strconv.Atoi(arguments[8])
		if err != nil {
			cli.errorf("internal: invalid project identity version")
			return 2
		}
		record := domain.ProjectRecord{
			Schema: 1, IdentityVersion: identityVersion,
			ProjectID: arguments[2], Name: arguments[3],
			Mode: domain.ProjectMode(arguments[4]), Target: arguments[5],
			HostPath: arguments[6], SourceKey: state.SourceKey(arguments[6]),
			ImportedAt: arguments[7], YardPath: state.YardPath(arguments[2]),
			SSHHost: yard.SSHHost,
		}
		if record.Target != "" && record.Target != "yard" {
			record.Profile = record.Target
		}
		if err := store.FinalizeOperation(ctx, arguments[1], record); err != nil {
			cli.errorf("finalize owner project identity: %v", err)
			return 1
		}
	case "abort":
		if len(arguments) != 2 {
			cli.errorf("internal: _project-state abort needs <operation>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project abort requires the file store")
			return 1
		}
		if err := store.AbortAdmission(ctx, arguments[1]); err != nil {
			cli.errorf("abort owner project identity: %v", err)
			return 1
		}
	case "upsert":
		if len(arguments) != 5 && len(arguments) != 8 {
			cli.errorf("internal: _project-state upsert needs <id> <name> <mode> <target> [<source> <imported-at> <identity-version>]")
			return 2
		}
		hostPath, importedAt, identityVersion := "", "", 0
		if len(arguments) == 8 {
			hostPath, importedAt = arguments[5], arguments[6]
			parsedVersion, parseErr := strconv.Atoi(arguments[7])
			if parseErr != nil {
				cli.errorf("internal: invalid project identity version")
				return 2
			}
			identityVersion = parsedVersion
		}
		if err := service.UpsertProject(
			ctx, arguments[1], arguments[2], domain.ProjectMode(arguments[3]),
			arguments[4], yard.SSHHost, hostPath, importedAt, identityVersion,
		); err != nil {
			cli.errorf("converge owner project state: %v", err)
			return 1
		}
	case "remove":
		if len(arguments) != 3 {
			cli.errorf("internal: _project-state remove needs <id> <source-key>")
			return 2
		}
		if err := service.RemoveProject(ctx, arguments[1], arguments[2]); err != nil {
			cli.errorf("remove owner project state: %v", err)
			return 1
		}
	case "unregister":
		if len(arguments) != 2 {
			cli.errorf("internal: _project-state unregister needs <id>")
			return 2
		}
		if err := service.UnregisterYard(ctx, arguments[1]); err != nil {
			cli.errorf("converge owner project state: %v", err)
			return 1
		}
	default:
		cli.errorf("internal: _project-state expects preview, reserve, finalize, abort, upsert, remove or unregister")
		return 2
	}
	return 0
}

func (cli *CLI) handlerEnvironment(name, arg0 string) map[string]string {
	values := map[string]string{
		"YARD_ENGINE":              Version,
		"YARD_VERSION":             Version,
		"SUBYARD_DISPATCH_PATH":    cli.options.DispatcherPath,
		"SUBYARD_DISPATCH_COMMAND": name,
		"SUBYARD_DISPATCH_ARG0":    arg0,
		"SUBYARD_REPOSITORY_ROOT":  cli.options.RepositoryRoot,
	}
	// A handler that re-enters yard coordinates where its parent does. Only a
	// test run relocates that root.
	if root := cli.baseEnv[uninstall.OwnerLockRootEnvironment]; root != "" {
		values[uninstall.OwnerLockRootEnvironment] = root
	}
	return values
}

type wallClock struct{}

func (wallClock) Now() time.Time                             { return time.Now() }
func (wallClock) After(delay time.Duration) <-chan time.Time { return time.After(delay) }

type fixedIDSource struct{ value string }

func (source fixedIDSource) NewID() string { return source.value }

type streamPrompt struct {
	input            io.Reader
	output           io.Writer
	interactive      func() bool
	omitConsequences map[string]bool
	question         string
}

// RunTerminalConfirmation lets shell scripts use the native confirmation reader.
func RunTerminalConfirmation(ctx context.Context, args []string, input io.Reader, output io.Writer) int {
	if len(args) == 1 && args[0] == "--supported" {
		fmt.Fprintln(output, "terminal-confirmation-v1")
		return 0
	}
	if len(args) != 2 || (args[0] != "y" && args[0] != "n") || args[1] == "" {
		fmt.Fprintln(output, "usage: _confirm y|n QUESTION")
		return 2
	}
	defaultValue := domain.ConfirmationDefaultNo
	if args[0] == "y" {
		defaultValue = domain.ConfirmationDefaultYes
	}
	prompt := streamPrompt{input: input, output: output, question: args[1],
		interactive: func() bool { return terminalStream(input) }}
	accepted, err := prompt.Confirm(ctx, domain.ConfirmationRequest{Default: defaultValue})
	if accepted && err == nil {
		return 0
	}
	if err != nil && !errors.Is(err, domain.ErrOperationDeclined) {
		fmt.Fprintf(output, "\n%v\n", err)
	}
	return 1
}

func (prompt streamPrompt) Confirm(ctx context.Context, request domain.ConfirmationRequest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	label, ok := confirmationPromptLabel(request.Default)
	if !ok {
		return false, fmt.Errorf("%w: invalid confirmation default %q", domain.ErrConfirmationRequired, request.Default)
	}
	if prompt.interactive == nil || !prompt.interactive() {
		return false, fmt.Errorf("%w: interactive terminal required", domain.ErrConfirmationRequired)
	}
	if ctx.Done() != nil {
		switch input := prompt.input.(type) {
		case *os.File:
			raw, err := input.SyscallConn()
			if err != nil {
				return false, err
			}
			var accepted bool
			var promptErr error
			// Control keeps the borrowed descriptor valid without changing its flags.
			if err := raw.Control(func(fd uintptr) {
				accepted, promptErr = prompt.confirmDescriptor(ctx, request, label, int(fd))
			}); err != nil {
				return false, err
			}
			return accepted, promptErr
		case descriptorReader:
			return prompt.confirmDescriptor(ctx, request, label, int(input))
		}
	}
	return prompt.confirmInput(ctx, request, label, prompt.input)
}

func (prompt streamPrompt) confirmDescriptor(ctx context.Context, request domain.ConfirmationRequest, label string, fd int) (bool, error) {
	wake, writer, err := os.Pipe()
	if err != nil {
		return false, err
	}
	defer wake.Close()
	defer writer.Close()
	// Closing the pipe writer wakes poll with POLLHUP. The prompt owns the
	// pipe, and all reads of the borrowed terminal stay in the prompt itself.
	stop := context.AfterFunc(ctx, func() { _ = writer.Close() })
	defer stop()
	input := promptDescriptorInput{ctx: ctx, descriptors: [2]unix.PollFd{
		{Fd: int32(fd), Events: unix.POLLIN},
		{Fd: int32(wake.Fd()), Events: unix.POLLIN},
	}}
	return prompt.confirmInput(ctx, request, label, &input)
}

type promptDescriptorInput struct {
	ctx         context.Context
	descriptors [2]unix.PollFd
}

func (input *promptDescriptorInput) Read(buffer []byte) (int, error) {
	for {
		if err := input.ctx.Err(); err != nil {
			return 0, err
		}
		_, err := unix.Poll(input.descriptors[:], -1)
		if cancelled := input.ctx.Err(); cancelled != nil {
			return 0, cancelled
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		count, err := unix.Read(int(input.descriptors[0].Fd), buffer)
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if count == 0 && err == nil {
			return 0, io.EOF
		}
		return max(count, 0), err
	}
}

func (prompt streamPrompt) confirmInput(ctx context.Context, request domain.ConfirmationRequest, label string, input io.Reader) (bool, error) {
	reader := bufio.NewReader(promptLineInput{input})
	question := prompt.question
	if question == "" {
		fmt.Fprintf(prompt.output, "\n%s\nThis will:\n", request.Summary)
		for _, consequence := range request.Consequences {
			if !prompt.omitConsequences[consequence] {
				fmt.Fprintf(prompt.output, "  - %s\n", consequence)
			}
		}
		fmt.Fprintln(prompt.output)
		question = "Proceed?"
	}
	for {
		fmt.Fprintf(prompt.output, "%s %s ", question, label)
		answer, err := reader.ReadString('\n')
		if cancelled := ctx.Err(); cancelled != nil {
			return false, cancelled
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, fmt.Errorf("%w: interactive input ended", domain.ErrConfirmationRequired)
			}
			return false, err
		}
		answer = strings.TrimSpace(answer)
		yes, no, _ := keyanswer.Answer(answer)
		if yes || (answer == "" && request.Default == domain.ConfirmationDefaultYes) {
			return true, nil
		}
		if no || answer == "" {
			return false, domain.ErrOperationDeclined
		}
		fmt.Fprintln(prompt.output, "\nUnrecognized answer; asking again.")
	}
}

// Do not read ahead into a later, separately authorized migration prompt.
type promptLineInput struct{ io.Reader }

func (input promptLineInput) Read(buffer []byte) (int, error) {
	if len(buffer) > 1 {
		buffer = buffer[:1]
	}
	return input.Reader.Read(buffer)
}

func confirmationPromptLabel(defaultValue domain.ConfirmationDefault) (string, bool) {
	switch defaultValue {
	case domain.ConfirmationDefaultYes:
		return "[Y/n]", true
	case domain.ConfirmationDefaultNo:
		return "[y/N]", true
	default:
		return "", false
	}
}

type rpcOperationEvents struct{ emit rpc.Emit }

func (events rpcOperationEvents) Publish(_ context.Context, event domain.OperationEvent) error {
	if events.emit == nil {
		return nil
	}
	_, err := events.emit(event.Kind, event)
	return err
}

func (cli *CLI) operationOrchestrator(
	operationID string,
	loaded config.Loaded,
	events ports.EventSink,
	definition *command.Definition,
) *application.Orchestrator {
	orchestrator := cli.operationPlanner(operationID)
	prompt := cli.options.Prompt
	if prompt == nil {
		prompt = streamPrompt{input: cli.options.Stdin, output: cli.options.Stdout, interactive: cli.promptInputTerminal}
	}
	runner := cli.options.AdapterRunner
	if runner == nil {
		contextValues := structuredCommandContext(loaded)
		contextKeys := make(map[string]struct{}, len(contextValues))
		for key := range contextValues {
			contextKeys[key] = struct{}{}
		}
		for _, key := range []string{
			"SUBYARD_PROJECT_SNAPSHOT", "SUBYARD_PROJECT_ID", "SUBYARD_PROJECT_NAME",
			"SUBYARD_PROJECT_HOST_PATH", "SUBYARD_PROJECT_YARD_PATH", "SUBYARD_PROJECT_MODE",
			"SUBYARD_PROJECT_SSH_HOST", "SUBYARD_PROJECT_TARGET", "SUBYARD_PROJECT_PROFILE",
			"SUBYARD_PROJECT_DEVICE", "SUBYARD_PROJECT_EXISTS", "SUBYARD_PROJECT_PROFILES",
			"SUBYARD_PROJECT_REMOVE_SOFT", "SUBYARD_PROJECT_REBUILD",
			"SUBYARD_POWER_DESIRED", "SUBYARD_SUDO_PREAUTHORIZED", "SUBYARD_TEARDOWN_KEEP_DATA",
			"SUBYARD_TEARDOWN_KEEP_SHARED", "SUBYARD_TEARDOWN_RESET_CONFIG",
			"SUBYARD_TEARDOWN_INVENTORY",
			"SUBYARD_TEARDOWN_ARTIFACTS", "SUBYARD_TEARDOWN_SERVICES",
			"SUBYARD_TEARDOWN_FULL", "SUBYARD_INSTALLATION_CONTEXT",
			"SUBYARD_TEARDOWN_PARENT_ID",
			"SUBYARD_TEARDOWN_PLAN", "SUBYARD_TEARDOWN_PLAN_SHA256",
			"SUBYARD_DISPATCHER_PATH",
		} {
			contextKeys[key] = struct{}{}
		}
		actions := map[string]map[string]shelladapter.Action{}
		if definition != nil {
			behavior, err := resolveCoreCommand(*definition)
			if err == nil && behavior.shellActions != nil {
				actions = behavior.shellActions(cli.options.RepositoryRoot)
			}
		}

		runner = shelladapter.Runner{
			RepositoryRoot: cli.options.RepositoryRoot,
			Actions:        actions,
			ContextKeys:    contextKeys,
			Diagnostics:    cli.options.Stderr,
			Timeout:        10 * time.Minute,
		}
	}
	auditSink := cli.options.Audit
	if auditSink == nil && cli.env["SUBYARD_NO_AUDIT"] == "" {
		home := cli.env["SUBYARD_HOME"]
		if home == "" {
			home = loaded.Context.Paths.DataHome
		}
		auditSink = audit.OperationLog{
			Home: home, WorkingDir: cli.options.WorkingDir, Yard: loaded.Context.YardName,
			Remote: loaded.Context.OwnerEndpoint, Maximum: audit.MaximumFrom(cli.env["SUBYARD_AUDIT_MAX_BYTES"]), BeforeWrite: cli.auditWriteAdmission(home),
		}
	}
	orchestrator.Prompt, orchestrator.Runner = prompt, runner
	orchestrator.Audit, orchestrator.Events = auditSink, events
	return orchestrator
}

func (cli *CLI) operationPlanner(operationID string) *application.Orchestrator {
	clock := cli.options.Clock
	if clock == nil {
		clock = wallClock{}
	}
	return &application.Orchestrator{Clock: clock, IDs: fixedIDSource{value: operationID}, Actions: cli.coreActions, BeforeEffects: cli.guardEffects}
}

func structuredAdapterContext(yard domain.Context) map[string]string {
	boolValue := func(value bool) string {
		if value {
			return "1"
		}
		return "0"
	}
	// The context records only the grant; the loaded DEV_SUDO setting, which
	// command contexts overlay, distinguishes prompt from yes.
	devSudo := "no"
	if yard.DevSudo {
		devSudo = "yes"
	}
	yardName := yard.YardName
	selectedYard := yardName
	if yardName == "default" {
		yardName = ""
		selectedYard = ""
	}
	return map[string]string{
		"YARD_VERSION":                  Version,
		"HOME":                          yard.Paths.OperatorHome,
		"SUBYARD_OPERATOR_HOME":         yard.Paths.OperatorHome,
		"SUBYARD_CONFIG_DIR":            yard.Paths.ConfigDir,
		"SUBYARD_CONFIG_HOME":           yard.Paths.ConfigHome,
		"SUBYARD_HOME":                  yard.Paths.DataHome,
		"SUBYARD_STATE_DIR":             yard.Paths.StateDir,
		"SUBYARD_CONFIG_LOADED":         "1",
		"SUBYARD_ENGINE_CONTEXT":        "1",
		"SUBYARD_ENGINE_CONTEXT_SCHEMA": "1",
		"SUBYARD_YARD":                  selectedYard,
		"YARD_NAME":                     yardName,
		"ACCESS_KIND":                   string(yard.AccessKind),
		"OWNER_ENDPOINT":                yard.OwnerEndpoint,
		"OWNER_YARD_NAME":               yard.OwnerYardName,
		"YARD_KIND":                     string(yard.YardKind),
		"YARD_INSTANCE_NAME":            yard.YardInstanceName,
		"INCUS_PROJECT":                 yard.IncusProject,
		"INCUS_BRIDGE":                  yard.IncusBridge,
		"SSH_HOST":                      yard.SSHHost,
		"SSH_PORT":                      strconv.Itoa(yard.SSHPort),
		"DEV_USER":                      yard.DevUser,
		"DEV_UID":                       strconv.Itoa(yard.DevUID),
		"DEV_SUDO":                      devSudo,
		"FORWARD_SSH_AGENT":             boolValue(yard.ForwardSSHAgent),
		"NESTED_E2E_VMS":                boolValue(yard.NestedE2EVMs),
		"SHIFT_MODE":                    yard.ShiftMode,
		"STORAGE_PATH":                  yard.Paths.StoragePath,
		"HOST_BASE":                     yard.Paths.HostBase,
		"RESTRICTED_DISK_PATHS":         yard.Paths.HostBase,
		"ASSUME_YES":                    "1",
		"PROG":                          cliProgramName,
	}
}

var structuredRuntimeRoleKeys = map[string]struct{}{
	"INTEGRATION_HOST_LINKS":           {},
	"SUBYARD_KEYS_CONSUMER_ROOT":       {},
	"SUBYARD_KEYS_PROD_FINGERPRINTS":   {},
	"SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE": {},
	"SUBYARD_CONFIG_GENERATED_DIR":     {}, "SUBYARD_CONFIG_HOST_DIR": {},
	"SUBYARD_CONFIG_SHARED_DIR": {}, "SUBYARD_CONFIG_YARD_DIR": {},
	"YARD_RUNTIME_ROOT": {},
}

func structuredCommandContext(loaded config.Loaded) map[string]string {
	values := structuredAdapterContext(loaded.Context)
	identity, _ := json.Marshal(loaded.Context)
	values["SUBYARD_INSTALLATION_CONTEXT"] = string(identity)
	for name, value := range loaded.Environment {
		_, setting := loaded.Catalog.LookupSetting(name)
		_, runtimeRole := structuredRuntimeRoleKeys[name]
		if setting || runtimeRole {
			values[name] = value
		}
	}
	var hooks []string
	for _, definition := range loaded.Catalog.Profiles() {
		if definition.GuestEnvironment != nil {
			hooks = append(hooks, filepath.Join(definition.Root, definition.GuestEnvironment.Handler))
		}
	}
	values["SUBYARD_PROFILE_GUEST_ENVIRONMENT_HOOKS"] = strings.Join(hooks, "\n")
	return values
}

const cliProgramName = "yard"

func resolveConfirmationPolicy(
	definition command.Definition,
	_ domain.CommandEffect,
) domain.ConfirmationPolicy {
	if definition.Confirmation == command.ConfirmationDynamic {
		return ""
	}
	return domain.ConfirmationPolicy(definition.Confirmation)
}

func resolveCommandConfirmation(
	definition command.Definition,
	policy domain.CommandPolicy,
) domain.CommandPolicy {
	policy.Confirmation = resolveConfirmationPolicy(definition, policy.Effect)
	return policy
}

func commandPolicy(
	definition command.Definition,
	yard domain.Context,
	arguments []string,
	project *projectExecution,
) domain.CommandPolicy {
	consequences := []string{
		fmt.Sprintf("%s in yard %s", definition.Summary, yard.YardName),
		"publish typed operation events and an audit result",
	}
	if !strings.HasPrefix(definition.Handler, "@") {
		consequences = append(consequences, fmt.Sprintf("execute the allowlisted physical adapter for %s", definition.Name))
	}
	if len(arguments) != 0 {
		consequences = append(consequences, "use validated command arguments")
	}
	if project != nil && project.Record.ProjectID != "" {
		consequences = append(consequences, fmt.Sprintf("operate on project %s (%s)",
			project.Record.Name, project.Record.ProjectID))
		consequences = append(consequences, application.ProjectConsequences(definition.Name,
			project.Record, project.Environment["SUBYARD_PROJECT_REMOVE_SOFT"] == "1")...)
		switch project.Commit {
		case projectCommitPut:
			consequences = append(consequences, "publish project state only after the physical operation succeeds")
		case projectCommitDelete:
			consequences = append(consequences, "delete project state only after physical cleanup succeeds")
		}
	}
	return domain.CommandPolicy{
		Name: definition.Name, Effect: domain.CommandEffect(definition.Effect),
		RemotePolicy: domain.RemotePolicy(definition.Remote), Consequences: consequences,
	}
}

func commandHelpRequested(arguments []string) bool {
	for _, argument := range arguments {
		if argument == "-h" || argument == "--help" {
			return true
		}
	}
	return false
}

func writeAdapterDiagnostics(output io.Writer, value string) {
	if value == "" {
		return
	}
	_, _ = io.WriteString(output, value)
	if !strings.HasSuffix(value, "\n") {
		_, _ = io.WriteString(output, "\n")
	}
}

func (cli *CLI) prepareSudoPrivileges(
	ctx context.Context,
	diagnostics io.Writer,
	effectiveUID int,
	operation string,
) error {
	if effectiveUID == 0 {
		cli.env["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
		return nil
	}
	if cli.sudoAvailableWithoutPrompt(ctx) {
		cli.env["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("authorize root steps for %s: %w", operation, err)
	}
	stdin, stdout, stderr := cli.options.Stdin, cli.options.Stdout, cli.options.Stderr
	var terminal *os.File
	if cli.operatorTerminal == nil || !cli.operatorTerminal() {
		if cli.env["SUBYARD_INTERNAL_MIGRATION_CHILD"] != "1" ||
			cli.openTerminal == nil {
			return fmt.Errorf(
				"sudo authorization is required for root steps in %s; rerun 'yard %s' in an operator terminal",
				operation, operation,
			)
		}
		var err error
		terminal, err = cli.openTerminal()
		if err != nil {
			return fmt.Errorf(
				"sudo authorization is required for root steps in %s; rerun 'yard update' in an operator terminal",
				operation,
			)
		}
		defer terminal.Close()
		stdin, stdout, stderr = terminal, terminal, terminal
	}
	fmt.Fprintf(diagnostics, "  [ .. ] authorizing root steps for %s\n", operation)
	command := exec.CommandContext(ctx, "sudo", "-v")
	command.Env = environmentList(cli.env, nil)
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("authorize root steps for %s: %w", operation, err)
	}
	if !cli.sudoAvailableWithoutPrompt(ctx) {
		return fmt.Errorf(
			"sudo authorization for root steps in %s did not create a non-interactive credential",
			operation,
		)
	}
	cli.env["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	return nil
}

func (cli *CLI) sudoAvailableWithoutPrompt(ctx context.Context) bool {
	command := exec.CommandContext(ctx, "sudo", "-n", "true")
	command.Env = environmentList(cli.env, nil)
	command.Stdin = nil
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	return command.Run() == nil
}

func (cli *CLI) prepareNetworkManagerPrivileges(
	ctx context.Context,
	diagnostics io.Writer,
	effectiveUID int,
	operation string,
) error {
	if effectiveUID == 0 {
		return nil
	}
	check := exec.CommandContext(ctx, "systemctl", "is-active", "NetworkManager")
	check.Env = environmentList(cli.env, nil)
	output, checkErr := check.Output()
	state := strings.TrimSpace(string(output))
	switch state {
	case "inactive", "failed", "unknown":
		return nil
	case "active", "activating", "reloading", "deactivating":
	case "":
		if checkErr != nil {
			return fmt.Errorf("inspect NetworkManager before host network check: %w", checkErr)
		}
		return errors.New("inspect NetworkManager before host network check: empty service state")
	default:
		return fmt.Errorf("inspect NetworkManager before host network check: unexpected state %q", state)
	}
	return cli.prepareSudoPrivileges(ctx, diagnostics, effectiveUID, operation)
}

func terminalStream(stream any) bool {
	file, ok := stream.(*os.File)
	if !ok {
		return false
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return false
	}
	var terminal bool
	err = raw.Control(func(fd uintptr) { terminal = term.IsTerminal(int(fd)) })
	return err == nil && terminal
}

func (cli *CLI) globalQuery(arguments []string) (int, bool) {
	query := arguments[0]
	switch query {
	case "-h", "--help":
		cli.usage()
		return 0, true
	case "-l", "--list":
		for _, name := range cli.manifest.PublicNames() {
			fmt.Fprintln(cli.options.Stdout, name)
		}
		for _, definition := range cli.resources.Definitions() {
			fmt.Fprintln(cli.options.Stdout, definition.Command)
		}
		return 0, true
	case "--resources":
		for _, definition := range cli.resources.Definitions() {
			fmt.Fprintf(cli.options.Stdout, "%s\t%s\n", definition.Command, strings.Join(definition.Verbs, " "))
		}
		return 0, true
	case "version", "-V", "--version": // the flags stay for release tooling and published runtimes
		if query == "version" && commandHelpRequested(arguments[1:]) {
			fmt.Fprintf(cli.options.Stdout, "Usage: %s version\n\nShow the installed Subyard version.\n", cli.options.Program)
			return 0, true
		}
		fmt.Fprintf(cli.options.Stdout, "%s %s\n", cli.options.Program, Version)
		return 0, true
	case "--command-manifest":
		for _, definition := range cli.manifest.Commands() {
			fmt.Fprintln(cli.options.Stdout, definition.Row())
		}
		return 0, true
	case "--command-completion", "--command-options", "--command-verbs", "--command-effect":
		if len(arguments) < 2 {
			cli.errorf("%s needs a command", query)
			return 2, true
		}
		definition, ok := cli.manifest.Lookup(arguments[1])
		if !ok {
			return 2, true
		}
		switch query {
		case "--command-completion":
			fmt.Fprintln(cli.options.Stdout, definition.Completion)
		case "--command-options":
			fmt.Fprintln(cli.options.Stdout, strings.Join(definition.Options, " "))
		case "--command-verbs":
			fmt.Fprintln(cli.options.Stdout, strings.Join(definition.Verbs, " "))
		case "--command-effect":
			fmt.Fprintln(cli.options.Stdout, definition.Effect)
		}
		return 0, true
	default:
		if strings.HasPrefix(query, "-") {
			cli.errorf("unknown option %q\nTry %q.", query, cli.options.Program+" --help")
			return 2, true
		}
	}
	return 0, false
}

func (cli *CLI) usage() {
	fmt.Fprintf(cli.options.Stdout, "%s %s — a local yard for isolated project environments.\n\n", cli.options.Program, Version)
	fmt.Fprintf(cli.options.Stdout, "Usage: %s [option] <command> [args]\n\n", cli.options.Program)
	cli.usageSection("Yard lifecycle:", "lifecycle")
	cli.usageSection("Project workflow (default path '.'):", "projects")
	cli.usageSection("Project-env (L2 box; for a project added with --target <profile>):", "project_env")
	cli.usageSection("Remote-yard registry:", "remote")
	if definitions := cli.resources.Definitions(); len(definitions) != 0 {
		fmt.Fprintf(cli.options.Stdout, "Profile resources (long-lived in-yard services; run '%s <cmd> -h' for each):\n", cli.options.Program)
		for _, definition := range definitions {
			fmt.Fprintf(cli.options.Stdout, "  %-9s %s\n            verbs: %s\n", definition.Command, definition.Title, strings.Join(definition.Verbs, " "))
		}
		fmt.Fprintln(cli.options.Stdout)
	}
	fmt.Fprintf(cli.options.Stdout, `Named yards:
  Run several independent yards on one host, each with its own instance, /srv, ssh port,
  personal-data mount root and projects. Pick one for a command with -Y/--yard (or the
  sugar '@<name>' as the first token). Most commands still use the default yard without a
  selector; 'yard status' instead summarizes all known yards, while '-Y default status'
  shows its details. Define a local yard in ~/.config/subyard/yards/<name>/config.env.
  An existing flat yards/<name>.env also works. Use one file per yard.
  '%s yards' lists them all.

Remote yards:
  Drive a yard on ANOTHER host as if it were local. '%s remote add <name> <user@host>'
  probes it, registers a context, wires a collision-free ProxyJump ssh identity, authorizes
  your key and verifies the complete data plane before reporting it ready.
  Then '%s -Y <name> <cmd>': lifecycle commands (start/stop/status/provision/logs/shell/...)
  forward over ssh to the owner host with their native prompts; data-plane commands
  (code/sync/export/clone/remove) go straight into the yard. 'bind' is host-local and
  disabled for remote yards. 'remote add' never copies secrets; only a separate confirmed
  'keys trust' permits authorized encrypted ledger records to sync between owner hosts.
  If an SSH server key is unknown, review its target and fingerprint to trust it and continue
  the command. Non-terminal input requires --yes or ASSUME_YES=1; key verification still applies.
  A real in-yard host-key change stays blocked. Verify its fingerprint on the trusted owner
  host, then use 'remote repair-key <name>' for an explicit, context-scoped rotation.
  Subcommands:  remote add <name> <user@host> [--yard <remote-yard>] | remote repair-key <name> | remote remove <name> | remote list

Options:
  -Y, --yard <name>  run the command against a named yard ('@<name>' first-token sugar)
  -h, --help         show this help and exit
  -l, --list         list command names (one per line) and exit
      --resources    list profile-resource commands + verbs and exit
  -y, --yes          skip a command's confirmation prompt (pass-through)

Run '%s <command> -h' for a command's own help.
`, cli.options.Program, cli.options.Program, cli.options.Program, cli.options.Program)
}

func (cli *CLI) usageSection(title, section string) {
	fmt.Fprintln(cli.options.Stdout, title)
	for _, definition := range cli.manifest.Section(section) {
		fmt.Fprintf(cli.options.Stdout, "  %-20s %s\n", definition.Display, definition.Summary)
	}
	fmt.Fprintln(cli.options.Stdout)
}

// Capture declarations once for this CLI/RPC operation and repository root. RPC
// copies and new Run calls start a fresh capture; mutable endpoint files are not
// part of it. Execution's independent package/source revalidation stays fresh.
func (cli *CLI) operationResourceRegistry(root string) (resource.Registry, error) {
	if cli.configResources == nil || cli.configResourcesRoot != root {
		registry, err := resource.Load(root)
		if err != nil {
			return resource.Registry{}, err
		}
		cli.configResources, cli.configResourcesRoot = &registry, root
	}
	return *cli.configResources, nil
}

func (cli *CLI) loadContext(yard string) (config.Loaded, error) {
	return cli.loadContextWithYardSettings(yard, "")
}

func (cli *CLI) loadContextWithYardSettings(yard, yardSettingsFile string) (config.Loaded, error) {
	loaded, err := cli.resolveContextWithYardSettings(yard, yardSettingsFile)
	if err != nil {
		return config.Loaded{}, err
	}
	cli.adoptContext(loaded)
	return loaded, nil
}

func (cli *CLI) resolveContextWithYardSettings(yard, yardSettingsFile string) (config.Loaded, error) {
	if cli.activation != nil {
		return cli.resolveReleaseTransitionContext(context.Background(), yard, cli.activation.request.ConfigHome)
	}
	operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
	if operatorHome == "" {
		operatorHome = cli.env["HOME"]
	}
	return config.Load(config.LoadOptions{Resources: cli.operationResourceRegistry,
		Catalog:          &cli.catalog,
		RepositoryRoot:   cli.options.RepositoryRoot,
		OperatorHome:     operatorHome,
		YardName:         yard,
		YardSettingsFile: yardSettingsFile,
		AllowResetYard:   cli.allowResetYard,
		Environment:      cli.env,
	})
}

// resolveContextAllowPending loads only enough owner context to route config
// sync. It deliberately does not adopt an interrupted configuration into the
// command environment; local mutating sync recovers and performs a normal load
// after routing, while remote sync leaves this owner's journal untouched.
func (cli *CLI) resolveContextAllowPending(yard string) (config.Loaded, error) {
	operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
	if operatorHome == "" {
		operatorHome = cli.env["HOME"]
	}
	return config.Load(config.LoadOptions{Resources: cli.operationResourceRegistry,
		Catalog:                 &cli.catalog,
		RepositoryRoot:          cli.options.RepositoryRoot,
		OperatorHome:            operatorHome,
		YardName:                yard,
		Environment:             cli.env,
		AllowPendingTransaction: true,
	})
}

func (cli *CLI) adoptContext(loaded config.Loaded) {
	for name, value := range loaded.Environment {
		cli.env[name] = value
	}
	cli.env["SUBYARD_CONFIG_LOADED"] = "1"
	cli.env["SUBYARD_ENGINE_CONTEXT"] = "1"
	cli.env["SUBYARD_ENGINE_CONTEXT_SCHEMA"] = "1"
}

func (cli *CLI) runCommand(ctx context.Context, path string, arguments []string, extra map[string]string) int {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		cli.errorf("command handler is unavailable: %s", path)
		return 2
	}
	command := exec.CommandContext(ctx, path, arguments...)
	command.Dir = cli.options.WorkingDir
	command.Env = environmentList(cli.env, extra)
	command.Stdin = cli.options.Stdin
	command.Stdout = cli.options.Stdout
	command.Stderr = cli.options.Stderr
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return exitError.ExitCode()
		}
		cli.errorf("run command: %v", err)
		return 1
	}
	return 0
}

func (cli *CLI) forwardRemote(ctx context.Context, yardContext domain.Context, name string, arguments []string) int {
	remote := []string{"yard"}
	if yardContext.OwnerYardName != "" {
		remote = append(remote, "-Y", yardContext.OwnerYardName)
	}
	remote = append(remote, name)
	remote = append(remote, arguments...)
	parts := make([]string, len(remote))
	for index, argument := range remote {
		parts[index] = shellquote.Word(argument)
	}
	remoteLine := "SUBYARD_OPERATION_ID=" + shellquote.Word(cli.env["SUBYARD_OPERATION_ID"]) + " " + strings.Join(parts, " ")
	if name == "usage" {
		hint := "yard -Y " + cli.env["SUBYARD_YARD"] + " init"
		remoteLine = "SUBYARD_USAGE_REPAIR_HINT=" + shellquote.Word(hint) + " " + remoteLine
	}
	sshArguments, err := cli.sshArguments(ctx, yardContext.OwnerEndpoint, []string{"-t", yardContext.OwnerEndpoint, "--", "bash", "-lc", shellquote.Word(remoteLine)})
	if err != nil {
		cli.errorf("SSH trust: %v", err)
		return 1
	}
	return cli.runExternal(ctx, "ssh", sshArguments)
}

func (cli *CLI) runExternal(ctx context.Context, program string, arguments []string) int {
	command := exec.CommandContext(ctx, program, arguments...)
	command.Dir = cli.options.WorkingDir
	command.Env = environmentList(cli.env, nil)
	command.Stdin = cli.options.Stdin
	command.Stdout = cli.options.Stdout
	command.Stderr = cli.options.Stderr
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return exitError.ExitCode()
		}
		cli.errorf("run %s: %v", program, err)
		return 1
	}
	return 0
}

func (cli *CLI) audit(commandName string, arguments []string, yard, remote string) {
	home := cli.env["SUBYARD_HOME"]
	if home == "" {
		operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
		if operatorHome == "" {
			operatorHome = cli.env["HOME"]
		}
		home = filepath.Join(operatorHome, ".subyard")
	}
	_ = audit.WriteInvocation(audit.Invocation{
		Home: home, Command: commandName, Arguments: arguments, WorkingDir: cli.options.WorkingDir,
		Yard: yard, Remote: remote, Maximum: audit.MaximumFrom(cli.env["SUBYARD_AUDIT_MAX_BYTES"]),
		OperationID: cli.env["SUBYARD_OPERATION_ID"], BeforeWrite: cli.auditWriteAdmission(home),
	})
}

func newOperationID() string {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err == nil {
		return "op-" + hex.EncodeToString(value)
	}
	seed := fmt.Sprintf("%d-%d-%d", os.Getpid(), time.Now().UnixNano(), operationCounter.Add(1))
	hash := sha256.Sum256([]byte(seed))
	return "op-" + hex.EncodeToString(hash[:16])
}

func (cli *CLI) ensureOperationID() string {
	if cli.env["SUBYARD_OPERATION_ID"] == "" {
		cli.env["SUBYARD_OPERATION_ID"] = newOperationID()
	}
	return cli.env["SUBYARD_OPERATION_ID"]
}

func (cli *CLI) errorf(format string, arguments ...any) {
	// Only this local stderr boundary may expose trusted owner path metadata.
	// The error itself remains safe for RPC and activation consumers.
	var refusals []string
	for index, argument := range arguments {
		cause, ok := argument.(error)
		if !ok {
			continue
		}
		// An owner error prints as its cleaned summary; its typed refusals and
		// next steps follow it.
		if text, lines, owner := ownerErrorReport(cause); owner {
			arguments[index] = text
			refusals = append(refusals, lines...)
			continue
		}
		if cli.localMetadataDiagnostics {
			if diagnostic, local := config.OwnerSourceDiagnostic(cause); local {
				arguments[index] = diagnostic
			}
		}
	}
	fmt.Fprintf(cli.options.Stderr, "%s: ", cli.options.Program)
	fmt.Fprintf(cli.options.Stderr, format, arguments...)
	fmt.Fprintln(cli.options.Stderr)
	for _, line := range refusals {
		fmt.Fprintf(cli.options.Stderr, "%s: %s\n", cli.options.Program, line)
	}
}

func parseGlobals(arguments []string, inheritedYard string) (yard string, explicit, yes bool, remaining []string, err error) {
	yard = inheritedYard
	for len(arguments) != 0 {
		switch {
		case arguments[0] == "-Y" || arguments[0] == "--yard":
			if len(arguments) < 2 {
				return "", false, false, nil, fmt.Errorf("unknown option %q", arguments[0])
			}
			yard, explicit, arguments = arguments[1], true, arguments[2:]
		case strings.HasPrefix(arguments[0], "--yard="):
			yard, explicit, arguments = strings.TrimPrefix(arguments[0], "--yard="), true, arguments[1:]
		case strings.HasPrefix(arguments[0], "@") && len(arguments[0]) > 1:
			yard, explicit, arguments = strings.TrimPrefix(arguments[0], "@"), true, arguments[1:]
		case arguments[0] == "-y" || arguments[0] == "--yes":
			yes, arguments = true, arguments[1:]
		default:
			if yard == "" {
				yard = "default"
			}
			return yard, explicit, yes, arguments, nil
		}
	}
	if yard == "" {
		yard = "default"
	}
	return yard, explicit, yes, arguments, nil
}

func environmentMap(environment []string) map[string]string {
	values := make(map[string]string)
	for _, pair := range environment {
		name, value, ok := strings.Cut(pair, "=")
		if ok {
			values[name] = value
		}
	}
	return values
}

func environmentList(values map[string]string, extra map[string]string) []string {
	merged := make(map[string]string, len(values)+len(extra))
	for key, value := range values {
		merged[key] = value
	}
	for key, value := range extra {
		merged[key] = value
	}
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	environment := make([]string, 0, len(keys))
	for _, key := range keys {
		environment = append(environment, key+"="+merged[key])
	}
	return environment
}

func (cli *CLI) serveRPC(ctx context.Context, yard string, arguments []string) int {
	if len(arguments) != 1 || arguments[0] != "--stdio" {
		cli.errorf("rpc requires exactly --stdio")
		return 2
	}
	loaded, err := cli.loadContext(yard)
	ownerServicesOnly := false
	if err != nil {
		loaded, err = cli.ownerServiceContext()
		if err != nil {
			cli.errorf("RPC owner configuration is unavailable or invalid")
			return 2
		}
		ownerServicesOnly = true
	}
	// The session context remains immutable. Exact named-yard bootstrap retains
	// its own native context without switching the query session.
	cli.env["SUBYARD_YARD_EXPLICIT"] = "1"
	handler := &rpcHandler{cli: cli, loaded: loaded, ownerServicesOnly: ownerServicesOnly, plans: make(map[string]*preparedCommand)}
	defer handler.closePlans()
	home := cli.hostDataHome()
	// Owner-services sessions serve no yard: a request records the yard its
	// handler resolves, and none otherwise.
	session := domain.Context{}
	if !ownerServicesOnly {
		session = loaded.Context
	}
	recorder, closeRecorder := startRPCErrorRecorder(handler,
		audit.RPCErrorLog{Home: home, BeforeWrite: cli.sessionLogAdmission(home)}, session, cli.hostErrorsPublisher())
	// Runs after Serve has joined the handlers and session writer.
	defer closeRecorder()
	served := rpc.Session{Handler: recorder,
		EngineVersion: Version, Capabilities: rpc.CapabilitiesForSession("workspace"), DrainOnEOF: true}
	if ownerServicesOnly {
		served.Capabilities = rpc.CapabilitiesForSession("owner-services")
	}
	if err := served.Serve(ctx, cli.options.Stdin, cli.options.Stdout); err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
			cli.errorf("RPC session: %v", err)
			return 1
		}
	}
	return 0
}

// rpcErrorBacklog bounds the failed requests waiting for their record.
const rpcErrorBacklog = 64

// rpcErrorRecorder keeps one owner-local record per failed request, with the
// full error text that the session sends only in part. A failed request only
// queues its record; one writer appends it after the response, so recording
// never delays or changes a response. Records beyond the backlog, and records
// still blocked by the owner barrier when the session ends, are lost.
// Each record names the yard of the request (see rpcRecordTarget), and a
// separate publisher refreshes that yard's host-errors snapshot after failures
// and executed operations, at most once per rpcHostErrorsInterval and once
// more when the session ends.
type rpcErrorRecorder struct {
	handler rpc.Handler
	session domain.Context
	records chan rpcRecorderEvent
}

// rpcRecorderEvent is a failure to append, if any, and the yard to refresh.
type rpcRecorderEvent struct {
	record *audit.RPCError
	yard   domain.Context
}

// rpcHostErrorsInterval bounds how often a session refreshes snapshots.
const rpcHostErrorsInterval = time.Minute

// startRPCErrorRecorder starts the writer and the snapshot publisher; the
// returned function stops them after one last attempt to write the queued
// records and to refresh the yards changed since the last refresh.
// Publication runs apart from the writer, so a slow yard never holds records.
func startRPCErrorRecorder(handler rpc.Handler, log audit.RPCErrorLog, session domain.Context, publish func(context.Context, domain.Context)) (rpcErrorRecorder, func()) {
	records := make(chan rpcRecorderEvent, rpcErrorBacklog)
	var pendingMu sync.Mutex
	pending := map[string]domain.Context{}
	changed := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	written, published := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(written)
		defer close(changed)
		for event := range records {
			if event.record != nil {
				_ = log.Append(ctx, *event.record)
			}
			if event.yard.YardName == "" {
				continue
			}
			pendingMu.Lock()
			// A name noted before its context loaded never hides a known target.
			if known, ok := pending[event.yard.YardName]; !ok || known.IncusProject == "" || event.yard.IncusProject != "" {
				pending[event.yard.YardName] = event.yard
			}
			pendingMu.Unlock()
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}()
	flush := func() {
		pendingMu.Lock()
		yards := pending
		pending = map[string]domain.Context{}
		pendingMu.Unlock()
		names := slices.Sorted(maps.Keys(yards))
		for _, name := range names {
			publish(ctx, yards[name])
		}
	}
	go func() {
		defer close(published)
		var last time.Time
		var wait <-chan time.Time
		dirty := false
		for {
			select {
			case _, open := <-changed:
				if !open {
					flush()
					return
				}
				dirty = true
			case <-wait:
				wait = nil
			}
			if !dirty || wait != nil {
				continue
			}
			if since := time.Since(last); since < rpcHostErrorsInterval {
				wait = time.After(rpcHostErrorsInterval - since)
				continue
			}
			flush()
			last, dirty = time.Now(), false
		}
	}()
	return rpcErrorRecorder{handler: handler, session: session, records: records}, func() {
		close(records)
		cancel()
		<-written
		<-published
	}
}

func (recorder rpcErrorRecorder) Handle(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
	target := &rpcRecordTarget{yard: recorder.session}
	result, err := recorder.handler.Handle(context.WithValue(ctx, rpcRecordTargetKey{}, target), call, emit)
	yard := target.get()
	if err == nil {
		call.OnResponseRefusal(func(fault *rpc.Error) {
			recorder.recordOutcome(call, yard, fault.Code, fault.Error())
		})
	}
	var code rpc.ErrorCode
	var message string
	if err != nil {
		code, message = rpc.FaultOf(ctx, err).Code, err.Error()
	}
	recorder.recordOutcome(call, yard, code, message)
	return result, err
}

func (recorder rpcErrorRecorder) recordOutcome(call rpc.Call, yard domain.Context, code rpc.ErrorCode, message string) {
	var record *audit.RPCError
	if code != "" && code != rpc.CodeCancelled {
		record = &audit.RPCError{At: time.Now(), Yard: yard.YardName, Request: call.ID, Operation: call.OperationID,
			Method: call.Method, Code: string(code), Error: message}
	}
	// An executed operation may have changed the setup or update history.
	if record != nil || call.Method == rpc.MethodOperationExecute {
		select {
		case recorder.records <- rpcRecorderEvent{record: record, yard: yard}:
		default:
		}
	}
}

type rpcHandler struct {
	ownerServicesOnly   bool
	cli                 *CLI
	loaded              config.Loaded
	plansMu             sync.Mutex
	plans               map[string]*preparedCommand
	exactPlans          map[string]exactOperationPlan
	activeProjectCopies map[string]activeProjectCopy
	executingPlans      map[string]struct{}
	clock               func() time.Time
}

type activeProjectCopy struct {
	prepared *preparedCommand
	exact    exactOperationPlan
}

func (handler *rpcHandler) now() time.Time {
	if handler.clock != nil {
		return handler.clock()
	}
	return time.Now()
}

func (handler *rpcHandler) pruneExpiredPlans() {
	var expired []*preparedCommand
	handler.plansMu.Lock()
	for id, exact := range handler.exactPlans {
		if !handler.now().Before(exact.ExpiresAt) {
			expired = append(expired, handler.plans[id])
			delete(handler.plans, id)
			delete(handler.exactPlans, id)
		}
	}
	for id, copy := range handler.activeProjectCopies {
		if !handler.now().Before(copy.exact.ExpiresAt) {
			expired = append(expired, copy.prepared)
			delete(handler.activeProjectCopies, id)
		}
	}
	handler.plansMu.Unlock()
	for _, prepared := range expired {
		_ = prepared.Close()
	}
}

func (handler *rpcHandler) closePlans() {
	handler.plansMu.Lock()
	plans := handler.plans
	copies := handler.activeProjectCopies
	handler.plans = nil
	handler.exactPlans = nil
	handler.activeProjectCopies = nil
	handler.plansMu.Unlock()
	for _, prepared := range plans {
		_ = prepared.Close()
	}
	for _, copy := range copies {
		_ = copy.prepared.Close()
	}
}

type rpcProjectList struct {
	Projects    []domain.ProjectRecord    `json:"projects"`
	Observation domain.ProjectObservation `json:"observation"`
}

type rpcSnapshot struct {
	Revision         uint64                      `json:"revision"`
	Context          domain.Context              `json:"context"`
	Commands         []map[string]any            `json:"commands"`
	Projects         rpcProjectList              `json:"projects"`
	Status           domain.YardStatus           `json:"status"`
	Credentials      []domain.CredentialMetadata `json:"credentials"`
	CredentialStatus domain.CredentialStatus     `json:"credentialStatus"`
}

func operationRPCError(fallback rpc.ErrorCode, err error) *rpc.Error {
	code := fallback
	if errors.Is(err, domain.ErrPlanStale) {
		code = rpc.CodePlanStale
	} else if errors.Is(err, domain.ErrActionPolicyInvalid) ||
		domain.ActionPolicyErrorClass(err) == domain.ActionPolicyInvalid {
		code = rpc.CodeActionPolicyInvalid
	}
	return rpc.RefusalError(code, err.Error(), configRefusalData(err))
}

func (handler *rpcHandler) Handle(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
	switch call.Method {
	case rpc.MethodIntegrationStatus:
		var params struct {
			ID        string `json:"id"`
			OwnerOnly bool   `json:"ownerOnly,omitempty"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		if params.OwnerOnly && handler.loaded.Context.AccessKind == domain.AccessRemote {
			return nil, &rpc.Error{Code: rpc.CodeRemoteOwnerRequired, Message: "integration status must resolve to the owner host"}
		}
		return handler.cli.rpcOperation(call.OperationID).queryIntegrationStatus(ctx, handler.loaded, params.ID)
	case rpc.MethodCommandList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.commands(), nil
	case rpc.MethodContextGet:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.loaded.Context, nil
	case rpc.MethodKeysPrepare:
		var params struct {
			Arguments []string `json:"arguments"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		definition, ok := handler.cli.manifest.Lookup("keys")
		if !ok || definition.Visibility != command.VisibilityPublic {
			return nil, &rpc.Error{Code: rpc.CodeCommandNotFound, Message: "keys"}
		}
		operationCLI := handler.cli.rpcOperation(call.OperationID)
		credentialRuntime, err := operationCLI.credentialRuntimeWithStreams(
			handler.loaded, strings.NewReader(""), io.Discard, io.Discard,
		)
		if err != nil {
			return nil, operationRPCError(rpc.CodePlanFailed, err)
		}
		prepared, err := credentialRuntime.Prepare(
			ctx, definition.Arg0, keysWithoutConsent(params.Arguments),
		)
		if err != nil {
			return nil, operationRPCError(rpc.CodePlanFailed, err)
		}
		orchestrator := operationCLI.operationOrchestrator(call.OperationID, handler.loaded, nil, &definition)
		plan, err := orchestrator.PrepareAction(
			handler.loaded.Context, publicKeysCommandName(params.Arguments),
			domain.RemotePolicy(definition.Remote), prepared.Action,
			domain.ActionDelta{Changed: prepared.Changed, Consequences: prepared.Consequences},
		)
		if err != nil {
			return nil, operationRPCError(rpc.CodePlanFailed, err)
		}
		return plan, nil
	case rpc.MethodOperationPlan:
		handler.pruneExpiredPlans()
		var params struct {
			Command    string                       `json:"command"`
			Arguments  []string                     `json:"arguments"`
			Exact      bool                         `json:"exact,omitempty"`
			Source     *ProjectCopySourceDescriptor `json:"source,omitempty"`
			Export     *ProjectExportDescriptor     `json:"export,omitempty"`
			StepSchema int                          `json:"stepSchema,omitempty"`
			TargetYard *string                      `json:"targetYard,omitempty"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		if params.StepSchema < 0 || params.StepSchema > 1 || params.StepSchema != 0 && !params.Exact {
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "operation step schema requires exact planning"}
		}
		if params.Source != nil && (params.Command != "sync" || !params.Exact || len(params.Arguments) != 0) {
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "retained source requires exact sync without arguments"}
		}
		if params.Export != nil && (params.Command != "export" || !params.Exact || len(params.Arguments) != 0 || params.Source != nil) {
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "retained export requires exact export without arguments or copy source"}
		}
		if params.TargetYard != nil {
			request, err := parseInitArguments(params.Arguments)
			if params.Command != "init" || !params.Exact || params.Source != nil || params.Export != nil ||
				!domain.SafeName(*params.TargetYard) || *params.TargetYard == "default" ||
				err != nil || request.profile == "" {
				return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "targetYard requires exact init with a profile and a safe non-default yard name"}
			}
		}
		definition, ok := handler.cli.manifest.Lookup(params.Command)
		if !ok {
			if resource, found := handler.cli.resources.Lookup(params.Command); found {
				definition, ok = resourceCommandDefinition(resource), true
			}
		}
		if !ok || definition.Visibility != command.VisibilityPublic {
			return nil, &rpc.Error{Code: rpc.CodeCommandNotFound, Message: params.Command}
		}
		if handler.ownerServicesOnly && !handler.cli.declaredServiceCommand(definition) {
			return nil, &rpc.Error{Code: rpc.CodeOwnerConfigurationInvalid, Message: "workspace configuration is unavailable; only declared owner service operations are supported"}
		}
		if definition.Effect != command.EffectMutate {
			return nil, &rpc.Error{Code: rpc.CodeCommandNotMutating, Message: params.Command}
		}
		if definition.Handler == "@keys" && !credentialExactInvocation(definition, params.Arguments) {
			return nil, &rpc.Error{Code: rpc.CodeInteractiveOrPayloadCommand, Message: "credentials require dedicated owner-local transport"}
		}
		if definition.Handler == "@config" && !configExactInvocation(handler.loaded, params.Arguments) {
			return nil, &rpc.Error{Code: rpc.CodeInteractiveOrPayloadCommand, Message: "configuration authoring requires dedicated owner-local transport"}
		}
		if definition.Handler == "@resource" {
			resource, found := handler.cli.resources.Lookup(params.Command)
			if !found || !handler.cli.resourceExactInvocation(resource, params.Arguments) {
				return nil, &rpc.Error{Code: rpc.CodeInteractiveOrPayloadCommand, Message: "resource requires dedicated transport"}
			}
		}
		if definition.Handler == "@integration" && !params.Exact {
			return nil, &rpc.Error{Code: rpc.CodeExactPlanRequired, Message: "integration requires operation-exact-plan-v1"}
		}
		if params.Exact && handler.loaded.Context.AccessKind == domain.AccessRemote {
			return nil, &rpc.Error{Code: rpc.CodeRemoteOwnerRequired, Message: "request the exact plan on the owner host"}
		}
		behavior, err := resolveCoreCommand(definition)
		if err != nil {
			return nil, operationRPCError(rpc.CodeInvalidParams, err)
		}
		if behavior.prepare == nil || behavior.nonRPCReason != "" {
			return nil, &rpc.Error{Code: rpc.CodeInteractiveOrPayloadCommand, Message: params.Command}
		}
		operationCLI := handler.cli.rpcOperation(call.OperationID)
		operationLoaded := handler.loaded
		var bootstrap *initBootstrap
		if operationCLI.declaredServiceCommand(definition) {
			yard, arguments, selectionErr := operationCLI.selectServiceInvocation(ctx, definition, params.Arguments)
			if selectionErr != nil {
				return nil, preparationRPCError(definition, selectionErr)
			}
			params.Arguments = arguments
			if domain.SafeName(yard) {
				noteRPCYard(ctx, domain.Context{YardName: yard})
			}
			if definition.Handler == "@service" {
				operationLoaded, bootstrap, err = operationCLI.loadServiceContext(yard, params.Arguments)
			} else {
				operationLoaded, err = operationCLI.loadServiceYard(yard)
			}
			if err != nil {
				return nil, preparationRPCError(definition, err)
			}
			noteRPCYard(ctx, operationLoaded.Context)
			if operationLoaded.Context.AccessKind != domain.AccessLocal {
				return nil, &rpc.Error{Code: rpc.CodeRemoteOwnerRequired, Message: "request the service operation on its owner host"}
			}
		}
		if params.TargetYard != nil {
			// Reload from original command inputs, never inherited settings of the
			// session yard. Native init owns preset validation and registration.
			operationCLI.env = maps.Clone(handler.cli.baseEnv)
			operationCLI.env["SUBYARD_OPERATION_ID"] = call.OperationID
			operationCLI.env["SUBYARD_YARD_EXPLICIT"] = "1"
			noteRPCYard(ctx, domain.Context{YardName: *params.TargetYard})
			operationLoaded, bootstrap, err = operationCLI.loadInitContext(*params.TargetYard, true, params.Arguments)
			if err != nil {
				operationCLI.recordSetupRefusal(definition, params.Arguments, false, *params.TargetYard, "configuration_invalid", err)
				return nil, preparationRPCError(definition, err)
			}
			noteRPCYard(ctx, operationLoaded.Context)
			if operationLoaded.Context.Paths.ConfigHome != handler.loaded.Context.Paths.ConfigHome {
				return nil, &rpc.Error{Code: rpc.CodeOwnerContextChanged, Message: "bootstrap owner context changed; reconnect before planning"}
			}
		}
		if fault := operationCLI.admitRPCOperation(ctx, operationLoaded, definition, params.Arguments, false); fault != nil {
			return nil, fault
		}
		var prepared *preparedCommand
		if params.Source != nil {
			prepared, err = operationCLI.prepareOwnerProjectCopy(ctx, handler.loaded, *params.Source)
		} else if params.Export != nil {
			prepared, err = operationCLI.prepareOwnerProjectExport(ctx, handler.loaded, *params.Export)
		} else {
			prepared, err = operationCLI.prepareCommand(ctx, prepareCommandRequest{
				Loaded: operationLoaded, Definition: definition, Arguments: params.Arguments,
				ExplicitYard: true, ReadOnly: params.Exact, Bootstrap: bootstrap,
			})
		}
		if err != nil {
			// Clients plan setup exactly, so a refused plan is a refused attempt.
			operationCLI.recordSetupRefusal(definition, params.Arguments, false, operationLoaded.Context.YardName, "preparation_failed", err)
			return nil, preparationRPCError(definition, err)
		}
		keep := false
		defer func() {
			if !keep {
				_ = prepared.Close()
			}
		}()
		if prepared.displayOnly != nil {
			return nil, operationRPCError(rpc.CodeCommandNotMutating, errors.New("read-only commands do not require an operation plan"))
		}
		if params.StepSchema == 1 && (!prepared.stepsComplete || len(prepared.Plan.Steps) == 0) {
			return nil, &rpc.Error{Code: rpc.CodeOperationStepsUnsupported, Message: "this invocation does not supply a complete native step plan"}
		}
		plan := prepared.Plan
		handler.plansMu.Lock()
		defer handler.plansMu.Unlock()
		if handler.plans == nil {
			handler.plans = make(map[string]*preparedCommand)
		}
		if _, exists := handler.plans[plan.OperationID]; exists {
			return nil, &rpc.Error{Code: rpc.CodeDuplicatePlan, Message: plan.OperationID}
		}
		if _, exists := handler.activeProjectCopies[plan.OperationID]; exists {
			return nil, &rpc.Error{Code: rpc.CodeDuplicatePlan, Message: plan.OperationID}
		}
		if _, exists := handler.executingPlans[plan.OperationID]; exists {
			return nil, &rpc.Error{Code: rpc.CodeDuplicatePlan, Message: plan.OperationID}
		}
		if len(handler.plans)+len(handler.activeProjectCopies)+len(handler.executingPlans) >= 64 {
			return nil, &rpc.Error{Code: rpc.CodeTooManyPlans, Message: "execute an existing plan or start a new RPC session"}
		}
		handler.plans[plan.OperationID] = prepared
		keep = true
		if params.Exact {
			if handler.exactPlans == nil {
				handler.exactPlans = make(map[string]exactOperationPlan)
			}
			exact := bindExactOperationPlan(prepared, handler.now())
			handler.exactPlans[plan.OperationID] = exact
			return exact, nil
		}
		return plan, nil

	case rpc.MethodOperationExecute:
		var params struct {
			Confirmed bool   `json:"confirmed"`
			Digest    string `json:"digest,omitempty"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		if !params.Confirmed {
			return nil, &rpc.Error{Code: rpc.CodeConfirmationRequired, Message: "execute requires confirmed=true"}
		}
		handler.plansMu.Lock()
		planned, ok := handler.plans[call.OperationID]
		exact, bound := handler.exactPlans[call.OperationID]
		if ok {
			delete(handler.plans, call.OperationID)
			delete(handler.exactPlans, call.OperationID)
			if handler.executingPlans == nil {
				handler.executingPlans = make(map[string]struct{})
			}
			handler.executingPlans[call.OperationID] = struct{}{}
		}
		handler.plansMu.Unlock()
		if !ok {
			return nil, &rpc.Error{Code: rpc.CodePlanNotFound, Message: call.OperationID}
		}
		noteRPCYard(ctx, planned.Loaded.Context)
		retainCopy := false
		defer func() {
			handler.plansMu.Lock()
			delete(handler.executingPlans, call.OperationID)
			handler.plansMu.Unlock()
			if !retainCopy {
				_ = planned.Close()
			}
		}()
		if bound {
			if err := validateExactOperationPlan(exact, planned, params.Digest, handler.now()); err != nil {
				return nil, operationRPCError(rpc.CodePlanBindingInvalid, err)
			}
		} else if params.Digest != "" || planned.Definition.Handler == "@integration" {
			return nil, &rpc.Error{Code: rpc.CodeExactPlanRequired, Message: "no exact plan is bound to this operation"}
		}
		planAdmission := planned.gateAdmission()
		planned.CLI.gateAdmitted = planAdmission
		if fault := planned.CLI.admitRPCOperation(ctx, planned.Loaded, planned.Definition, planned.Arguments, true); fault != nil {
			return nil, fault
		}
		// The execute-time admission is the one of record; Execute decides the
		// plan's subject on it. A plan made under a repair keeps that repair's
		// binding, which Execute compares again under the owner barrier.
		planned.gateRecord = planned.CLI.gateAdmitted
		if planAdmission.repair() {
			planned.gatePlanned = planAdmission
		}
		if planned.Plan.Target == domain.TargetRemoteOwner {
			return nil, &rpc.Error{Code: rpc.CodeRemoteOwnerRequired, Message: "execute this plan through owner-host SSH stdio"}
		}
		orchestrator := planned.CLI.operationOrchestrator(
			call.OperationID, planned.Loaded, rpcOperationEvents{emit: emit}, &planned.Definition,
		)
		plan, err := planned.Confirm(ctx, orchestrator, true)
		if err != nil {
			return nil, operationRPCError(rpc.CodeConfirmationFailed, err)
		}
		result, err := planned.Execute(ctx, orchestrator, planned.CLI.options.Stderr)
		if store, ok := handler.cli.yardStateStore(); ok && yardStateStoreExists(store) {
			// Execute recorded the change under the barrier; refresh in the background.
			handler.cli.requestYardStateRefresh(store, "")
		}
		if err != nil {
			var pending *activationRepairRequiredError
			if errors.As(err, &pending) {
				// One RPC execution authorizes one plan, even when the original
				// invocation included --yes. The controller must prepare again.
				return nil, operationRPCError(rpcTransitionRequiredCode, err)
			}
			var commitErr *commandCommitError
			if errors.As(err, &commitErr) {
				return nil, &rpc.Error{Code: rpc.CodeStateCommitFailed, Message: err.Error()}
			}
			if errors.Is(err, domain.ErrPlanStale) || errors.Is(err, domain.ErrActionPolicyInvalid) ||
				domain.ActionPolicyErrorClass(err) == domain.ActionPolicyInvalid {
				return nil, operationRPCError(rpc.CodeOperationFailed, err)
			}
			return nil, err
		}
		if result.Status != "ok" {
			return nil, &rpc.Error{Code: rpc.CodeAdapterFailed, Message: result.ErrorCode}
		}
		if planned.Project != nil && (planned.Project.ownerCopy != nil || planned.Project.ownerExport != nil) {
			if !bound {
				return nil, &rpc.Error{Code: rpc.CodeExactPlanRequired, Message: "project copy requires an exact plan"}
			}
			handler.plansMu.Lock()
			if handler.activeProjectCopies == nil {
				handler.activeProjectCopies = make(map[string]activeProjectCopy)
			}
			handler.activeProjectCopies[call.OperationID] = activeProjectCopy{prepared: planned, exact: exact}
			handler.plansMu.Unlock()
			retainCopy = true
		}

		return map[string]any{"plan": plan, "result": result}, nil
	case rpc.MethodProjectCopyFinalize:
		var params struct {
			Digest string `json:"digest"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		handler.plansMu.Lock()
		copy, exists := handler.activeProjectCopies[call.OperationID]
		delete(handler.activeProjectCopies, call.OperationID)
		handler.plansMu.Unlock()
		if !exists {
			return nil, &rpc.Error{Code: rpc.CodePlanNotFound, Message: call.OperationID}
		}
		defer copy.prepared.Close()
		if !handler.now().Before(copy.exact.ExpiresAt) {
			return nil, operationRPCError(rpc.CodePlanBindingInvalid, fmt.Errorf("%w: operation plan expired", domain.ErrPlanStale))
		}
		if params.Digest == "" || params.Digest != copy.exact.Digest || params.Digest != exactOperationDigest(copy.prepared, copy.exact) {
			return nil, &rpc.Error{Code: rpc.CodePlanBindingInvalid, Message: "project copy digest does not match the stored plan"}
		}
		result, err := copy.prepared.CLI.finalizeOwnerProjectTransfer(ctx, copy.prepared)
		handler.yardStateChanged(ctx, copy.prepared.Loaded.Context)
		if err != nil {
			return nil, operationRPCError(rpc.CodeProjectCopyFailed, err)
		}
		return map[string]any{"plan": copy.prepared.Plan, "result": result}, nil
	case rpc.MethodOperationDiscard, rpc.MethodProjectCopyAbort:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		handler.plansMu.Lock()
		prepared, exists := handler.plans[call.OperationID]
		if copy, active := handler.activeProjectCopies[call.OperationID]; active {
			prepared, exists = copy.prepared, true
			delete(handler.activeProjectCopies, call.OperationID)
		}
		delete(handler.plans, call.OperationID)
		delete(handler.exactPlans, call.OperationID)
		handler.plansMu.Unlock()
		if !exists {
			return nil, &rpc.Error{Code: rpc.CodePlanNotFound, Message: call.OperationID}
		}
		err := prepared.Close()
		if call.Method == rpc.MethodProjectCopyAbort {
			handler.yardStateChanged(ctx, prepared.Loaded.Context)
		}
		if err != nil {
			return nil, operationRPCError(rpc.CodePlanCleanupFailed, err)
		}
		return map[string]any{"operationId": call.OperationID, "discarded": true}, nil
	case rpc.MethodOperationRoute:
		var params struct {
			Command string `json:"command"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		definition, ok := handler.cli.manifest.Lookup(params.Command)
		if !ok || definition.Visibility != command.VisibilityPublic {
			return nil, &rpc.Error{Code: rpc.CodeCommandNotFound, Message: params.Command}
		}
		target, err := application.Route(handler.loaded.Context, domain.RemotePolicy(definition.Remote))
		if err != nil {
			return nil, &rpc.Error{Code: rpc.CodeRouteDenied, Message: err.Error()}
		}
		return map[string]any{
			"operationId": call.OperationID, "command": definition.Name, "effect": definition.Effect,
			"target": target, "summary": definition.Summary,
		}, nil
	case rpc.MethodProjectList:
		var params struct {
			Live bool `json:"live"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		return handler.projects(ctx, params.Live)
	case rpc.MethodProfileList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		query, err := handler.currentOwnerQuery()
		if err != nil {
			return nil, err
		}
		query.cli = query.cli.rpcOperation(call.OperationID)
		return boundedOwnerQuery(query.profileList(ctx))
	case rpc.MethodSessionPrepare:
		var params ownerapi.SessionParams
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.prepareSession(ctx, params))
	case rpc.MethodSettingsList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		query, err := handler.currentOwnerQuery()
		if err != nil {
			return nil, err
		}
		return boundedOwnerQuery(query.settingsList())
	case rpc.MethodHostSyncStatus:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.hostSyncStatus(ctx))
	case rpc.MethodReleaseReadiness:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.cli.releaseReadiness(ctx), nil
	case rpc.MethodOwnerInventory:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		inventory, err := handler.cli.rpcOperation(call.OperationID).ownerInventoryServed(ctx, handler.loaded)
		if err != nil {
			return nil, &rpc.Error{Code: rpc.CodeOwnerInventoryFailed, Message: err.Error()}
		}
		return inventory, nil
	case rpc.MethodYardStatus, rpc.MethodYardStatusProfileDashboards:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		status, err := handler.status(ctx)
		if call.Method == rpc.MethodYardStatus {
			status = handler.cli.legacyDashboardStatus(status)
		}
		return status, err
	case rpc.MethodCredentialList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.credentials().ListMetadata(ctx)
	case rpc.MethodCredentialStatus:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.credentialStatus(ctx)
	case rpc.MethodIncusEvents:
		var params struct {
			Types []string `json:"types"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		if len(params.Types) == 0 {
			params.Types = []string{"lifecycle", "operation"}
		}
		if len(params.Types) > 8 {
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "too many Incus event types"}
		}
		for _, eventType := range params.Types {
			if !domain.SafeName(eventType) {
				return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "invalid Incus event type"}
			}
		}
		incusPort, _ := handler.cli.statusPorts()
		events, errorsOut := incusPort.Events(ctx, params.Types)
		for events != nil || errorsOut != nil {
			select {
			case event, ok := <-events:
				if !ok {
					events = nil
					continue
				}
				if _, err := emit("incus."+event.Kind, event); err != nil {
					return nil, err
				}
			case streamErr, ok := <-errorsOut:
				if !ok {
					errorsOut = nil
					continue
				}
				if streamErr != nil {
					return nil, &rpc.Error{Code: rpc.CodeIncusDisconnected, Message: streamErr.Error()}
				}
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}
		return map[string]any{"closed": true}, nil
	case rpc.MethodSystemSnapshot, rpc.MethodSystemResync:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		projects, err := handler.projects(ctx, false)
		if err != nil {
			return nil, err
		}
		status, err := handler.status(ctx)
		if err != nil {
			return nil, err
		}
		credentials, err := handler.credentials().ListMetadata(ctx)
		if err != nil {
			return nil, err
		}
		credentialStatus, err := handler.credentialStatus(ctx)
		if err != nil {
			return nil, err
		}
		snapshot := rpcSnapshot{
			Context: handler.loaded.Context, Commands: handler.commands(), Projects: projects,
			Status: status, Credentials: credentials, CredentialStatus: credentialStatus,
		}
		revision, err := emit(rpc.EventSnapshotReady, map[string]any{"complete": true})
		if err != nil {
			return nil, err
		}
		snapshot.Revision = revision
		return snapshot, nil
	case rpc.MethodSystemPing:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		if _, err := emit(rpc.EventOperationStarted, map[string]any{"method": call.Method}); err != nil {
			return nil, err
		}
		if _, err := emit(rpc.EventOperationFinished, map[string]any{"method": call.Method}); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	default:
		return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: call.Method}
	}
}

func operationPlanNoOp(plan domain.OperationPlan) bool {
	if plan.Assessment == nil || plan.Assessment.Changed {
		return false
	}
	return plan.Assessment.Effect == domain.ActionMutation ||
		plan.Assessment.Effect == domain.ActionDestruction
}

func (handler *rpcHandler) commands() []map[string]any {
	definitions := handler.cli.manifest.Commands()
	result := make([]map[string]any, 0, len(definitions))
	for _, definition := range definitions {
		if definition.Visibility != command.VisibilityPublic {
			continue
		}
		result = append(result, map[string]any{
			"name": definition.Name, "aliases": definition.Aliases, "effect": definition.Effect,
			"remote": definition.Remote, "summary": definition.Summary,
			"options": definition.Options, "verbs": definition.Verbs,
		})
	}
	return result
}

func (handler *rpcHandler) projects(ctx context.Context, live bool) (rpcProjectList, error) {
	store, err := openProjectStoreReadOnly(handler.loaded.Context.Paths.StateDir)
	if err != nil {
		return rpcProjectList{}, err
	}
	inventory := application.ProjectInventory{Store: store}
	records, observation, err := inventory.Read(ctx, handler.loaded.Context, live)
	return rpcProjectList{Projects: records, Observation: observation}, err
}

func (handler *rpcHandler) status(ctx context.Context) (domain.YardStatus, error) {
	store, err := openProjectStoreReadOnly(handler.loaded.Context.Paths.StateDir)
	if err != nil {
		return domain.YardStatus{}, err
	}
	incusPort, executor := handler.cli.statusPorts()
	return (application.StatusService{
		Incus: incusPort, Executor: executor, Store: store,
		Facts:          handler.cli.statusFacts(handler.loaded, handler.cli.options.Program),
		LocalAddresses: handler.cli.localAddresses,
	}).Read(ctx, handler.loaded.Context)
}

func (handler *rpcHandler) credentials() ports.CredentialMetadataReader {
	if handler.cli.options.Credentials != nil {
		return handler.cli.options.Credentials
	}
	root := handler.loaded.Environment["SUBYARD_KEYS_ROOT"]
	if root == "" {
		root = filepath.Join(handler.loaded.Context.Paths.ConfigHome, "keys")
	}
	return credentialmeta.Reader{Root: root}
}

func (handler *rpcHandler) credentialStatus(ctx context.Context) (domain.CredentialStatus, error) {
	reader := handler.credentials()
	if statusReader, ok := reader.(ports.CredentialStatusReader); ok {
		return statusReader.ReadCredentialStatus(ctx)
	}
	metadata, err := reader.ListMetadata(ctx)
	if err != nil {
		return domain.CredentialStatus{}, err
	}
	summaries, err := credential.Summarize(metadata)
	if err != nil {
		return domain.CredentialStatus{}, err
	}
	return domain.CredentialStatus{Credentials: summaries, Peers: []domain.CredentialPeerStatus{}}, nil
}

func decodeRPCParams(raw json.RawMessage, target any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return &rpc.Error{Code: rpc.CodeInvalidParams, Message: "params have trailing data"}
	}
	return nil
}

// Legacy controllers cannot infer a profile dashboard's VM guest port. Keep the
// same response schema and omit only routes that require the negotiated renderer.
func (cli *CLI) legacyDashboardStatus(status domain.YardStatus) domain.YardStatus {
	if status.Context.YardKind != domain.YardVM {
		return status
	}
	status.Facts.Shared = append([]domain.SharedResourceStatus(nil), status.Facts.Shared...)
	for index, shared := range status.Facts.Shared {
		for _, definition := range cli.catalog.Profiles() {
			if definition.Name == shared.Profile && definition.Dashboard != nil && shared.Name == "dashboard" && shared.URL != "" {
				status.Facts.Shared[index].URL = ""
				status.Facts.Shared[index].Hint = "update the controller to access this VM profile dashboard"
			}
		}
	}
	return status
}

func (cli *CLI) sharedDashboardDetail(yard domain.Context, shared domain.SharedResourceStatus, ownerEndpoint string) string {
	for _, definition := range cli.catalog.Profiles() {
		dashboard := definition.Dashboard
		if definition.Name != shared.Profile || dashboard == nil || shared.Name != "dashboard" {
			continue
		}
		parsed, err := url.Parse(shared.URL)
		if err != nil {
			return shared.URL
		}
		port, _ := strconv.Atoi(parsed.Port())
		agent := domain.AgentStatus{URL: shared.URL, DashboardPort: port, DashboardGuestPort: dashboard.GuestPort}
		if arguments := integrationTunnelArguments(yard, agent, ownerEndpoint); len(arguments) != 0 {
			parsed.Host = net.JoinHostPort("127.0.0.1", parsed.Port())
			return "open " + parsed.String() + " after: " + shellquote.Command(arguments)
		}
		return shared.URL
	}
	if ownerEndpoint != "" {
		return remoteDashboardDetail(shared.URL, ownerEndpoint)
	}
	return shared.URL
}
