package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/cleanup"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/application/readiness"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
)

// An invocation runs through ordered stages. The grammar stage reads argv
// into a typed Request; every later stage decides by the Request, the
// family's Traits and the admission they produce, and hands the arguments
// on only as the handler's payload. A stage either passes the invocation on
// or completes it with an exit code.
type invocation struct {
	ctx      context.Context
	yard     string
	explicit bool
	yes      bool
	name     string
	// args are the command arguments, the handler's payload.
	args            []string
	definition      command.Definition
	core            bool
	resource        resource.Definition
	profileResource bool
	request         grammar.Request
	admission       invocationAdmission
	// identityRecovery: this init resumes a pending developer identity transition.
	identityRecovery bool
	ownerDataHome    string
	fullTeardownHome string
	target           invocationTarget
	// cleanups run in reverse order when the invocation completes.
	cleanups []func()
}

// invocationTarget is the resolved target of an invocation: the selected
// yard's loaded context and how commands reach it.
type invocationTarget struct {
	loaded config.Loaded
	// context is the loaded context the yard state dispatch observes.
	context   domain.Context
	bootstrap *setup.Draft
	plane     command.RemotePlane
	// A config sync that finds an interrupted transaction recovers it first.
	configSyncHome    string
	configSyncPending bool
}

type invocationStage func(*CLI, *invocation) (int, bool)

// invocationStages are the stages after the grammar, in order.
func invocationStages() []invocationStage {
	return []invocationStage{
		(*CLI).selectServiceStage,
		(*CLI).admitStage,
		(*CLI).earlyStage,
		(*CLI).gateStage,
		(*CLI).ownerRecoveryStage,
		(*CLI).targetStage,
		(*CLI).scopeStage,
	}
}

func (cli *CLI) run(ctx context.Context) (exit int) {
	cli.localMetadataDiagnostics = !cli.releaseTransitionChild
	cli.configResources, cli.configResourcesRoot = nil, ""
	// No admission until a path decides one: each path before the release
	// gate sets exempt where it dispatches, and the gate sets the rest below.
	cli.gateAdmitted = nil
	cli.updateProgress = cli.options.Stdout
	cli.suppressAudit = false
	inv, code, done := cli.grammarStage(ctx)
	if done {
		return code
	}
	auditRefusal := !cli.noAudit() && inv.core && inv.definition.Family == command.FamilyTeardown &&
		!grammar.HelpRequested(inv.args)
	defer func() {
		if exit != 0 && auditRefusal && grammar.TeardownFull(inv.args) {
			cli.auditFullTeardownRefusal(ctx, firstNonempty(inv.fullTeardownHome, cli.auditHome()), inv.args, inv.yard)
		}
	}()

	defer func() {
		for index := len(inv.cleanups) - 1; index >= 0; index-- {
			inv.cleanups[index]()
		}
	}()
	if code, done := cli.admitTeardownInvocation(inv); done {
		return code
	}

	for _, stage := range invocationStages() {
		if code, done := stage(cli, inv); done {
			return code
		}
	}
	return cli.dispatchStage(inv)
}

// grammarStage reads the global options and the command, and completes the
// global queries and internal entry points that name no registry command.
func (cli *CLI) grammarStage(ctx context.Context) (*invocation, int, bool) {
	globals, err := grammar.ParseGlobals(append([]string(nil), cli.options.Arguments...), cli.selectedYard())
	cli.argvJSON = globals.JSON
	if err != nil {
		cli.errorf("%v", err)
		return nil, 2, true
	}
	inv := &invocation{ctx: ctx, yes: globals.Yes}
	if len(globals.Rest) != 0 {
		inv.definition, inv.core = cli.manifest.Lookup(globals.Rest[0])
		inv.resource, inv.profileResource = cli.resources.Lookup(globals.Rest[0])
	}
	if inv.core || inv.profileResource {
		if err := globals.TakeYard(inv.definition); err != nil {
			cli.errorf("%v", err)
			return nil, 2, true
		}
	}
	inv.yard, inv.explicit = globals.Yard, globals.Explicit
	// Credential assignments may address a local yard by its stable ID.
	if domain.YardIDShape(inv.yard) {
		if configHome, homeErr := config.ResolveConfigHome(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), cli.env); homeErr == nil {
			if inv.yard, err = config.ResolveYardSelector(configHome, inv.yard); err != nil {
				cli.errorf("%v", err)
				return nil, 1, true
			}
		}
	}
	remaining := globals.Rest
	if len(remaining) == 0 {
		cli.usage()
		return nil, 0, true
	}
	if code, handled := cli.globalQuery(remaining); handled {
		return nil, code, true
	}
	if code, handled := cli.internalEntry(ctx, remaining); handled {
		return nil, code, true
	}
	inv.name = remaining[0]
	inv.args = append([]string(nil), remaining[1:]...)
	if inv.yes {
		inv.args = append([]string{"--yes"}, inv.args...)
	}
	if !inv.core && !inv.profileResource {
		cli.errorf("unknown command %q\nTry %q.", inv.name, cli.options.Program+" --help")
		return nil, 2, true
	}
	return inv, 0, false
}

// internalEntry runs the internal entry points outside the registry.
func (cli *CLI) internalEntry(ctx context.Context, remaining []string) (int, bool) {
	name := remaining[0]
	switch {
	case name == "_vm-start-policy":
		cli.errorf("_vm-start-policy must be invoked directly without global options")
		return 2, true
	case name == "_installation":
		return cli.runInstallation(ctx, remaining[1:]), true
	case name == readiness.RefreshCommand && len(remaining) == 1:
		cli.readiness().Refresh(ctx, "")
		return 0, true
	case name == readiness.RefreshCommand && len(remaining) == 3 && remaining[1] == "--changed" &&
		(remaining[2] == readiness.HostChange || domain.YardIDShape(remaining[2])):
		cli.readiness().Refresh(ctx, remaining[2])
		return 0, true
	case name == "_uninstall-resume":
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt} // the recovery owns its admission
		code, noStore := cli.runFullTeardownRecovery(ctx, remaining[1:])
		if noStore {
			cli.errorf("No saved full uninstall plan. Run 'yard teardown --full' again.")
			return 1, true
		}
		return code, true
	}
	return 0, false
}

// selectServiceStage selects the owner service an owner service command addresses.
func (cli *CLI) selectServiceStage(inv *invocation) (int, bool) {
	family := inv.definition.Family
	if inv.core && family == command.FamilyInit && !grammar.HelpRequested(inv.args) {
		if _, err := parseInitArguments(inv.args); err != nil {
			cli.errorf("init compatibility migrations: %v", err)
			return 2, true
		}
	}
	if inv.core && (family == command.FamilyService || family == command.FamilyTestVMs && !grammar.TestVMLogs(inv.args)) && !grammar.HelpRequested(inv.args) {
		target, selectionErr := cli.selectServiceInvocation(inv.ctx, inv.definition, inv.args)
		if selectionErr != nil {
			return cli.reportServiceError(grammar.JSONToken(inv.args), selectionErr), true
		}
		cli.serviceRemote, cli.serviceExpectedOwner, cli.serviceSelection = target.remote, target.expectedOwner, target.selection
		inv.yard, inv.explicit, inv.args = target.yard, true, target.arguments
	}
	inv.request = classify(inv.definition, inv.core, inv.args, inv.explicit)
	cli.suppressAudit = inv.request.Help || family == command.FamilyHelp
	if inv.profileResource && !inv.core {
		resourceRequest, err := grammar.ParseResource(inv.args)
		cli.suppressAudit = err == nil && resourceRequest.Help
	}
	switch family {
	case command.FamilyShell:
		// Options after the separator belong to the guest command.
		request, err := grammar.ParseShell(inv.args)
		cli.suppressAudit = err == nil && request.Help
	case command.FamilySSHAgent:
		request, err := grammar.ParseSSHAgent(inv.args)
		cli.suppressAudit = cli.suppressAudit || err == nil && request.Help
	case command.FamilyHost:
		cli.suppressAudit = cli.suppressAudit || len(grammar.WithoutConsent(inv.args)) == 0
	case command.FamilyConfig:
		arguments := grammar.ConfigVerbs(inv.args)
		cli.suppressAudit = cli.suppressAudit || len(arguments) == 0 ||
			slices.Equal(arguments, []string{"sync", "help"})
	case command.FamilyKeys:
		arguments := grammar.WithoutConsent(inv.args)
		cli.suppressAudit = inv.definition.Arg0 == "" && (len(arguments) == 0 || grammar.HelpRequested(arguments[:1]))
	case command.FamilyResource:
		arguments := inv.args
		if inv.yes {
			arguments = arguments[1:]
		}
		if len(arguments) != 0 {
			resourceRequest, err := grammar.ParseResource(arguments[1:])
			cli.suppressAudit = err == nil && resourceRequest.Help
		}
	case command.FamilyRemote:
		cli.suppressAudit = cli.suppressAudit || application.RemoteListing(inv.args)
	}
	return 0, false
}

// admitStage classifies the invocation and runs the admissions that precede
// every mutation: developer identity, pending hard cleanup and yard rename.
func (cli *CLI) admitStage(inv *invocation) (int, bool) {
	inv.admission = cli.admission(inv.definition, inv.core, inv.resource, inv.profileResource, inv.request)
	// Resource handlers can run readers as part of a larger operation. Keep
	// those records in the owning operation's audit trail.
	if cli.env["SUBYARD_RESOURCE_MODE"] == "" && cli.auditQuery(inv) {
		cli.suppressAudit = true
	}
	readOnly, request := inv.admission.readOnly, inv.request
	// A full uninstall binds the data home: it starts no refresh that could
	// write there.
	fullUninstall := request.Full
	if !request.Help && inv.admission.early != grammar.EarlyRPC && !fullUninstall {
		cli.yardStateDispatch = &readiness.Dispatch{ReadOnly: readOnly, Host: request.Shared}
	}
	// Schema validation only reads configuration and reports its own root refusals.
	if !readOnly && inv.definition.Family != command.FamilyReleaseTransition && inv.admission.early != grammar.EarlyConfigValidate {
		recovery, err := cli.admitDeveloperIdentity(inv.ctx, inv.yard, inv.definition.Family, inv.args)
		if err != nil {
			cli.errorf("developer identity: %v", err)
			if inv.definition.Family == command.FamilyConfig {
				cli.reportConfigNext(err)
			}
			return 1, true
		}
		inv.identityRecovery = recovery
	}
	if !readOnly && !request.Help && request.Shared {
		home := firstNonempty(cli.env["SUBYARD_HOME"], filepath.Join(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), ".subyard"))
		pending, err := cleanup.PendingJournals(home)
		if err != nil || len(pending) > 0 {
			cli.errorf("hard cleanup is pending; finish selected-yard recovery before changing shared owner configuration or runtime")
			return 1, true
		}
	}
	if code, refused := cli.refusePendingYardRename(inv.definition.Family, readOnly || request.Help); refused {
		return code, true
	}
	return 0, false
}

// auditQuery identifies standalone readers. Release admission also exempts
// some bounded writers, so its read-only verdict alone is not sufficient.
func (cli *CLI) auditQuery(inv *invocation) bool {
	switch inv.definition.Family {
	case command.FamilyShell:
		return false
	case command.FamilyNone:
		if inv.profileResource {
			request, err := grammar.ParseResource(inv.args)
			return err == nil && cli.resources.VerbReadOnly(inv.resource.Command, request.Verb)
		}
	case command.FamilyClientProjects:
		request, err := grammar.ParseClientProjects(inv.args)
		return err == nil && request.Check
	case command.FamilySSHAgent:
		request, err := grammar.ParseSSHAgent(inv.args)
		return err == nil && request.Verb == "status"
	case command.FamilyCurrentMigration:
		_, check := currentMigrationDisplay(inv.args)
		return check
	case command.FamilyProvision:
		request, err := parseProvisionArguments(inv.args)
		return err == nil && request.list
	case command.FamilyKeys:
		return inv.definition.Arg0 == "" && keysQuery(inv.args)
	case command.FamilyTestVMs:
		if inv.request.TestVMLogs {
			_, err := parseTestVMLogArguments(inv.args)
			return err == nil
		}
		_, native, err := serviceOptions(inv.args)
		if err != nil {
			return false
		}
		request, err := parseTestVMArguments(native)
		return err == nil && request.action == "status"
	case command.FamilyResource:
		arguments := inv.args
		if inv.yes {
			arguments = arguments[1:]
		}
		if len(arguments) != 0 {
			request, err := grammar.ParseResource(arguments[1:])
			definition, found := cli.resources.Lookup(arguments[0])
			return found && err == nil && cli.resources.VerbReadOnly(definition.Command, request.Verb)
		}
	}
	return inv.admission.readOnly
}

// earlyStage completes the dispatches that precede the release gate; each
// owns its release admission.
func (cli *CLI) earlyStage(inv *invocation) (int, bool) {
	early := inv.admission.early
	if early != grammar.EarlyNone {
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	}
	switch early {
	case grammar.EarlyNetworkHelp:
		cli.networkUsage()
		return 0, true
	case grammar.EarlyProfileCompletion:
		packages, err := profile.Packages(cli.options.RepositoryRoot)
		if err != nil {
			cli.errorf("profile catalog: %v", err)
			return 1, true
		}
		for _, pkg := range packages {
			fmt.Fprintln(cli.options.Stdout, pkg.Name)
		}
		return 0, true
	}
	if inv.explicit {
		cli.setYardExplicit()
	}
	cli.setSelectedYard(inv.yard)
	ctx, yard, arguments, yes := inv.ctx, inv.yard, inv.args, inv.yes
	switch early {
	case grammar.EarlyCurrentMigration:
		return cli.runCurrentMigration(ctx, inv.definition, arguments, inv.explicit, yes), true
	case grammar.EarlyHostRename:
		if code, handled := cli.runRegisteredHostRename(ctx, yard, arguments, yes); handled {
			return code, true
		}
	case grammar.EarlyYardRename:
		return cli.runYardRename(ctx, yard, arguments, yes), true
	case grammar.EarlyConfigRepairAlias:
		return cli.runConfigAliasRepair(ctx, yard, inv.admission.earlyArguments, yes), true
	case grammar.EarlyConfigReduceSelection:
		return cli.runSelectionSourceRepair(ctx, yard, inv.admission.earlyArguments, yes), true
	case grammar.EarlyConfigValidate:
		return cli.runConfigValidate(yard, inv.admission.earlyArguments), true
	case grammar.EarlyInstallationCheck:
		return cli.runInstallationCheck(ctx, inv.explicit, arguments), true
	case grammar.EarlyHelp:
		cli.usage()
		return 0, true
	case grammar.EarlyRPC:
		cli.localMetadataDiagnostics = false
		cli.auditStage(inv, arguments, yard, "")
		return cli.serveRPC(ctx, yard, arguments), true
	case grammar.EarlyMigrate:
		return cli.runMigration(ctx, yard, arguments), true
	case grammar.EarlyReleaseTransition:
		return cli.runReleaseTransition(ctx, arguments), true
	case grammar.EarlyHostLogs:
		cli.auditStage(inv, arguments, "", "")
		return cli.runHostLogs(arguments), true
	}
	return 0, false
}

// gateStage finishes registered init migrations and decides the release
// gate. Every invocation carries an explicit admission kind to its prepared
// command.
func (cli *CLI) gateStage(inv *invocation) (int, bool) {
	ctx, definition, arguments, readOnly := inv.ctx, inv.definition, inv.args, inv.admission.readOnly
	if !inv.identityRecovery && !readOnly && !cli.releaseTransitionChild && inv.core && definition.Family == command.FamilyInit {
		code, err := cli.finishRegisteredInitMigrations(ctx, inv.yard, arguments, inv.yes)
		if err != nil {
			cli.errorf("init compatibility migrations: %v", err)
			cli.recordSetupRefusal(definition, inv.request, readOnly, inv.yard, "init_migration_failed", err)
			return 1, true
		}
		if code > 0 {
			cli.recordSetupRefusal(definition, inv.request, readOnly, inv.yard, "init_migration_refused", nil)
			return code, true
		}
		if code == 0 {
			cli.registeredInitMigrated = true
		}
	}
	switch admission := inv.admission; {
	case admission.gate == gateRequired && !cli.releaseTransitionChild && !inv.identityRecovery:
		if code, done := cli.admitReleaseGate(ctx, inv.yard, admission, inv.resource, arguments, inv.yes); done {
			if inv.core && code != 0 {
				cli.recordSetupRefusal(definition, inv.request, readOnly, inv.yard, "release_gate_refused", nil)
			}
			return code, true
		}
	case admission.gate == gateSkipRead && admission.family == command.FamilyClientProjects:
		// Desktop client integration writes only host-local client files and
		// never yard or release state; the gate exempts it as on master.
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	case admission.gate == gateSkipRead:
		cli.gateAdmitted = &gateAdmission{kind: admissionRead}
	default:
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	}
	return 0, false
}

// ownerRecoveryStage recovers an interrupted owner inventory transaction
// before a mutation whose family does not own its recovery.
func (cli *CLI) ownerRecoveryStage(inv *invocation) (int, bool) {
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
	inv.ownerDataHome = ownerDataHome
	if ownerDataHome == "" || !inv.admission.ownerRecovery {
		return 0, false
	}
	configHome, err := config.ResolveConfigHome(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), cli.env)
	if err != nil {
		cli.errorf("owner recovery context: %v", err)
		return 1, true
	}
	owner := config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{DataHome: ownerDataHome, ConfigHome: configHome}}}
	if _, err := cli.originalOwnerWrite(owner); err != nil {
		cli.errorf("owner recovery context: %v", err)
		return 1, true
	}
	root := filepath.Join(ownerDataHome, "owner-inventory")
	// An absent controller store has no transaction to recover. Do not create
	// the installation merely by dispatching an ordinary command.
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		release, err := cli.admitOwnerWrite(inv.ctx, owner)
		if err == nil {
			err = (ownerinventory.Connections{Root: root}).Recover()
			release()
		}
		if err != nil {
			cli.errorf("recover owner inventory transaction: %v", err)
			return 1, true
		}
	}
	return 0, false
}

// targetStage resolves the invocation's Target: SSH trust, the selected
// yard's context through owner inventory routes, and the remote plane.
func (cli *CLI) targetStage(inv *invocation) (int, bool) {
	trust := cli.sshTrust(inv.ownerDataHome, inv.yes || cli.env["ASSUME_YES"] == "1" || inv.request.AssumeYes)
	trust.ReadOnly = inv.core && inv.definition.Family == command.FamilyClientProjects
	inv.cleanups = append(inv.cleanups, trust.Close)
	inv.ctx = trust.Attach(inv.ctx)
	target, code, done := cli.resolveTarget(inv)
	if done {
		return code, true
	}
	inv.target = target
	if inv.admission.ownerRecovery {
		if err := cli.hosts().RecoverLocalRename(inv.ctx, inv.target.loaded); err != nil {
			cli.errorf("recover owner HostID rename: %v", err)
			return 1, true
		}
	}
	inv.target.context = inv.target.loaded.Context
	if cli.yardStateDispatch != nil {
		cli.yardStateDispatch.Yard = &inv.target.context
	}
	return 0, false
}

// resolveTarget loads the selected yard. A canonical HOST/YARD selector
// resolves through owner inventory; queries over every yard load the
// default context instead.
func (cli *CLI) resolveTarget(inv *invocation) (invocationTarget, int, bool) {
	definition, core, readOnly, request := inv.definition, inv.core, inv.admission.readOnly, inv.request
	family := definition.Family
	var target invocationTarget
	var err error
	if core && family == command.FamilyConfig && inv.admission.configSync {
		operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
		if operatorHome == "" {
			operatorHome = cli.env["HOME"]
		}
		target.configSyncHome, err = config.ResolveConfigHome(operatorHome, cli.env)
		if err != nil {
			cli.errorf("config sync: %v", err)
			return target, 2, true
		}
		target.configSyncPending, err = config.PendingConfigurationTransaction(target.configSyncHome)
		if err != nil {
			cli.errorf("config sync: %v", err)
			return target, 1, true
		}
	}
	target.plane = command.RemoteForward
	if core {
		target.plane = definition.Remote
	} else if inv.profileResource {
		invocation, _ := grammar.ParseResource(inv.args)
		target.plane = command.RemotePlane(inv.resource.RemotePolicy(invocation.Verb))
	}
	loaded := &target.loaded
	switch {
	case cli.serviceRemote != nil:
		*loaded = *cli.serviceRemote
	case core && family == command.FamilyService && !request.Help:
		*loaded, target.bootstrap, err = cli.loadServiceContext(inv.yard, inv.args)
	case core && family == command.FamilyTestVMs && !request.TestVMLogs && !request.Help:
		*loaded, err = cli.loadServiceYard(inv.yard)
	case core && family == command.FamilyClientProjects:
		*loaded, err = cli.loadContext("default")
	case core && family == command.FamilyInit && !request.Help:
		*loaded, target.bootstrap, err = cli.loadInitContext(inv.yard, inv.explicit, inv.args)
	case target.configSyncPending:
		*loaded, err = cli.resolveContextAllowPending(inv.yard)
	default:
		*loaded, err = cli.loadContext(inv.yard)
		var refusal *domain.ConfigRefusal
		if core && family == command.FamilyConfig && cli.activation == nil &&
			errors.As(err, &refusal) && refusal.Code() == domain.ConfigTransactionInterrupted &&
			configBatchSet(inv.args) {
			// The batch must collect the storage refusal alongside its
			// assignment refusals before it can prepare any write.
			if pending, pendingErr := cli.resolveContextAllowPending(inv.yard); pendingErr == nil && pending.Context.AccessKind == domain.AccessLocal {
				*loaded, err = pending, nil
			}
		}
	}
	if err == nil && loaded.Context.AccessKind == domain.AccessLocal && !readOnly && family != command.FamilyCleanup && !request.Help {
		if err := cleanup.CheckPending(loaded.Context); err != nil {
			cli.errorf("%v", err)
			return target, 1, true
		}
	}
	allYards := core && (family == command.FamilyList || family == command.FamilyStatus || family == command.FamilyYards)
	if allYards && strings.Contains(inv.yard, "/") {
		cli.setInventorySelector(inv.yard)
		inv.yard = "default"
		cli.setSelectedYard(inv.yard)
		*loaded, err = cli.loadContext(inv.yard)
	}
	if cli.serviceRemote == nil && strings.Contains(inv.yard, "/") && !allYards && !(core && family == command.FamilyClientProjects) {
		var code int
		var done bool
		if code, done, err = cli.routeCanonicalYard(inv, loaded); done {
			return target, code, true
		}
	}
	if err != nil && core && !inv.explicit &&
		(family == command.FamilyList || family == command.FamilyYards) &&
		config.IsRetiredYardTemplate(err) {
		inv.yard = "default"
		cli.setSelectedYard(inv.yard)
		*loaded, err = cli.loadContext(inv.yard)
	}
	if err != nil {
		var usage domain.UsageError
		if errors.As(err, &usage) {
			cli.errorf("%s: %v", inv.name, err)
			return target, 2, true
		}
		cli.reportTargetRefusal(inv, err)
		return target, 2, true
	}
	return target, 0, false
}

// routeCanonicalYard resolves a HOST/YARD selector to its owner route.
func (cli *CLI) routeCanonicalYard(inv *invocation, loaded *config.Loaded) (int, bool, error) {
	ctx, readOnly, request := inv.ctx, inv.admission.readOnly, inv.request
	canonical := inv.yard
	base, err := cli.loadContext("default")
	if err != nil {
		return 0, false, err
	}
	if inv.admission.registrationRepair {
		hostID, yardName, _ := strings.Cut(canonical, "/")
		localHostID, _, hostErr := configsync.ResolveHostID(base.Context.Paths.ConfigHome, base.Environment)
		if hostErr == nil && hostID != localHostID && domain.SafeName(hostID) && domain.SafeName(yardName) {
			cli.errorf("config repair-registration must run on the registration owner")
			return 2, true, nil
		}
	}
	readOnlyRoute := inv.admission.readOnlyRoute
	var results []owners.Result
	if readOnly && !request.Help && !(inv.core && inv.definition.Family == command.FamilyTestVMs && request.TestVMLogs) {
		results = cli.owners().AllForQueries(ctx, base, false)
	} else if readOnlyRoute {
		results = cli.owners().AllReadOnly(ctx, base, false)
	} else {
		results = cli.owners().All(ctx, base, false)
	}
	selected, _, selectErr := owners.SelectYards(results, canonical)
	if selectErr != nil {
		return 0, false, selectErr
	}
	if inv.core && inv.definition.Family == command.FamilyProject && errors.Is(selected[0].Err, ownerinventory.ErrIntegrity) {
		return 0, false, fmt.Errorf("resolve canonical project owner: %w", selected[0].Err)
	}
	hostID := selected[0].Inventory.HostID
	yardName := selected[0].Inventory.Yards[0].Name
	var routeName string
	var routeErr error
	if readOnlyRoute {
		routeName, _, routeErr = cli.owners().YardRouteReadOnly(ctx, base, hostID, yardName)
	} else {
		routeName, _, routeErr = cli.owners().YardRoute(ctx, base, hostID, yardName)
	}
	if routeErr != nil {
		return 0, false, routeErr
	}
	if dynamic, ok := cli.ownerRoutes.Yards[routeName]; ok {
		*loaded = dynamic
		return 0, false, nil
	}
	*loaded, err = cli.loadInventoryLoaded(routeName, base)
	return 0, false, err
}

// reportTargetRefusal renders a selected yard that does not load.
func (cli *CLI) reportTargetRefusal(inv *invocation, err error) {
	yard, definition := inv.yard, inv.definition
	operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
	if operatorHome == "" {
		operatorHome = cli.env["HOME"]
	}
	configHome, _ := config.ResolveConfigHome(operatorHome, cli.env)
	if inv.core && definition.Family == command.FamilyConfig && cli.activation == nil {
		action, argumentErr, loadErr := cli.collectConfigAuthoringRefusals(configHome, yard, inv.args, err)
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
		if definition.Family != command.FamilyConfig {
			next = nil
		}
		if retry := config.SourceAliasRepairRetry(configHome, yard, err); retry != "" {
			next = append([]string{retry}, next...)
		}
		for _, step := range next {
			cli.errorf("Next: %s", step)
		}
	}
	if inv.core {
		cli.recordSetupRefusal(definition, inv.request, inv.admission.readOnly, yard, "configuration_invalid", err)
	}
}

// scopeStage selects the teardown scope after context loading and decides
// its deferred release gate.
func (cli *CLI) scopeStage(inv *invocation) (int, bool) {
	if !inv.admission.teardownScope {
		return 0, false
	}
	arguments, err := cli.chooseTeardownScope(inv.target.loaded.Context, inv.args)
	if err != nil {
		cli.errorf("teardown: %v", err)
		if errors.Is(err, domain.ErrOperationDeclined) {
			return 1, true
		}
		return 2, true
	}
	inv.args = arguments
	inv.request = classify(inv.definition, inv.core, inv.args, inv.explicit)
	if inv.request.Full {
		if inv.fullTeardownHome == "" {
			inv.fullTeardownHome = inv.target.loaded.Context.Paths.DataHome
		}
		// The uninstall owns the audit directory among the trees it removes.
		// Only the refusal path writes, if the original generation survives.
		cli.setNoAudit()
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	} else if !cli.releaseTransitionChild {
		if code, done := cli.admitTeardownGate(inv.ctx, inv.yard, inv.args); done {
			return code, true
		}
	}
	return 0, false
}

// auditStage records the invocation in the audit log, once, at the point
// its dispatch commits to running.
func (cli *CLI) auditStage(inv *invocation, arguments []string, yard, remote string) {
	if !cli.noAudit() {
		cli.audit(inv.ctx, inv.name, arguments, yard, remote)
	}
}

func remoteEndpoint(yard domain.Context) string {
	if yard.AccessKind == domain.AccessRemote {
		return yard.OwnerEndpoint
	}
	return ""
}

// dispatchStage runs the invocation on its target: a prepared command, a
// forwarded remote invocation or the family's runner.
func (cli *CLI) dispatchStage(inv *invocation) int {
	ctx, definition, core, readOnly := inv.ctx, inv.definition, inv.core, inv.admission.readOnly
	loaded := inv.target.loaded
	assumeYes := inv.yes || cli.env["ASSUME_YES"] == "1"
	cli.ensureOperationID()
	if core && definition.Family == command.FamilyTestVMs && inv.request.TestVMLogs {
		orchestrator := cli.operationOrchestrator(
			cli.operationID(), loaded, nil, &definition,
		)
		plan, planErr := orchestrator.PlanAction(
			ctx, loaded.Context, definition.Name, domain.RemotePolicy(definition.Remote),
			"test-vms.logs", domain.ActionDelta{}, assumeYes,
		)
		if planErr != nil {
			cli.errorf("plan test-vms logs: %v", planErr)
			return 1
		}
		cli.auditStage(inv, inv.args, inv.yard, remoteEndpoint(loaded.Context))
		if plan.Target == domain.TargetRemoteOwner {
			return cli.forwardRemote(ctx, loaded.Context, definition.Name, inv.args)
		}
		return cli.runTestVMLogs(ctx, inv.args)
	}
	if inv.target.configSyncPending && loaded.Context.AccessKind == domain.AccessLocal {
		switch {
		case inv.admission.syncCheck:
			cli.errorf("config sync --check: interrupted transaction requires recovery by a normal config sync")
			return 1
		case inv.admission.syncStatus:
			return cli.runPendingConfigSyncStatus(ctx, inv.target.configSyncHome, grammar.ConfigSyncStatus(inv.args))
		default:
			if recoveryErr := resumeInterruptedConfigSync(inv.target.configSyncHome); recoveryErr != nil {
				cli.errorf("config sync recovery: %v", recoveryErr)
				return 1
			}
			var err error
			loaded, err = cli.loadContext(inv.yard)
			if err != nil {
				cli.errorf("%v", err)
				return 2
			}
			inv.target.loaded, inv.target.context = loaded, loaded.Context
		}
	}
	if core && !inv.request.Help {
		if definition.Family == command.FamilyUpdate && loaded.Context.AccessKind == domain.AccessRemote {
			// The owner must assess and confirm each update phase. A controller
			// prompt cannot become general --yes consent for a later owner plan.
			if assumeYes && !inv.request.AssumeYes {
				inv.args = append(slices.Clone(inv.args), "--yes")
			}
			cli.auditStage(inv, inv.args, inv.yard, loaded.Context.OwnerEndpoint)
			return cli.forwardRemote(ctx, loaded.Context, definition.Name, inv.args)
		}
		if behavior := coreBehavior(definition.Family); behavior.prepare != nil && directExact(loaded, definition, inv.args) {
			return cli.dispatchPrepared(inv, loaded, assumeYes)
		}
	}
	var projectRun *projects.Execution
	if !inv.request.Help {
		var err error
		projectRun, err = cli.prepareProjectExecution(
			ctx, loaded, definition, inv.args, inv.explicit, readOnly,
		)
		if err != nil {
			cli.errorf("prepare %s: %v", inv.name, err)
			var usage domain.UsageError
			if errors.As(err, &usage) {
				return 2
			}
			return 1
		}
	}
	if projectRun != nil {
		defer cli.projects().Abort(context.Background(), projectRun)
		loaded = projectRun.Loaded
		inv.target.loaded, inv.target.context = loaded, loaded.Context
		inv.args = projectRun.Arguments
		for key, value := range projectRun.Environment {
			cli.env[key] = value
		}
	}
	if inv.name != "_info" {
		cli.auditStage(inv, inv.args, inv.yard, remoteEndpoint(inv.target.context))
	}
	route, routeErr := application.Route(inv.target.context, domain.RemotePolicy(inv.target.plane))
	if routeErr != nil {
		if inv.target.plane == command.RemoteDeny {
			if inv.name == "ssh-agent" {
				cli.errorf("ssh-agent must run on the yard's owner host, where the key and terminal are available")
			} else {
				fmt.Fprintf(cli.options.Stderr, "%s is host-local — use sync or clone\n", inv.name)
			}
		} else {
			cli.errorf("route %s: %v", inv.name, routeErr)
		}
		return 1
	}
	releaseProject, projectErr := cli.projects().BeginMutation(ctx, projectRun)
	if projectErr != nil {
		cli.errorf("prepare %s: %v", inv.name, projectErr)
		return 1
	}
	defer func() {
		cli.projects().Abort(context.Background(), projectRun)
		releaseProject()
	}()
	if route == domain.TargetRemoteOwner {
		// The owner prints a link itself: an ordinary session returns none.
		if inv.profileResource && cli.resourceExactInvocation(inv.resource, inv.args) && !cli.resourceLinkInvocation(inv.resource, inv.args) {
			definition := resourceCommandDefinition(inv.resource)
			prepared, err := cli.prepareCommand(ctx, prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: inv.args, ExplicitYard: inv.explicit, ReadOnly: true})
			if err != nil {
				return cli.reportPreparationError(definition, err)
			}
			defer prepared.Close()
			return cli.runPreparedCommand(ctx, prepared, assumeYes)
		}
		if core && definition.Name == "keys" {
			return cli.runRemoteKeys(ctx, loaded, definition, inv.args)
		}
		return cli.forwardRemote(ctx, inv.target.context, inv.name, inv.args)
	}
	if core && definition.Family == command.FamilyLogs && inv.request.HostLogs {
		return cli.runHostLogs(inv.args)
	}
	if inv.admission.configSync {
		configSyncTarget, configSyncRouteErr := application.Route(
			inv.target.context, domain.RemoteOnOwner,
		)
		if configSyncRouteErr != nil {
			cli.errorf("route config sync: %v", configSyncRouteErr)
			return 1
		}
		if configSyncTarget == domain.TargetRemoteOwner {
			return cli.forwardRemote(ctx, inv.target.context, inv.name, inv.args)
		}
	}
	if inv.profileResource && !inv.core {
		return cli.runResourceCommand(ctx, loaded, inv.resource, inv.args, assumeYes)
	}
	if code, ran := cli.runFamily(inv, loaded, projectRun); ran {
		return code
	}
	cli.errorf("%v", unsupportedFamily(definition.Family))
	return 2
}

// directExact reports an invocation the direct CLI runs as a prepared command:
// credential and configuration authoring forms that are not exact keep their
// dedicated local paths.
func directExact(loaded config.Loaded, definition command.Definition, arguments []string) bool {
	switch definition.Family {
	case command.FamilyKeys:
		return grammar.KeysExact(definition, arguments)
	case command.FamilyConfig:
		return configExactInvocation(loaded, arguments)
	case command.FamilySSHAgent:
		// The terminal command owns key input and locks without the owner barrier.
		return false
	}
	return true
}

// dispatchPrepared prepares, confirms and executes the invocation, then
// publishes the yard state it changed.
func (cli *CLI) dispatchPrepared(inv *invocation, loaded config.Loaded, assumeYes bool) int {
	ctx, definition, readOnly := inv.ctx, inv.definition, inv.admission.readOnly
	defer cli.recordOutput(definition.Family, readOnly)()
	prepared, prepareErr := cli.prepareCommand(ctx, prepareCommandRequest{
		Loaded: loaded, Definition: definition, Arguments: inv.args,
		ExplicitYard: inv.explicit, ReadOnly: readOnly, Bootstrap: inv.target.bootstrap, InteractiveSetup: true,
		OnResolved: func(resolved config.Loaded, arguments []string) {
			cli.auditStage(inv, arguments, inv.yard, remoteEndpoint(resolved.Context))
		},
	})
	// Check forms do not publish state or record an update attempt.
	check := inv.request.CheckToken
	if prepareErr != nil {
		var usage domain.UsageError
		if definition.Family == command.FamilyUpdate && !check && !inv.request.Help && !errors.As(prepareErr, &usage) {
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
				ctx, inv.args, operationID, "prepare", status, code, execution,
			); historyErr != nil {
				cli.errorf("update history: %v", historyErr)
			}
		}
		cli.recordSetupRefusal(definition, inv.request, readOnly, loaded.Context.YardName, "preparation_failed", prepareErr)
		exit := cli.reportPreparationError(definition, prepareErr)
		if !readOnly && !check {
			cli.publishAfterCommand(ctx, definition, loaded, inv.args)
		}
		return exit
	}
	defer prepared.Close()
	exit := cli.runPreparedCommand(ctx, prepared, assumeYes)
	if cli.runOutput != nil && cli.runOutput.failed != "" {
		cli.errorf("the output of this run is kept; to read it, run: %s logs --runs %s", cli.options.Program, cli.runOutput.failed)
	}
	if !readOnly && !check {
		cli.publishAfterCommand(ctx, definition, prepared.Loaded, inv.args)
	}
	return exit
}
