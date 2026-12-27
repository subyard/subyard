package cli

import (
	"context"
	"strings"

	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
)

// admitPlanForm decides whether this session plans a command form at all, from
// the command, its arguments and the session only. operation.plan and every
// offered repair share it, so no repair names a form the engine refuses.
func (handler *rpcHandler) admitPlanForm(name string, arguments []string, exact bool) (definition command.Definition, core bool, fault *rpc.Error) {
	refuse := func(code rpc.ErrorCode, message string) (command.Definition, bool, *rpc.Error) {
		return command.Definition{}, false, &rpc.Error{Code: code, Message: message}
	}
	definition, core = handler.cli.manifest.Lookup(name)
	resource, found := handler.cli.resources.Lookup(name)
	if !core && found {
		// A profile resource verb is classified like the CLI classifies it: no
		// core family. Only the arguments, help and check tokens are read here.
		definition = resourceCommandDefinition(resource)
	}
	if !core && !found || definition.Visibility != command.VisibilityPublic {
		return refuse(rpc.CodeCommandNotFound, name)
	}
	if handler.ownerServicesOnly && !handler.cli.declaredServiceCommand(definition) {
		return refuse(rpc.CodeOwnerConfigurationInvalid, "workspace configuration is unavailable; only declared owner service operations are supported")
	}
	if definition.Effect != command.EffectMutate {
		return refuse(rpc.CodeCommandNotMutating, name)
	}
	link := !core && handler.cli.resourceLinkInvocation(resource, arguments)
	if handler.input != nil {
		if !grammar.KeysInput(definition, arguments) && !grammar.ProfileInput(definition, arguments) && !link {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, protectedInputForms)
		}
		if !exact {
			return refuse(rpc.CodeExactPlanRequired, "protected input requires operation-exact-plan-v1")
		}
	}
	switch definition.Family {
	case command.FamilyProfile:
		if handler.input == nil && grammar.ProfileInput(definition, arguments) {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, "this form reads a value: "+protectedInputForms)
		}
	case command.FamilyKeys:
		if handler.input == nil && grammar.KeysInput(definition, arguments) {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, "this form reads a value: "+protectedInputForms)
		}
		if handler.input == nil && !grammar.KeysExact(definition, arguments) && !grammar.KeysOwnerFile(definition, arguments) {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, "credentials require dedicated owner-local transport")
		}
	case command.FamilyConfig:
		if !configExactInvocation(handler.loaded, arguments) {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, "configuration authoring requires dedicated owner-local transport")
		}
	case command.FamilyResourceVerb:
		if !found || !handler.cli.resourceExactInvocation(resource, arguments) {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, "resource requires dedicated transport")
		}
		if handler.input == nil && link {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, "this form returns a link: "+protectedInputForms)
		}
	case command.FamilySSHAgent:
		if !sshAgentLock(arguments) {
			return refuse(rpc.CodeInteractiveOrPayloadCommand, name)
		}
	case command.FamilyIntegration:
		if !exact {
			return refuse(rpc.CodeExactPlanRequired, "integration requires operation-exact-plan-v1")
		}
	}
	if exact && handler.loaded.Context.AccessKind == domain.AccessRemote {
		return refuse(rpc.CodeRemoteOwnerRequired, "request the exact plan on the owner host")
	}
	if behavior := coreBehavior(definition.Family); behavior.prepare == nil || behavior.nonRPCReason != "" {
		return refuse(rpc.CodeInteractiveOrPayloadCommand, name)
	}
	return definition, core, nil
}

// repair turns the words of a command into the repair a client may plan in a
// session on yard. It is nil for a command that only reads and for a form that
// session refuses.
func (handler *rpcHandler) repair(yard string, words []string) *rpc.Repair {
	if len(words) == 0 {
		return nil
	}
	session := handler
	if yard != "" && yard != handler.loaded.Context.YardName {
		loaded, err := handler.cli.loadInventoryLoaded(yard, handler.loaded)
		if err != nil {
			return nil
		}
		session = &rpcHandler{cli: handler.cli, loaded: loaded}
	}
	definition, core, fault := session.admitPlanForm(words[0], words[1:], true)
	if fault != nil {
		return nil
	}
	// The grammar calls ssh-agent lock a read because it skips the release gate.
	request := classify(definition, core, words[1:], true)
	if request.Help || request.CheckToken || request.ReadOnlyVerb && definition.Family != command.FamilySSHAgent {
		return nil
	}
	repair := &rpc.Repair{Command: words[0], Arguments: append([]string{}, words[1:]...)}
	if definition.Family != command.FamilyUpdate && definition.Family != command.FamilyCurrentMigration {
		repair.Yard = session.loaded.Context.YardName
	}
	return repair
}

// offerRepairs adds the repair of every recovery action in a refusal this
// session built itself.
func (handler *rpcHandler) offerRepairs(fault *rpc.Error) *rpc.Error {
	data, ok := rpc.DecodeErrorData(fault)
	if !ok {
		return fault
	}
	for index, refusal := range data.Refusals {
		if refusal.Action == nil {
			continue
		}
		if action, err := domain.ParseAction(refusal.Action.Command); err == nil {
			words := strings.Fields(domain.RenderAction(domain.Action{Verb: action.Verb, Version: action.Version}))
			data.Refusals[index].Repair = handler.repair(action.Yard, words[1:])
		}
	}
	return rpc.RefusalError(fault.Code, fault.Message, data)
}

// yardSSHActiveError is the typed refusal of a stop with an open SSH
// connection. Revoking an active key grant closes the connection that grant
// holds; any other connection belongs to an application on some computer.
func (handler *rpcHandler) yardSSHActiveError(ctx context.Context, loaded config.Loaded, err error) *rpc.Error {
	refusal := rpc.Refusal{Source: rpc.RefusalSourceHost, Code: rpc.HostRefusalYardSshActive,
		Text: "An SSH connection into the yard is still active.", Next: "close remote clients and shells, then retry"}
	if status := handler.cli.sshAgentStatus(ctx, loaded.Context); status != nil && status.State != "locked" {
		refusal.Repair = handler.repair(loaded.Context.YardName, []string{"ssh-agent", "lock"})
	}
	return rpc.RefusalError(rpc.CodeOperationFailed, err.Error(), rpc.ErrorData{Refusals: []rpc.Refusal{refusal}})
}
