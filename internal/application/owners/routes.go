package owners

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

func CanonicalYardIdentity(loaded config.Loaded) (string, error) {
	yard := loaded.Context.YardName
	if loaded.Context.AccessKind == domain.AccessLocal {
		hostID, _, err := configsync.ResolveHostID(
			loaded.Context.Paths.ConfigHome, loaded.Environment,
		)
		if err != nil {
			return "", err
		}
		return hostID + "/" + yard, nil
	}
	if loaded.Context.AccessKind != domain.AccessRemote {
		return "", errors.New("canonical yard identity requires a local or remote yard")
	}
	if loaded.Context.OwnerYardName != "" {
		yard = loaded.Context.OwnerYardName
	} else {
		yard = "default"
	}
	connections, err := (ownerinventory.Connections{
		Root: filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory"),
	}).List()
	if err != nil {
		return "", err
	}
	for _, connection := range connections {
		if connection.Destination == loaded.Context.OwnerEndpoint {
			return connection.HostID + "/" + yard, nil
		}
	}
	return "", fmt.Errorf("canonical owner is not registered for remote yard %q", yard)
}

func MergeLegacyRoutes(
	connection *ownerinventory.Connection, records []domain.RemoteRecord,
) (bool, error) {
	changed := false
	if connection.Yards == nil {
		connection.Yards = make(map[string]ownerinventory.YardRoute)
	}
	aliases := make(map[string]struct{}, len(connection.LegacyNames))
	for _, name := range connection.LegacyNames {
		aliases[name] = struct{}{}
	}
	for _, record := range records {
		if record.Spec.OwnerEndpoint != connection.Destination {
			continue
		}
		yard := record.Spec.OwnerYardName
		if yard == "" {
			yard = "default"
		}
		sshHost := record.SSHHost
		if sshHost == "" {
			sshHost = "yard-" + record.Spec.LegacyAlias
		}
		if !domain.SafeSSHTarget(sshHost) {
			return false, errors.New("invalid registered remote data-plane SSH target")
		}
		route := ownerinventory.YardRoute{SSHHost: sshHost}
		if existing, exists := connection.Yards[yard]; exists && existing != route {
			return false, fmt.Errorf(
				"OwnerHost %q has conflicting transport routes for yard %q",
				connection.HostID, yard,
			)
		}
		if _, exists := connection.Yards[yard]; !exists {
			connection.Yards[yard] = route
			changed = true
		}
		if _, exists := aliases[record.Spec.LegacyAlias]; !exists {
			connection.LegacyNames = append(connection.LegacyNames, record.Spec.LegacyAlias)
			aliases[record.Spec.LegacyAlias] = struct{}{}
			changed = true
		}
	}
	return changed, nil
}

// Compatibility registrations supply effective routes without changing the
// persisted connection used to guard project mutations.
func (service Service) EffectiveConnection(
	ctx context.Context, loaded config.Loaded, connection ownerinventory.Connection,
) (ownerinventory.Connection, error) {
	connection.Yards = maps.Clone(connection.Yards)
	connection.LegacyNames = slices.Clone(connection.LegacyNames)
	legacy, err := service.Remotes(loaded).List(ctx)
	if err != nil {
		return ownerinventory.Connection{}, err
	}
	if _, err := MergeLegacyRoutes(&connection, legacy); err != nil {
		return ownerinventory.Connection{}, fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
	}
	return connection, nil
}

func (service Service) YardRoute(
	ctx context.Context, loaded config.Loaded, hostID, yardName string,
) (string, domain.Context, error) {
	return service.yardRoute(ctx, loaded, hostID, yardName, false)
}

func (service Service) YardRouteReadOnly(
	ctx context.Context, loaded config.Loaded, hostID, yardName string,
) (string, domain.Context, error) {
	return service.yardRoute(ctx, loaded, hostID, yardName, true)
}

func (service Service) yardRoute(
	ctx context.Context, loaded config.Loaded, hostID, yardName string, readOnly bool,
) (string, domain.Context, error) {
	localHostID, _, err := configsync.ResolveHostID(
		loaded.Context.Paths.ConfigHome, loaded.Environment,
	)
	if err != nil {
		return "", domain.Context{}, err
	}
	if hostID == localHostID && loaded.Context.AccessKind != domain.AccessRemote {
		contextValue, err := service.loadYardContext(yardName, loaded)
		return yardName, contextValue, err
	}
	connectionStore := ownerinventory.Connections{
		Root: loaded.Context.Paths.DataHome + "/owner-inventory",
	}
	var connections []ownerinventory.Connection
	if readOnly {
		connections, err = connectionStore.ListReadOnly()
	} else {
		connections, err = connectionStore.List()
	}
	if err != nil {
		return "", domain.Context{}, err
	}
	discovered, legacyDiscovery := service.Routes.Discovered[hostID]
	if legacyDiscovery {
		connections = append(connections, discovered)
	}
	destination := ""
	var route ownerinventory.YardRoute
	for _, connection := range connections {
		if connection.HostID == hostID {
			effective, err := service.EffectiveConnection(ctx, loaded, connection)
			if err != nil {
				return "", domain.Context{}, err
			}
			destination = connection.Destination
			route = effective.Yards[yardName]
			break
		}
	}
	ownerYard := loaded.Context.OwnerYardName
	if ownerYard == "" {
		ownerYard = "default"
	}
	// An explicitly selected compatibility alias already supplies its controller
	// registration and data-plane route. Keep its configured SSH authorities.
	if loaded.Context.AccessKind == domain.AccessRemote && destination != "" &&
		loaded.Context.OwnerEndpoint == destination && ownerYard == yardName &&
		service.ExplicitYard(loaded.Context.YardName) {
		if route.SSHHost != "" && route.SSHHost != loaded.Context.SSHHost {
			return "", domain.Context{}, fmt.Errorf("%w: remote yard alias conflicts with the registered owner route", domain.ErrPlanStale)
		}
		return loaded.Context.YardName, loaded.Context, nil
	}
	// An explicitly selected remote registration can address this physical host.
	// Its owner yard still belongs to the remote config and data-plane authority.
	if hostID == localHostID {
		contextValue, err := service.loadYardContext(yardName, loaded)
		return yardName, contextValue, err
	}
	if route.SSHHost != "" {
		contextValue := loaded.Context
		contextValue.YardName = yardName
		contextValue.AccessKind = domain.AccessRemote
		contextValue.OwnerEndpoint = destination
		contextValue.OwnerYardName = yardName
		contextValue.SSHHost = route.SSHHost
		contextValue.Paths.StateDir = filepath.Join(contextValue.Paths.DataHome,
			"owner-inventory", "routing", hostID, yardName, "projects")
		if legacyDiscovery && len(discovered.LegacyNames) == 1 {
			contextValue.Paths.StateDir = filepath.Join(
				loaded.Context.Paths.ConfigHome, "yards", discovered.LegacyNames[0], "projects",
			)
		}
		environment := make(map[string]string, len(loaded.Environment))
		for key, value := range loaded.Environment {
			environment[key] = value
		}
		environment["YARD_NAME"] = yardName
		environment["ACCESS_KIND"] = string(domain.AccessRemote)
		environment["OWNER_ENDPOINT"] = destination
		environment["OWNER_YARD_NAME"] = yardName
		environment["SSH_HOST"] = route.SSHHost
		environment["SUBYARD_STATE_DIR"] = contextValue.Paths.StateDir
		routeKey := hostID + "/" + yardName
		service.Routes.Yards[routeKey] = config.Loaded{
			Context: contextValue, Environment: environment,
		}
		return routeKey, contextValue, nil
	}
	return "", domain.Context{}, fmt.Errorf(
		"yard %s/%s is known through owner inventory but has no data-plane route; "+
			"register it with yard remote add before a project mutation",
		hostID, yardName,
	)
}
