package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// Command admission is the single owner of per-invocation command policy: whether an
// invocation only reads, how it passes the release mutation gate, which early dispatch
// precedes the gate and which bounded recovery may replace a blocked gate. It is a pure
// function of the family's Traits and the grammar's Request; the manifest supplies the
// command-level effect.

// gatePolicy is how an invocation passes the release mutation gate before dispatch.
type gatePolicy int

const (
	// gateRequired consults the gate before dispatch.
	gateRequired gatePolicy = iota
	// gateSkipRead admits readers without consulting the gate.
	gateSkipRead
	// gateSkipRegistrationRepair admits config repair-registration, which owns its guards.
	gateSkipRegistrationRepair
	// gateHandlerOwned admits update, which inspects and recovers the release itself.
	gateHandlerOwned
	// gateAfterScope defers the gate to teardown scope selection; full uninstall
	// uses its own ownership and cleanup guards without requiring migrations.
	gateAfterScope
)

// invocationAdmission is the classified policy of one parsed invocation.
type invocationAdmission struct {
	family             command.Family // core family; none for profile resources
	readOnly           bool
	registrationRepair bool
	gate               gatePolicy
	// Fallback repairs tried, in order, when the gate remains blocked.
	completedScalarAuthoring  bool
	activationSelectionRepair bool
	early                     grammar.Early
	earlyArguments            []string
	// teardownScope selects the teardown scope after context loading.
	teardownScope bool
	// Owner inventory transaction and local HostID rename recovery before dispatch.
	ownerRecovery bool
	// Remote canonical selectors resolve through read-only owner inventory routes.
	readOnlyRoute bool
	configSync    bool
	syncCheck     bool
	syncStatus    bool
	// name is the core command name the release gate decides by.
	name string
}

// grammarLeaves are the reader classifications whose parsers stay with their handlers.
var grammarLeaves = grammar.Leaves{SSHAgentReader: func(arguments []string) bool {
	invocation, err := parseSSHAgentArguments(arguments)
	return err != nil || invocation.verb != "unlock" || invocation.help
}}

// classify reads one invocation with the command grammar; a profile
// resource has no core family.
func classify(definition command.Definition, core bool, arguments []string, explicit bool) grammar.Request {
	if !core {
		return grammar.Request{Args: arguments, Help: grammar.HelpRequested(arguments), AssumeYes: grammar.AssumeYes(arguments),
			CheckToken: grammar.CheckToken(arguments), HostLogs: grammar.HostLogs(arguments), TestVMLogs: grammar.TestVMLogs(arguments)}
	}
	return grammar.Classify(definition, arguments, explicit, grammarLeaves)
}

// admission classifies one invocation after its command lookup and owner service selection.
// It is pure: no observation, audit or state change happens here.
func (cli *CLI) admission(
	definition command.Definition,
	core bool,
	resourceDefinition resource.Definition,
	profileResource bool,
	request grammar.Request,
) invocationAdmission {
	var result invocationAdmission
	traits := command.Traits{}
	if core {
		result.family = definition.Family
		traits = definition.Family.Traits()
	}
	switch {
	case core && traits.ReadOnlyOnly:
		result.readOnly = request.ReadOnlyVerb
	case core:
		result.readOnly = request.Help || definition.Effect == command.EffectRead || request.ReadOnlyVerb
	case profileResource:
		invocation, err := grammar.ParseResource(request.Args)
		result.readOnly = err == nil && (invocation.Help ||
			cli.resources.VerbReadOnly(resourceDefinition.Command, invocation.Verb))
	}
	if core && definition.Family == command.FamilyConfig {
		result.registrationRepair = request.RegistrationRepair
		result.configSync, result.syncCheck, result.syncStatus = request.ConfigSync, request.SyncCheck, request.SyncStatus
	}

	switch {
	case result.readOnly:
		result.gate = gateSkipRead
	case result.registrationRepair:
		result.gate = gateSkipRegistrationRepair
	case core && traits.Gate == command.GateHandlerOwned:
		result.gate = gateHandlerOwned
	case core && request.CleanupHard:
		// The handler owns independent preservation/ownership admission for both
		// first recovery of a broken old migration and its durable journal resume.
		result.gate = gateHandlerOwned
	case core && traits.Gate == command.GateAfterScope:
		result.gate = gateAfterScope
	default:
		result.gate = gateRequired
	}
	if result.gate == gateRequired && core {
		result.completedScalarAuthoring = definition.Family == command.FamilyConfig
		result.activationSelectionRepair = true
	}

	if core {
		result.name = definition.Name
	}
	result.teardownScope = core && traits.Gate == command.GateAfterScope && !request.Help
	result.ownerRecovery = !result.readOnly && !result.registrationRepair && !(core && traits.OwnsRecovery)
	result.readOnlyRoute = result.readOnly || result.registrationRepair || (core && traits.ReadOnlyRoute)
	if core {
		result.early, result.earlyArguments = request.Early, request.EarlyArgs
	}
	return result
}

// admitReleaseGate consults the release mutation gate for an invocation that requires it.
// A non-ready gate admits by the selected yard, or a fallback repair completes the
// invocation. When done is true, Run returns code without dispatch.
func (cli *CLI) admitReleaseGate(
	ctx context.Context,
	yard string,
	admission invocationAdmission,
	resourceDefinition resource.Definition,
	arguments []string,
	yes bool,
) (code int, done bool) {
	request := gateRequest{yard: yard, family: admission.family, name: admission.name, arguments: arguments,
		definition: resourceDefinition, profileResource: admission.family == command.FamilyNone}
	admitted, outcome, gateInspection, refusal, scoped, gateErr := cli.admitGate(ctx, request, func() (*releasetransition.Outcome, *releasetransition.Inspection, error) {
		return cli.inspectCommandMutationGate(ctx, yard, admission.family, arguments)
	})
	if gateErr != nil {
		cli.errorf("inspect release transition: %v", gateErr)
		return 1, true
	}
	if admitted != nil {
		cli.gateAdmitted = admitted
		return 0, false
	}
	if scoped {
		cli.writeYardGateRefusal(refusal)
		return 1, true
	}
	// The fallback repairs own their completed-history permits. A gate that met
	// an owner writer asks for a retry: no repair applies to it.
	cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	if outcome.Code == releasetransition.CodePlanStale && outcome.Message == releaseruntime.ReleaseStateChanging {
		cli.writeMutationGateRefusal(outcome, gateInspection)
		return 1, true
	}
	if admission.completedScalarAuthoring {
		if handled, code := cli.runCompletedConfigScalarAuthoring(ctx, yard, arguments, yes, *outcome, gateInspection); handled {
			return code, true
		}
	}
	if admission.activationSelectionRepair {
		if handled, code := cli.runActivationSelectionRepair(ctx, yard, admission.family, arguments, yes, *outcome, gateInspection); handled {
			return code, true
		}
	}
	cli.writeMutationGateRefusal(outcome, gateInspection)
	return 1, true
}

// writeMutationGateRefusal renders a host-wide refusal as text: the release
// state, one deduplicated cause and one next step. RPC keeps the structured
// outcome; migrate --check reports every finding.
func (cli *CLI) writeMutationGateRefusal(outcome *releasetransition.Outcome, inspection *releasetransition.Inspection) {
	fmt.Fprint(cli.options.Stderr, mutationGateRefusalText(outcome, inspection))
}

func (cli *CLI) writeYardGateRefusal(refusal error) {
	for _, line := range strings.Split(refusal.Error(), "\n") {
		cli.errorf("%s", line)
	}
}

func mutationGateRefusalText(outcome *releasetransition.Outcome, inspection *releasetransition.Inspection) string {
	public := publicInspectedMutationGateOutcome(outcome, inspection)
	causes := []string{}
	retry := public.Action
	for _, blocker := range public.Blockers {
		if !slices.Contains(causes, blocker.Message) {
			causes = append(causes, blocker.Message)
		}
		if retry == "" {
			retry = blocker.Retry
		}
	}
	if len(causes) == 0 && public.Message != "" {
		causes = append(causes, public.Message)
	}
	var text strings.Builder
	transaction := ""
	if public.Transaction != nil {
		transaction = ", transaction " + string(*public.Transaction)
	}
	fmt.Fprintf(&text, "%s release %s (%s): active %s, target %s%s; this command is not run\n",
		mutationGateRefusalPrefix, public.Status, public.Code, firstNonempty(string(public.Active), "unknown"), firstNonempty(string(public.Target), "unknown"), transaction)
	if len(causes) != 0 {
		cause := causes[0]
		if len(causes) > 1 {
			cause += fmt.Sprintf(" (and %d more; yard migrate --check)", len(causes)-1)
		}
		fmt.Fprintf(&text, "yard: cause: %s\n", cause)
	}
	if retry != "" {
		fmt.Fprintf(&text, "yard: next: %s\n", retry)
	}
	return text.String()
}

// mutationGateRefusalPrefix opens every gate refusal on stderr.
const mutationGateRefusalPrefix = "yard: release gate:"

// admitTeardownGate consults the deferred teardown gate after scope selection.
func (cli *CLI) admitTeardownGate(ctx context.Context, yard string, arguments []string) (int, bool) {
	request := gateRequest{yard: yard, family: command.FamilyTeardown, name: "teardown", arguments: arguments}
	admitted, outcome, gateInspection, refusal, scoped, gateErr := cli.admitGate(ctx, request, func() (*releasetransition.Outcome, *releasetransition.Inspection, error) {
		return cli.inspectMutationGateInspection(ctx, yard)
	})
	switch {
	case gateErr != nil:
		cli.errorf("inspect release transition: %v", gateErr)
		return 1, true
	case admitted != nil:
		cli.gateAdmitted = admitted
		return 0, false
	case scoped:
		cli.writeYardGateRefusal(refusal)
		return 1, true
	}
	cli.writeMutationGateRefusal(outcome, gateInspection)
	return 1, true
}

// admitTeardownInvocation is teardown pre-admission, before service selection: argument
// validation, local-only full uninstall, resume of a pending full uninstall store and the
// reset-config registration fallback. When done is true, Run returns code without dispatch.
func (cli *CLI) admitTeardownInvocation(ctx context.Context, definition command.Definition, core bool, yard string, arguments []string) (code int, done bool) {
	if !core || definition.Family != command.FamilyTeardown || grammar.HelpRequested(arguments) {
		return 0, false
	}
	execution, err := prepareTeardownExecution(arguments)
	if err != nil {
		cli.errorf("%v", err)
		return 2, true
	}
	if execution.full && strings.Contains(yard, "/") {
		cli.errorf("--full must run locally on the owner host; remote selectors do not authorize host uninstall")
		return 2, true
	}
	if execution.full {
		home := firstNonempty(cli.env["SUBYARD_HOME"], filepath.Join(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), ".subyard"))
		if root := runtimeRootForRepository(cli.options.RepositoryRoot, ""); root != "" {
			if own, readErr := uninstall.ReadInstallationFile(filepath.Join(root, uninstall.ManifestName), "", uint32(os.Getuid())); readErr == nil {
				home = own.DataHome
			}
		}
		directory := home + ".uninstall"
		if _, statErr := os.Lstat(directory); statErr == nil {
			retry := []string{directory}
			if execution.assumeYes || cli.env["ASSUME_YES"] == "1" {
				retry = append(retry, "--yes")
			}
			cli.gateAdmitted = &gateAdmission{kind: admissionExempt} // the recovery owns its admission
			if code, noStore := cli.runFullTeardownRecovery(ctx, retry); !noStore {
				return code, true
			}
			cli.gateAdmitted = nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			cli.errorf("full uninstall recovery inventory: %v", statErr)
			return 1, true
		}
	}
	cli.allowResetYard = cli.allowResetYard || execution.resetConfig
	return 0, false
}

// admitRPCOperation is the admission of operation.plan and, on its retained CLI,
// operation.execute: hard-cleanup and developer-identity recovery, then the release gate,
// which release recovery commands and recovered operations skip. A non-ready gate admits
// by the selected yard as for the direct CLI. Execute decides again. A repair admitted at
// plan keeps its admission, whose history and source binding must still hold at execute;
// otherwise the execute-time admission is the one of record. Execute rechecks a repair
// admission after the owner barrier.
func (cli *CLI) admitRPCOperation(ctx context.Context, loaded config.Loaded, definition command.Definition, arguments []string, execute bool) *rpc.Error {
	yard := loaded.Context.YardName
	cleanupRecovery := false
	if definition.Family == command.FamilyCleanup {
		_, err := cli.boundHardCleanupRecovery(ctx, loaded, arguments)
		cleanupRecovery, _ = cleanupMode(arguments)
		if err != nil {
			return operationRPCError(rpc.CodeCleanupRecoveryFailed, err)
		}
	}
	identityRecovery, err := cli.admitDeveloperIdentity(ctx, yard, definition.Family, arguments)
	if err != nil {
		return operationRPCError(rpc.CodeIdentityRecoveryFailed, err)
	}
	if definition.Family == command.FamilyUpdate || definition.Family == command.FamilyCurrentMigration || cleanupRecovery || identityRecovery {
		cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
		return nil
	}
	planned := cli.gateAdmitted
	cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	admitted, outcome, gateInspection, _, _, err := cli.admitGate(ctx, cli.rpcGateRequest(yard, definition, arguments), func() (*releasetransition.Outcome, *releasetransition.Inspection, error) {
		return cli.inspectCommandMutationGate(ctx, yard, definition.Family, arguments)
	})
	if err != nil {
		return operationRPCError(rpcMutationGateFailedCode, err)
	}
	// The execute-time admission is the one of record. A plan made under a
	// repair still requires the history and installed source it was made on,
	// as the direct CLI requires after its prompt.
	if execute && planned.repair() {
		if fault := cli.plannedRepairCurrent(ctx, planned); fault != nil {
			return fault
		}
	}
	if admitted == nil {
		return mutationGateRPCError(outcome, gateInspection)
	}
	cli.gateAdmitted = admitted
	return nil
}

// plannedRepairCurrent refuses early an RPC execution whose release history
// or installed source changed since the repair admission of its plan;
// Execute compares them again under the owner barrier.
func (cli *CLI) plannedRepairCurrent(ctx context.Context, planned *gateAdmission) *rpc.Error {
	if err := planned.bindingCurrent(ctx, cli); err != nil {
		return operationRPCError(rpcMutationGateFailedCode, err)
	}
	return nil
}
