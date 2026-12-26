package cli

import (
	"context"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/state"
)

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

func (handler *rpcHandler) integrationStatus(ctx context.Context, call rpc.Call) (any, error) {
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
}

func (handler *rpcHandler) ownerInventory(ctx context.Context, call rpc.Call) (any, error) {
	if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
		return nil, err
	}
	inventory, err := handler.cli.rpcOperation(call.OperationID).owners().InventoryServed(ctx, handler.loaded)
	if err != nil {
		return nil, &rpc.Error{Code: rpc.CodeOwnerInventoryFailed, Message: err.Error()}
	}
	return inventory, nil
}

func (handler *rpcHandler) yardStatus(ctx context.Context, call rpc.Call) (any, error) {
	if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
		return nil, err
	}
	status, err := handler.status(ctx)
	if call.Method == rpc.MethodYardStatus {
		status = handler.cli.legacyDashboardStatus(status)
	}
	return status, err
}

func (handler *rpcHandler) incusEvents(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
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
}

func (handler *rpcHandler) systemSnapshot(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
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
}

func (handler *rpcHandler) systemPing(call rpc.Call, emit rpc.Emit) (any, error) {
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
	store, err := state.OpenProjectsReadOnly(handler.loaded.Context.Paths.StateDir)
	if err != nil {
		return rpcProjectList{}, err
	}
	inventory := application.ProjectInventory{Store: store}
	records, observation, err := inventory.Read(ctx, handler.loaded.Context, live)
	return rpcProjectList{Projects: records, Observation: observation}, err
}

func (handler *rpcHandler) status(ctx context.Context) (domain.YardStatus, error) {
	return handler.cli.statusReader().Read(ctx, handler.loaded.Context, func() ports.StatusFactsReader {
		return handler.cli.statusFacts(handler.loaded, handler.cli.options.Program)
	})
}

func (handler *rpcHandler) credentials() ports.CredentialMetadataReader {
	if handler.cli.options.Credentials != nil {
		return handler.cli.options.Credentials
	}
	root := handler.loaded.Environment["SUBYARD_KEYS_ROOT"]
	if root == "" {
		root = filepath.Join(handler.loaded.Context.Paths.ConfigHome, "keys")
	}
	return handler.cli.native().CredentialMetadata(root)
}

func (handler *rpcHandler) credentialStatus(ctx context.Context) (domain.CredentialStatus, error) {
	reader := handler.credentials()
	if statusReader, ok := reader.(ports.CredentialStatusReader); ok {
		status, err := statusReader.ReadCredentialStatus(ctx)
		if err == nil {
			handler.ownerQueries().NamePeerHosts(status.Peers)
		}
		return status, err
	}
	metadata, err := reader.ListMetadata(ctx)
	if err != nil {
		return domain.CredentialStatus{}, err
	}
	summaries, err := credential.Summarize(metadata)
	if err != nil {
		return domain.CredentialStatus{}, err
	}
	return domain.CredentialStatus{Credentials: summaries, Peers: []domain.CredentialPeerTrust{}}, nil
}
