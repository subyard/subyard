package cli

import (
	"errors"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
)

// planRefusal adds Git server and checkout refusals to preparation errors.
func (handler *rpcHandler) planRefusal(definition command.Definition, err error) error {
	failure := preparationRPCError(definition, err)
	var fault *rpc.Error
	if !errors.As(failure, &fault) {
		return failure
	}
	var git settings.GitRefusal
	if errors.As(err, &git) {
		refusal := rpc.Refusal{Source: rpc.RefusalSourceHost, Code: "config-git-" + git.Class}
		switch git.Class {
		case "network":
			refusal.Text = "The configuration Git server is unreachable."
			refusal.Next = "Check the owner host's network connection to the Git server, then retry."
		case "auth":
			refusal.Text = "The configuration Git server rejected authentication."
			refusal.Next = "Check Git credentials and repository access on the owner host, or unlock the SSH key in its agent, then retry."
		case "key-locked":
			refusal.Text = "The SSH agent refused to use the key for the configuration Git server."
			refusal.Next = "Unlock or confirm the key in the owner host's SSH agent, then retry."
		case "host-key":
			refusal.Text = "The configuration Git server's SSH host key could not be verified."
			refusal.Next = "Verify the host key with the server administrator and update the owner host's known hosts, then retry."
		}
		data, _ := rpc.DecodeErrorData(fault)
		var collected *domain.Refusals
		data.Incomplete = data.Incomplete || errors.As(err, &collected)
		data.Refusals = append(data.Refusals, refusal)
		return rpc.RefusalError(fault.Code, fault.Message, data)
	}
	var refusal settings.CheckoutRefusal
	if !errors.As(err, &refusal) {
		return failure
	}
	return rpc.RefusalError(fault.Code, fault.Message, rpc.ErrorData{Refusals: []rpc.Refusal{{
		Source: rpc.RefusalSourceHost, Code: refusal.Code, Text: refusal.Text,
		Next:   "publish or discard the local changes with Git, or run yard config sync pull --set-aside to keep them under a local name and take the shared version",
		Repair: handler.repair(handler.loaded.Context.YardName, []string{"config", "sync", "pull", "--set-aside"}),
	}}})
}
