// Package yardstatus answers the status queries of an owner and a controller:
// which yard a detailed status means, its reads, the known-yards listing, the
// owner info and space figures, and the readiness of the installed release.
package yardstatus

import (
	"context"
	"errors"

	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// Selection finds the one yard a detailed status means.
type Selection struct {
	Owners owners.Service
	// Selector names a yard of the owner inventory; empty means the loaded yard.
	Selector string
	LoadYard func(name string, base config.Loaded) (config.Loaded, error)
}

// Remote is the status of a yard as its owner answered it.
type Remote struct {
	// Name is how the controller names the yard.
	Name     string
	Endpoint string
	Status   domain.YardStatus
}

// OwnerError is a failed read of a remote yard's status.
type OwnerError struct{ Cause error }

func (err *OwnerError) Error() string { return err.Cause.Error() }
func (err *OwnerError) Unwrap() error { return err.Cause }

// Find returns the selected local yard, or a remote one with the status its
// owner answered.
func (selection Selection) Find(ctx context.Context, loaded config.Loaded) (config.Loaded, *Remote, error) {
	if selection.Selector == "" {
		if loaded.Context.AccessKind != domain.AccessRemote {
			return loaded, nil, nil
		}
		status, err := selection.Owners.YardStatus(ctx, loaded.Context)
		if err != nil {
			return config.Loaded{}, nil, &OwnerError{Cause: err}
		}
		endpoint := loaded.Context.OwnerEndpoint
		return config.Loaded{}, &Remote{
			Name: endpoint + "/" + status.Context.YardName, Endpoint: endpoint, Status: status,
		}, nil
	}
	results := selection.Owners.AllForStatus(ctx, loaded)
	selected, _, err := owners.SelectYards(results, selection.Selector)
	if err != nil {
		return config.Loaded{}, nil, err
	}
	if errors.Is(selected[0].Err, ownerinventory.ErrIntegrity) {
		return config.Loaded{}, nil, selected[0].Err
	}
	hostID := selected[0].Inventory.HostID
	yard := selected[0].Inventory.Yards[0]
	if hostID == results[0].Inventory.HostID {
		local, err := selection.LoadYard(yard.Name, loaded)
		return local, nil, err
	}
	status, endpoint, err := selection.Owners.RegisteredYardStatus(ctx, loaded, hostID, yard.Name)
	if err != nil {
		return config.Loaded{}, nil, &OwnerError{Cause: err}
	}
	return config.Loaded{}, &Remote{Name: hostID + "/" + yard.Name, Endpoint: endpoint, Status: status}, nil
}
