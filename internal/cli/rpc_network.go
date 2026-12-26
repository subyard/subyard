package cli

import (
	"context"
	"errors"
	"net"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// networkStatusResult is the part of yard network status that a client shows.
// Its lists hold no addresses; reasons and the diagnostic are the text of the CLI.
type networkStatusResult struct {
	SchemaVersion int                `json:"schemaVersion"`
	Isolation     networkIsolation   `json:"isolation"`
	Convergence   string             `json:"convergence"`
	Links         []yardnetwork.Link `json:"links"`
	Ports         []yardnetwork.Pair `json:"ports"`
	Services      []networkService   `json:"services"`
	Unread        []networkUnread    `json:"unread"`
	Diagnostic    string             `json:"diagnostic,omitempty"`
}

type networkIsolation struct {
	Desired bool `json:"desired"`
	Applied bool `json:"applied"`
}

// networkService is a host or LAN service that isolation leaves open.
type networkService struct {
	From     string `json:"from"`
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
	// Destination is gateway or lan.
	Destination string `json:"destination"`
	Profile     string `json:"profile,omitempty"`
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
	if ctx.Err() != nil {
		return networkStatusResult{}, ctx.Err()
	}
	var connection *net.OpError
	if failed := domain.CollectOrderedRefusals(err, status.Unchecked); errors.Is(failed, ports.ErrIncusUnavailable) || errors.As(failed, &connection) {
		return networkStatusResult{}, operationRPCError(rpc.CodeIncusDisconnected, failed)
	}
	if err != nil {
		return networkStatusResult{}, operationRPCError(rpc.CodeOperationFailed, err)
	}
	result := networkStatusResult{SchemaVersion: 1,
		Isolation:   networkIsolation{Desired: status.Isolation, Applied: status.AppliedIsolation},
		Convergence: status.Convergence(), Diagnostic: status.Diagnostic,
		Links: append([]yardnetwork.Link{}, status.Links...), Ports: append([]yardnetwork.Pair{}, status.Pairs...),
		Services: []networkService{}, Unread: []networkUnread{}}
	for _, service := range status.Services {
		destination := "lan"
		if service.Destination == yardnetwork.ServiceGateway {
			destination = "gateway"
		}
		result.Services = append(result.Services, networkService{From: service.From, Protocol: service.Protocol,
			Port: service.Port, Destination: destination, Profile: service.Profile})
	}
	for _, yard := range status.Unread {
		result.Unread = append(result.Unread, networkUnread{Yard: yard.Name, Reason: yard.Err.Error()})
	}
	return result, nil
}
