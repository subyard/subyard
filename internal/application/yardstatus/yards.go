package yardstatus

import (
	"context"
	"strings"

	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
)

// Yard is one known yard of the yards listing.
type Yard struct {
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

// Yards lists the yards of every known owner. unread are the owners whose
// inventory could not be refreshed; a stale one still lists its yards.
func Yards(ctx context.Context, service owners.Service, loaded config.Loaded) (rows []Yard, unread []owners.Result) {
	results := service.AllForQueries(ctx, loaded, false)
	localHostID := ""
	if len(results) != 0 {
		localHostID = results[0].Inventory.HostID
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
		if result.Err != nil {
			unread = append(unread, result)
		}
		for _, yard := range result.Inventory.Yards {
			accessKind := domain.AccessRemote
			if result.Inventory.HostID == localHostID {
				accessKind = domain.AccessLocal
			}
			stateValue := yard.State
			if stateValue == "" {
				stateValue = "?"
			}
			rows = append(rows, Yard{Role: yard.Role, Service: yard.Service, Pool: yard.Pool,
				YardRef:    domain.YardRef{HostID: result.Inventory.HostID, YardName: yard.Name},
				AccessKind: accessKind, YardKind: domain.YardKind(yard.Kind),
				YardInstanceName: yard.Instance, State: stateValue, Projects: len(yard.Projects),
				StartState: yard.StartState, WaitingForAddresses: yard.WaitingForAddresses,
				DeferredPublications: yard.DeferredPublications,
				YardImageRef:         yard.YardImageRef, ResolvedYardImage: yard.ResolvedYardImage,
				OwnerEndpoint: endpoints[result.Inventory.HostID],
			})
		}
	}
	return rows, unread
}

// OwnerInfo is what an owner of the given version answers a controller about
// its yard. The project count is absent unless the running yard was read.
func OwnerInfo(ctx context.Context, yard domain.Context, version string, incus ports.Incus, observer func() ports.ProjectObserver) domain.RemoteInfo {
	info := domain.RemoteInfo{
		YardName: yard.YardName, AccessKind: string(domain.AccessLocal), Version: version,
		YardInstanceName: yard.YardInstanceName, IncusProject: yard.IncusProject, State: "UNKNOWN",
		SSHHost: yard.SSHHost, SSHPort: yard.SSHPort, DevUser: yard.DevUser,
	}
	if _, err := incus.Server(ctx); err == nil {
		info.State = "STOPPED"
		if instance, instanceErr := incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName); instanceErr == nil {
			if state := strings.ToUpper(strings.TrimSpace(instance.Status)); state != "" {
				info.State = state
			}
		}
	}
	if info.State == "RUNNING" {
		observation, err := observer().Observe(ctx, yard, nil, true)
		if err == nil && observation.Reached {
			ids := make(map[string]struct{}, len(observation.Live))
			for _, record := range observation.Live {
				ids[record.ProjectID] = struct{}{}
			}
			count := len(ids)
			info.Projects = &count
		}
	}
	return info
}
