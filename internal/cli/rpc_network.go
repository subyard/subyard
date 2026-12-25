package cli

import (
	"context"
	"errors"
	"net"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// networkStatusResult is the part of yard network status that a client shows:
// without addresses, instance settings and firewall commands.
type networkStatusResult struct {
	SchemaVersion int                `json:"schemaVersion"`
	Isolation     networkIsolation   `json:"isolation"`
	Convergence   string             `json:"convergence"`
	Links         []yardnetwork.Link `json:"links"`
	Ports         []yardnetwork.Pair `json:"ports"`
	Unread        []networkUnread    `json:"unread"`
	Diagnostic    string             `json:"diagnostic,omitempty"`
}

type networkIsolation struct {
	Desired bool `json:"desired"`
	Applied bool `json:"applied"`
}

type networkUnread struct {
	Yard   string `json:"yard"`
	Reason string `json:"reason"`
}

func (handler *rpcHandler) networkStatus(ctx context.Context) (networkStatusResult, error) {
	query, err := handler.currentOwnerQuery()
	if err != nil {
		return networkStatusResult{}, err
	}
	status, err := query.cli.networkStatus(ctx, query.loaded)
	if err != nil {
		code := rpc.CodeOperationFailed
		var connection *net.OpError
		if errors.Is(err, ports.ErrIncusUnavailable) || errors.As(err, &connection) {
			code = rpc.CodeIncusDisconnected
		}
		return networkStatusResult{}, operationRPCError(code, err)
	}
	// The status reports a cancelled inspection as drift.
	if err := ctx.Err(); err != nil {
		return networkStatusResult{}, err
	}
	result := networkStatusResult{SchemaVersion: 1,
		Isolation:   networkIsolation{Desired: status.Isolation, Applied: status.AppliedIsolation},
		Convergence: status.Convergence(), Diagnostic: status.Diagnostic,
		Links: append([]yardnetwork.Link{}, status.Links...), Ports: append([]yardnetwork.Pair{}, status.Pairs...), Unread: []networkUnread{}}
	for _, yard := range status.Unread {
		result.Unread = append(result.Unread, networkUnread{Yard: yard.Name, Reason: yard.Err.Error()})
	}
	return result, nil
}
