package owners

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// Result is one owner inventory and how it was read.
type Result struct {
	Inventory domain.OwnerInventory
	FetchedAt time.Time
	Stale     bool
	Err       error
}

func (service Service) All(
	ctx context.Context, loaded config.Loaded, force bool,
) []Result {
	local, err := service.Inventory(ctx, loaded)
	results := []Result{{Inventory: local, FetchedAt: local.ObservedAt, Err: err}}
	root := loaded.Context.Paths.DataHome + "/owner-inventory"
	connectionStore := ownerinventory.Connections{Root: root}
	connections, err := connectionStore.List()
	if err != nil {
		return append(results, Result{Err: err})
	}
	legacy, err := service.Remotes(loaded).List(ctx)
	if err != nil {
		return legacyRouteResult(results, loaded.Context.Paths.ConfigHome, err)
	}
	for index := range connections {
		original := connections[index]
		original.Yards = maps.Clone(original.Yards)
		original.LegacyNames = slices.Clone(original.LegacyNames)
		changed, mergeErr := MergeLegacyRoutes(&connections[index], legacy)
		if mergeErr != nil {
			return append(results, Result{Err: mergeErr})
		}
		if changed {
			if writeErr := connectionStore.Update(original, connections[index]); writeErr != nil {
				return append(results, Result{Err: writeErr})
			}
		}
	}
	knownDestinations := make(map[string]struct{}, len(connections))
	for _, connection := range connections {
		knownDestinations[connection.Destination] = struct{}{}
	}
	legacyByDestination := make(map[string][]string)
	for _, record := range legacy {
		if _, known := knownDestinations[record.Spec.OwnerEndpoint]; known {
			continue
		}
		legacyByDestination[record.Spec.OwnerEndpoint] = append(
			legacyByDestination[record.Spec.OwnerEndpoint], record.Spec.LegacyAlias,
		)
	}
	type remoteRequest struct {
		connection ownerinventory.Connection
		discover   bool
	}
	requests := make([]remoteRequest, 0, len(connections)+len(legacyByDestination))
	for _, connection := range connections {
		requests = append(requests, remoteRequest{
			connection: connection, discover: connection.Trust == nil,
		})
	}
	for destination, aliases := range legacyByDestination {
		connection := ownerinventory.Connection{
			Destination: destination, LegacyNames: aliases,
		}
		if _, mergeErr := MergeLegacyRoutes(&connection, legacy); mergeErr != nil {
			return append(results, Result{Err: mergeErr})
		}
		requests = append(requests, remoteRequest{
			connection: connection, discover: true,
		})
	}
	sort.Slice(requests, func(i, j int) bool {
		return requests[i].connection.Destination < requests[j].connection.Destination
	})
	ssh := service.SSH()
	remoteResults := make([]Result, len(requests))
	var wait sync.WaitGroup
	// Each network call is bounded after its SSH trust gate. Human fingerprint
	// review must not consume the inventory transport's deadline.
	common := ctx
	for index, request := range requests {
		wait.Add(1)
		go func(index int, request remoteRequest) {
			defer wait.Done()
			if request.discover {
				// Legacy discovery remains read-only. In particular, an inventory
				// listing must never turn an unconfirmed TOFU observation into
				// controller-managed SSH trust; explicit `yard host add` owns that
				// confirmation and transaction.
				process, clientErr := ssh.Owner(request.connection.Destination, "", 8*time.Second)
				if clientErr != nil {
					remoteResults[index].Err = clientErr
					return
				}
				client := ownerinventory.Client{Transport: process}
				read := (ownerinventory.LegacyService{
					Store: connectionStore, Clock: service.Clock,
					Fetch: func(fetchCtx context.Context, expected string) (domain.OwnerInventory, error) {
						return client.Fetch(fetchCtx, expected)
					},
				}).Read(common, request.connection, force)
				if read.Inventory.HostID == "" {
					read.Inventory.HostID = request.connection.HostID
				}
				remoteResults[index] = Result{
					Inventory: read.Inventory, FetchedAt: read.FetchedAt,
					Stale: read.Stale, Err: read.Err,
				}
				return
			}
			client, clientErr := connectionStore.TrustedSSHClient(request.connection, ssh)
			if clientErr != nil {
				remoteResults[index].Err = clientErr
				return
			}
			refresher := ownerinventory.Service{
				Cache: ownerinventory.Cache{Root: root}, Store: &connectionStore, Clock: service.Clock,
				Fetch: func(fetchCtx context.Context, expected string) (domain.OwnerInventory, error) {
					fetchedAt := time.Now().UTC()
					if service.Clock != nil {
						fetchedAt = service.Clock.Now().UTC()
					}
					return ownerinventory.RefreshConnectionWithAliases(
						fetchCtx, client, connectionStore, request.connection, fetchedAt, service.Aliases(fetchCtx, loaded), service.WarnAdoption,
					)
				},
			}
			read := refresher.Read(common, request.connection.HostID, force)
			if read.Inventory.HostID == "" {
				read.Inventory.HostID = request.connection.HostID
			}
			remoteResults[index] = Result{
				Inventory: read.Inventory, FetchedAt: read.FetchedAt, Stale: read.Stale, Err: read.Err,
			}
		}(index, request)
	}
	wait.Wait()
	for index, request := range requests {
		if !request.discover || remoteResults[index].Err != nil || remoteResults[index].Inventory.HostID == "" {
			continue
		}
		request.connection.HostID = remoteResults[index].Inventory.HostID
		service.Routes.Discovered[request.connection.HostID] = request.connection
	}
	return append(results, remoteResults...)
}

// Assessment reads preserve controller state until the owning operation is admitted.
func (service Service) AllReadOnly(
	ctx context.Context, loaded config.Loaded, force bool,
) []Result {
	return service.observe(ctx, loaded, force, false)
}

// Active queries refresh authenticated controller metadata at the inventory TTL.
func (service Service) AllForQueries(ctx context.Context, loaded config.Loaded, force bool) []Result {
	return service.observe(ctx, loaded, force, true)
}

// Status shares the trusted refresh contract with ordinary active owner queries.
func (service Service) AllForStatus(
	ctx context.Context, loaded config.Loaded,
) []Result {
	return service.observe(ctx, loaded, false, true)
}

func (service Service) observe(
	ctx context.Context, loaded config.Loaded, force, refreshTrusted bool,
) []Result {
	if refreshTrusted {
		release, err := service.AdmitWrite(ctx, loaded)
		if err != nil {
			return []Result{{Err: err}}
		}
		defer release()
	}
	local, err := service.InventoryReadOnly(ctx, loaded)
	results := []Result{{Inventory: local, FetchedAt: local.ObservedAt, Err: err}}
	root := loaded.Context.Paths.DataHome + "/owner-inventory"
	connectionStore := ownerinventory.Connections{Root: root}
	var connections []ownerinventory.Connection
	if refreshTrusted {
		// Complete any durable controller transaction before validating the
		// published connections, which may contain both sides of a rename.
		connections, err = connectionStore.List()
	} else {
		connections, err = connectionStore.ListReadOnly()
	}
	if err != nil {
		return append(results, Result{Err: err})
	}
	legacy, err := service.Remotes(loaded).List(ctx)
	if err != nil {
		return legacyRouteResult(results, loaded.Context.Paths.ConfigHome, err)
	}
	knownDestinations := make(map[string]struct{}, len(connections))
	for index := range connections {
		if _, mergeErr := MergeLegacyRoutes(&connections[index], legacy); mergeErr != nil {
			return append(results, Result{Err: mergeErr})
		}
		knownDestinations[connections[index].Destination] = struct{}{}
	}
	for _, record := range legacy {
		if _, known := knownDestinations[record.Spec.OwnerEndpoint]; known {
			continue
		}
		connection := ownerinventory.Connection{
			Destination: record.Spec.OwnerEndpoint,
			LegacyNames: []string{record.Spec.LegacyAlias},
		}
		if _, mergeErr := MergeLegacyRoutes(&connection, legacy); mergeErr != nil {
			return append(results, Result{Err: mergeErr})
		}
		connections = append(connections, connection)
		knownDestinations[record.Spec.OwnerEndpoint] = struct{}{}
	}
	sort.Slice(connections, func(i, j int) bool {
		return connections[i].Destination < connections[j].Destination
	})
	cache := ownerinventory.Cache{Root: root}
	ssh := service.SSH()
	remote := make([]Result, len(connections))
	common := ctx
	var wait sync.WaitGroup
	for index, connection := range connections {
		wait.Add(1)
		go func(index int, connection ownerinventory.Connection) {
			defer wait.Done()
			if connection.HostID == "" {
				process, transportErr := ssh.Owner(connection.Destination, "", 8*time.Second)
				if transportErr != nil {
					remote[index].Err = transportErr
					return
				}
				inventory, fetchErr := (ownerinventory.Client{Transport: process}).Fetch(common, "")
				if fetchErr != nil {
					remote[index].Err = fetchErr
					return
				}
				remote[index] = Result{Inventory: inventory, FetchedAt: service.now()}
				return
			}
			snapshot, cacheErr := cache.Read(connection.HostID)
			now := service.now()
			if cacheErr == nil && !force && snapshot.Fresh(now, ownerinventory.Freshness) {
				remote[index] = Result{
					Inventory: snapshot.Inventory, FetchedAt: snapshot.FetchedAt,
				}
				return
			}
			if refreshTrusted && connection.Trust != nil {
				read := (ownerinventory.Service{
					Cache: cache, Store: &connectionStore, Clock: service.Clock,
					Fetch: func(fetchCtx context.Context, _ string) (domain.OwnerInventory, error) {
						client, err := connectionStore.TrustedSSHClient(connection, ssh)
						if err != nil {
							return domain.OwnerInventory{}, err
						}
						return ownerinventory.RefreshConnectionWithAliases(fetchCtx, client, connectionStore, connection, service.now(), service.Aliases(fetchCtx, loaded), service.WarnAdoption)
					},
				}).Read(common, connection.HostID, force)
				remote[index] = Result{
					Inventory: read.Inventory, FetchedAt: read.FetchedAt, Stale: read.Stale, Err: read.Err,
				}
				return
			}
			process, transportErr := ssh.Owner(connection.Destination, "", 8*time.Second)
			if transportErr == nil {
				inventory, fetchErr := (ownerinventory.Client{Transport: process}).Fetch(common, connection.HostID)
				if fetchErr == nil {
					remote[index] = Result{Inventory: inventory, FetchedAt: now}
					return
				}
				if refreshTrusted && connection.Trust == nil && errors.Is(fetchErr, ownerinventory.ErrIntegrity) &&
					inventory.HostID != "" && inventory.HostID != connection.HostID {
					fetchErr = fmt.Errorf("%w; legacy owner connection has no managed SSH trust; run yard host repair %s to confirm its SSH key and owner identity", fetchErr, connection.HostID)
				}
				transportErr = fetchErr
			}
			if cacheErr == nil {
				remote[index] = Result{
					Inventory: snapshot.Inventory, FetchedAt: snapshot.FetchedAt, Stale: true, Err: transportErr,
				}
				return
			}
			if errors.Is(cacheErr, os.ErrNotExist) {
				cacheErr = nil
			}
			remote[index].Err = errors.Join(transportErr, cacheErr)
		}(index, connection)
	}
	wait.Wait()
	for index, connection := range connections {
		if connection.HostID != "" || remote[index].Err != nil ||
			remote[index].Inventory.HostID == "" {
			continue
		}
		connection.HostID = remote[index].Inventory.HostID
		service.Routes.Discovered[connection.HostID] = connection
	}
	return append(results, remote...)
}

// legacyRouteResult reports a legacy route listing failure, unless it repeats the
// configuration source refusal the local inventory already reports.
func legacyRouteResult(results []Result, home string, err error) []Result {
	var legacy, local *config.SourceError
	if errors.As(err, &legacy) && errors.As(results[0].Err, &local) && legacy.Path == local.Path {
		return results
	}
	return append(results, Result{Err: LoadError{Prefix: "load legacy remote routes", Home: home, Cause: err}})
}

func SelectYards(
	results []Result, selector string,
) ([]Result, string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" || selector == "default" {
		return results, "", nil
	}
	hostID, yardName, canonical := strings.Cut(selector, "/")
	if canonical && (hostID == "" || yardName == "" || strings.Contains(yardName, "/")) {
		return nil, "", fmt.Errorf("invalid yard selector %q; use <HostID>/<yard>", selector)
	}
	type match struct {
		result Result
		yard   domain.OwnerYard
	}
	var matches []match
	for _, result := range results {
		for _, yard := range result.Inventory.Yards {
			if (canonical && result.Inventory.HostID == hostID && yard.Name == yardName) ||
				(!canonical && yard.Name == selector) {
				copyResult := result
				copyResult.Inventory.Yards = []domain.OwnerYard{yard}
				matches = append(matches, match{result: copyResult, yard: yard})
			}
		}
	}
	if len(matches) == 1 {
		return []Result{matches[0].result}, "", nil
	}
	if len(matches) == 0 {
		return nil, "", fmt.Errorf("yard %q was not found in owner inventory", selector)
	}
	candidates := make([]string, 0, len(matches))
	for _, match := range matches {
		candidates = append(candidates, match.result.Inventory.HostID+"/"+match.yard.Name)
	}
	sort.Strings(candidates)
	return nil, "", fmt.Errorf(
		"yard %q is ambiguous; use one of: %s", selector, strings.Join(candidates, ", "),
	)
}

func (service Service) Invalidate(loaded config.Loaded) error {
	if loaded.Context.AccessKind != domain.AccessRemote {
		return nil
	}
	root := loaded.Context.Paths.DataHome + "/owner-inventory"
	connections, err := (ownerinventory.Connections{Root: root}).List()
	if err != nil {
		return err
	}
	for _, connection := range connections {
		if connection.Destination == loaded.Context.OwnerEndpoint {
			return (ownerinventory.Cache{Root: root}).Invalidate(connection.HostID)
		}
	}
	return nil
}
