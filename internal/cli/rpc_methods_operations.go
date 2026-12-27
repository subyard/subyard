package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
)

func (handler *rpcHandler) prepareKeys(ctx context.Context, call rpc.Call) (any, error) {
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
		ctx, definition.Arg0, grammar.WithoutConsent(params.Arguments),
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
}

func (handler *rpcHandler) planOperation(ctx context.Context, call rpc.Call) (any, error) {
	handler.pruneExpiredPlans()
	var params struct {
		Command    string                     `json:"command"`
		Arguments  []string                   `json:"arguments"`
		Exact      bool                       `json:"exact,omitempty"`
		Source     *projects.CopyDescriptor   `json:"source,omitempty"`
		Export     *projects.ExportDescriptor `json:"export,omitempty"`
		StepSchema int                        `json:"stepSchema,omitempty"`
		TargetYard *string                    `json:"targetYard,omitempty"`
	}
	if err := decodeRPCParams(call.Params, &params); err != nil {
		if handler.stream != nil { // The decoder quotes its input, which may be a misplaced value.
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "plan takes command, arguments, exact and stepSchema"}
		}
		return nil, err
	}
	if err := handler.requireActiveRelease(); err != nil {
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
			err != nil || request.Profile == "" {
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "targetYard requires exact init with a profile and a safe non-default yard name"}
		}
	}
	definition, core, fault := handler.admitPlanForm(params.Command, params.Arguments, params.Exact)
	if fault != nil {
		return nil, fault
	}
	var err error
	operationCLI := handler.cli.rpcOperation(call.OperationID)
	operationCLI.recordOutput(definition.Family, false, false)
	operationLoaded := handler.loaded
	var bootstrap *setup.Draft
	if definition.Family == command.FamilyTestVMs || operationCLI.declaredServiceCommand(definition) {
		target, selectionErr := operationCLI.selectServiceInvocation(ctx, definition, params.Arguments)
		if selectionErr != nil {
			return nil, preparationRPCError(definition, selectionErr)
		}
		if target.remote != nil {
			return nil, &rpc.Error{Code: rpc.CodeRemoteOwnerRequired, Message: "request the service operation on its owner host"}
		}
		operationCLI.serviceSelection = target.selection
		yard := target.yard
		params.Arguments = target.arguments
		if domain.SafeName(yard) {
			noteRPCYard(ctx, domain.Context{YardName: yard})
		}
		if definition.Family == command.FamilyService {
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
	// The operation's payload passes the grammar like a command line.
	request := classify(definition, core, params.Arguments, true)
	if definition.Family == command.FamilyUpdate && request.ReadOnlyVerb || request.Attempt == domain.VerbMigrateCheck {
		return nil, &rpc.Error{Code: rpc.CodeCommandNotMutating, Message: params.Command +
			" --check is read-only and has no operation plan; query " + rpc.MethodReleaseReadiness + " for the installed release, or plan update to inspect a newer one"}
	}
	if params.TargetYard != nil {
		// Reload from original command inputs, never inherited settings of the
		// session yard. Native init owns preset validation and registration.
		operationCLI.env = maps.Clone(handler.cli.baseEnv)
		operationCLI.setOperationID(call.OperationID)
		operationCLI.setYardExplicit()
		noteRPCYard(ctx, domain.Context{YardName: *params.TargetYard})
		operationLoaded, bootstrap, err = operationCLI.loadInitContext(*params.TargetYard, true, params.Arguments)
		if err != nil {
			operationCLI.recordSetupRefusal(definition, request, false, *params.TargetYard, "configuration_invalid", err)
			return nil, preparationRPCError(definition, err)
		}
		noteRPCYard(ctx, operationLoaded.Context)
		if operationLoaded.Context.Paths.ConfigHome != handler.loaded.Context.Paths.ConfigHome {
			return nil, &rpc.Error{Code: rpc.CodeOwnerContextChanged, Message: "bootstrap owner context changed; reconnect before planning"}
		}
	}
	if fault := operationCLI.admitRPCOperation(ctx, operationLoaded, definition, request, false); fault != nil {
		return nil, handler.offerRepairs(fault)
	}
	var prepared *preparedCommand
	if params.Source != nil {
		prepared, err = operationCLI.prepareOwnerProjectCopy(ctx, handler.loaded, *params.Source)
	} else if params.Export != nil {
		prepared, err = operationCLI.prepareOwnerProjectExport(ctx, handler.loaded, *params.Export)
	} else {
		prepared, err = operationCLI.prepareCommand(settings.WithoutPrompts(ctx), prepareCommandRequest{
			Loaded: operationLoaded, Definition: definition, Arguments: params.Arguments,
			ExplicitYard: true, ReadOnly: params.Exact, Bootstrap: bootstrap, StatePrivilege: true, Input: handler.input,
		})
	}
	if err != nil {
		// Clients plan setup exactly, so a refused plan is a refused attempt.
		operationCLI.recordSetupRefusal(definition, request, false, operationLoaded.Context.YardName, "preparation_failed", err)
		return nil, handler.planRefusal(definition, err)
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
			handler.exactPlans = make(map[string]appoperation.ExactPlan)
		}
		exact := bindExactOperationPlan(prepared, handler.now())
		handler.exactPlans[plan.OperationID] = exact
		return exact, nil
	}
	return plan, nil
}

func (handler *rpcHandler) executeOperation(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
	var params struct {
		Confirmed  bool            `json:"confirmed"`
		Digest     string          `json:"digest,omitempty"`
		InputBytes json.RawMessage `json:"inputBytes,omitempty"`
	}
	if err := decodeRPCParams(call.Params, &params); err != nil {
		return nil, err
	}
	if params.InputBytes != nil && handler.stream == nil {
		return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "inputBytes belongs to yard rpc --protected-input or " + rootPasswordForm}
	}
	if !params.Confirmed {
		return nil, &rpc.Error{Code: rpc.CodeConfirmationRequired, Message: "execute requires confirmed=true"}
	}
	if err := handler.requireActiveRelease(); err != nil {
		return nil, err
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
	} else if params.Digest != "" || planned.Definition.Family == command.FamilyIntegration {
		return nil, &rpc.Error{Code: rpc.CodeExactPlanRequired, Message: "no exact plan is bound to this operation"}
	}
	var history *releaseHistoryToken
	if handler.stream != nil {
		// The client may send the value long after the admission, so Execute
		// compares the history read before it under the owner barrier.
		var err error
		if history, err = planned.CLI.readReleaseHistory(); err != nil {
			return nil, operationRPCError(rpcMutationGateFailedCode, err)
		}
	}
	planAdmission := planned.gateAdmission()
	planned.CLI.gateAdmitted = planAdmission
	if fault := planned.CLI.admitRPCOperation(ctx, planned.Loaded, planned.Definition, classify(planned.Definition, rpcCoreDefinition(planned.CLI, planned.Definition), planned.Arguments, true), true); fault != nil {
		return nil, handler.offerRepairs(fault)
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
	if handler.stream != nil {
		// A repair inspects the release again in Execute, which a process that
		// holds a value cannot do. No operation that reads one is a repair.
		repair := planned.gateRecord.repair() || planned.gatePlanned != nil
		if repair && handler.input != nil {
			return nil, operationRPCError(rpcMutationGateFailedCode, errors.New("the release needs repair first; run yard migrate --check"))
		}
		if history != nil && !repair {
			planned.gatePlanned = &gateAdmission{history: *history}
		}
		if err := handler.stream.obtain(); err != nil {
			return nil, err
		}
	}
	orchestrator := planned.CLI.operationOrchestrator(
		call.OperationID, planned.Loaded, rpcOperationEvents{emit: emit}, &planned.Definition,
	)
	plan, err := planned.Confirm(ctx, orchestrator, true)
	if err != nil {
		return nil, operationRPCError(rpc.CodeConfirmationFailed, err)
	}
	planned.sessionRelease = handler.requireActiveRelease
	defer handler.cli.rootSession.execute(ctx, planned.CLI)()
	result, err := planned.Execute(ctx, orchestrator, planned.CLI.options.Stderr)
	// Execute recorded the change under the barrier; refresh in the background.
	handler.cli.readiness().RefreshRecorded()
	if err != nil {
		var pending *activationRepairRequiredError
		if errors.As(err, &pending) {
			// One RPC execution authorizes one plan, even when the original
			// invocation included --yes. The controller must prepare again.
			return nil, operationRPCError(rpcTransitionRequiredCode, err)
		}
		var commitErr *appoperation.CommitError
		if errors.As(err, &commitErr) {
			return nil, &rpc.Error{Code: rpc.CodeStateCommitFailed, Message: err.Error()}
		}
		if errors.Is(err, domain.ErrPlanStale) || errors.Is(err, domain.ErrActionPolicyInvalid) ||
			domain.ActionPolicyErrorClass(err) == domain.ActionPolicyInvalid {
			return nil, operationRPCError(rpc.CodeOperationFailed, err)
		}
		if data, ok := rootRefusalData(err); ok {
			return nil, rpc.RefusalError(rpc.CodeOperationFailed, err.Error(), data)
		}
		if errors.Is(err, domain.ErrYardSSHActive) {
			return nil, handler.yardSSHActiveError(ctx, planned.Loaded, err)
		}
		return nil, err
	}
	if result.Status != "ok" {
		return nil, &rpc.Error{Code: rpc.CodeAdapterFailed, Message: result.ErrorCode}
	}
	if planned.Project != nil && planned.Project.OwnerTransfer() {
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

	return map[string]any{"plan": plan, "result": handler.cli.withFollowUps(result)}, nil
}

func (handler *rpcHandler) finalizeProjectCopy(ctx context.Context, call rpc.Call) (any, error) {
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
	result, err := copy.prepared.CLI.projects().FinalizeOwnerTransfer(ctx, copy.prepared.Project, copy.prepared.Plan.OperationID)
	handler.cli.readiness().Record(ctx, copy.prepared.Loaded.Context)
	if err != nil {
		return nil, operationRPCError(rpc.CodeProjectCopyFailed, err)
	}
	return map[string]any{"plan": copy.prepared.Plan, "result": result}, nil
}

func (handler *rpcHandler) discardOperation(ctx context.Context, call rpc.Call) (any, error) {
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
		handler.cli.readiness().Record(ctx, prepared.Loaded.Context)
	}
	if err != nil {
		return nil, operationRPCError(rpc.CodePlanCleanupFailed, err)
	}
	return map[string]any{"operationId": call.OperationID, "discarded": true}, nil
}

func (handler *rpcHandler) routeOperation(call rpc.Call) (any, error) {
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
}

// rpcCoreDefinition reports a definition the plan took from the command
// manifest rather than from a profile resource.
func rpcCoreDefinition(cli *CLI, definition command.Definition) bool {
	_, core := cli.manifest.Lookup(definition.Name)
	return core
}
