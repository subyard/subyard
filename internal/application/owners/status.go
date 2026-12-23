package owners

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/profile"
)

const YardStatusTimeout = profile.ReadinessTimeout + 8*time.Second

func (service Service) YardStatus(ctx context.Context, yard domain.Context) (domain.YardStatus, error) {
	ownerYard := yard.OwnerYardName
	if ownerYard == "" {
		ownerYard = "default"
	}
	process, err := service.SSH().Owner(yard.OwnerEndpoint, ownerYard, YardStatusTimeout)
	if err != nil {
		return domain.YardStatus{}, err
	}
	return (ownerinventory.Client{Transport: process}).YardStatus(ctx)
}

func (service Service) RegisteredYardStatus(
	ctx context.Context, loaded config.Loaded, hostID, yardName string,
) (domain.YardStatus, string, error) {
	connections, err := (ownerinventory.Connections{
		Root: loaded.Context.Paths.DataHome + "/owner-inventory",
	}).ListReadOnly()
	if err != nil {
		return domain.YardStatus{}, "", err
	}
	destination := ""
	for _, connection := range connections {
		if connection.HostID == hostID {
			destination = connection.Destination
			break
		}
	}
	if destination == "" {
		return domain.YardStatus{}, "", fmt.Errorf("OwnerHost %q has no registered connection", hostID)
	}
	process, err := service.SSH().Owner(destination, yardName, YardStatusTimeout)
	if err != nil {
		return domain.YardStatus{}, "", err
	}
	status, err := (ownerinventory.Client{Transport: process}).YardStatus(ctx)
	return status, destination, err
}

func (service Service) RemoteReleaseReadiness(ctx context.Context, endpoint string) *domain.ReleaseReadiness {
	process, err := service.SSH().Owner(endpoint, "", YardStatusTimeout)
	if err != nil {
		return nil
	}
	readiness, err := (ownerinventory.Client{Transport: process}).ReleaseReadiness(ctx)
	if err != nil {
		return nil
	}
	return readiness
}

// ReleaseReadiness reads the installed release of each owner in results, whose
// first is the local one, at the same time.
func (service Service) ReleaseReadiness(ctx context.Context, loaded config.Loaded, results []Result, local func(context.Context) *domain.ReleaseReadiness) []*domain.ReleaseReadiness {
	readiness := make([]*domain.ReleaseReadiness, len(results))
	if len(results) == 0 {
		return readiness
	}
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		readiness[0] = local(ctx)
	}()
	connections, err := (ownerinventory.Connections{
		Root: loaded.Context.Paths.DataHome + "/owner-inventory",
	}).ListReadOnly()
	if err != nil {
		wait.Wait()
		return readiness
	}
	for index, result := range results[1:] {
		if result.Err != nil {
			continue
		}
		endpoint := ""
		for _, connection := range connections {
			if connection.HostID == result.Inventory.HostID {
				endpoint = connection.Destination
				break
			}
		}
		if endpoint == "" {
			endpoint = service.Routes.Discovered[result.Inventory.HostID].Destination
		}
		if endpoint != "" {
			wait.Add(1)
			go func(index int, endpoint string) {
				defer wait.Done()
				readiness[index+1] = service.RemoteReleaseReadiness(ctx, endpoint)
			}(index, endpoint)
		}
	}
	wait.Wait()
	return readiness
}
