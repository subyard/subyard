package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/transport"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/yardrename"
)

type cliOwnerSource struct {
	cli      *CLI
	loaded   config.Loaded
	readOnly bool
	// mintIDs gives a read-only inventory that a controller is served the
	// missing IDs of its locally registered yards.
	mintIDs  bool
	selected *domain.Context
}

func canonicalYardIdentity(loaded config.Loaded) (string, error) {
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

func (source cliOwnerSource) HostID(context.Context) (string, error) {
	hostID, pending, err := configsync.ResolveHostID(
		source.loaded.Context.Paths.ConfigHome, source.loaded.Environment,
	)
	if err != nil {
		return "", err
	}
	_ = pending // Before first setup this is the deterministic bootstrap candidate.
	return hostID, nil
}

func (source cliOwnerSource) Yards(context.Context) ([]domain.Context, error) {
	if source.selected != nil {
		return []domain.Context{*source.selected}, nil
	}
	names, err := config.YardNames(
		source.loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		return nil, err
	}
	yards := make([]domain.Context, 0, len(names))
	for _, name := range names {
		loaded, err := source.cli.loadInventoryLoaded(name, source.loaded)
		if err != nil {
			home := source.loaded.Context.Paths.ConfigHome
			if config.IsRetiredYardTemplate(err) {
				fmt.Fprintf(source.cli.options.Stderr,
					"Warning: skipping yard %q until its registration is migrated:\n%s\n", name,
					config.Diagnose(home, err).Message("its registration is invalid or unavailable"))
				continue
			}
			return nil, yardLoadError(name, home, err)
		}
		if loaded.Context.AccessKind == domain.AccessLocal {
			yards = append(yards, loaded.Context)
		}
	}
	return yards, nil
}

func (source cliOwnerSource) Projects(ctx context.Context, yard domain.Context) ([]domain.ProjectRecord, error) {
	if source.readOnly {
		store, err := openProjectStoreReadOnly(yard.Paths.StateDir)
		if err != nil {
			return nil, err
		}
		return store.List(ctx)
	}
	store, err := openProjectStore(ctx, yard.Paths.StateDir)
	if err != nil {
		return nil, err
	}
	return store.List(ctx)
}

func (source cliOwnerSource) Runtime(
	ctx context.Context, yard domain.Context,
) (application.OwnerYardRuntime, error) {
	runtime, err := source.runtime(ctx, yard)
	// Serving a locally registered yard gives it its ID once, also to a
	// controller's inventory request, unless a yard rename is pending; a
	// local read-only inventory only reads it. An identity that cannot be read
	// or written leaves the optional member out; controllers then keep
	// addressing the yard by name.
	name := firstNonempty(yard.YardName, "default")
	identity, _, identityErr := config.ReadYardIdentity(yard.Paths.ConfigHome, name)
	if identityErr == nil && identity == nil && (!source.readOnly || source.mintIDs) {
		if _, pending, pendingErr := yardrename.Pending(yard.Paths.ConfigHome); pendingErr == nil && !pending {
			identity, identityErr = config.EnsureYardIdentity(yard.Paths.ConfigHome, name)
		}
	}
	if identityErr == nil && identity != nil {
		runtime.ID = identity.ID
	}
	return runtime, err
}

func (source cliOwnerSource) runtime(
	ctx context.Context, yard domain.Context,
) (application.OwnerYardRuntime, error) {
	incusPort, _ := source.cli.statusPorts()
	instance, err := incusPort.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return application.OwnerYardRuntime{State: "NOT_CREATED"}, nil
	}
	if err != nil {
		return application.OwnerYardRuntime{State: "UNKNOWN"}, nil
	}
	// Incus records the immutable fingerprint of the image actually used to
	// create the instance. Never substitute the desired input when it is absent.
	startState, waiting, err := application.StartAddressReadiness(instance, source.cli.localAddresses)
	if err != nil {
		return application.OwnerYardRuntime{}, err
	}
	role, service, pool, roleErr := source.cli.serviceRuntimeRole(yard, instance.Config["volatile.uuid"])
	if roleErr != nil {
		return application.OwnerYardRuntime{}, roleErr
	}
	return application.OwnerYardRuntime{Role: role, Service: service, Pool: pool, State: instance.Status,
		ResolvedYardImage: domain.ResolvedYardImage(instance.Config["volatile.base_image"]),
		StartState:        startState, WaitingForAddresses: waiting,
		DeferredPublications: ownerpublication.Deferred(instance)}, nil
}

func (cli *CLI) ownerInventory(ctx context.Context, loaded config.Loaded) (domain.OwnerInventory, error) {
	return (application.OwnerInventoryBuilder{
		Source: cliOwnerSource{cli: cli, loaded: loaded}, Clock: cli.options.Clock,
	}).Read(ctx)
}

func (cli *CLI) ownerInventoryReadOnly(ctx context.Context, loaded config.Loaded) (domain.OwnerInventory, error) {
	return (application.OwnerInventoryBuilder{
		Source: cliOwnerSource{cli: cli, loaded: loaded, readOnly: true}, Clock: cli.options.Clock,
	}).Read(ctx)
}

// ownerInventoryServed is the read-only inventory a controller requests; it
// gives a locally registered yard its missing ID, so a controller can follow
// a later rename of a yard that has not changed since the update.
func (cli *CLI) ownerInventoryServed(ctx context.Context, loaded config.Loaded) (domain.OwnerInventory, error) {
	return (application.OwnerInventoryBuilder{
		Source: cliOwnerSource{cli: cli, loaded: loaded, readOnly: true, mintIDs: true}, Clock: cli.options.Clock,
	}).Read(ctx)
}

const remoteYardStatusTimeout = profile.ReadinessTimeout + 8*time.Second

func (cli *CLI) remoteYardStatus(ctx context.Context, yard domain.Context) (domain.YardStatus, error) {
	ownerYard := yard.OwnerYardName
	if ownerYard == "" {
		ownerYard = "default"
	}
	process, err := transport.SSHYard("ssh", yard.OwnerEndpoint, ownerYard, 3*time.Second)
	if err != nil {
		return domain.YardStatus{}, err
	}
	process.Timeout = remoteYardStatusTimeout
	return (ownerinventory.Client{Transport: process}).YardStatus(ctx)
}

func (cli *CLI) remoteOwnerYardStatus(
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
	process, err := transport.SSHYard("ssh", destination, yardName, 3*time.Second)
	if err != nil {
		return domain.YardStatus{}, "", err
	}
	process.Timeout = remoteYardStatusTimeout
	status, err := (ownerinventory.Client{Transport: process}).YardStatus(ctx)
	return status, destination, err
}

func (cli *CLI) invalidateOwnerInventory(loaded config.Loaded) error {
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

func (cli *CLI) cleanupObsoleteRemoteProjectState(
	ctx context.Context, loaded config.Loaded, projectID string,
) error {
	if loaded.Context.AccessKind != domain.AccessRemote {
		return nil
	}
	connections, err := (ownerinventory.Connections{
		Root: loaded.Context.Paths.DataHome + "/owner-inventory",
	}).List()
	if err != nil {
		return err
	}
	names := make(map[string]struct{})
	for _, connection := range connections {
		if connection.Destination == loaded.Context.OwnerEndpoint {
			for _, name := range connection.LegacyNames {
				names[name] = struct{}{}
			}
		}
	}
	for name := range names {
		legacy, err := cli.loadInventoryLoaded(name, loaded)
		if err != nil {
			continue
		}
		store, err := openProjectStore(ctx, legacy.Context.Paths.StateDir)
		if err != nil {
			return err
		}
		if err := store.Delete(ctx, projectID); err != nil && !errors.Is(err, state.ErrNotFound) {
			return err
		}
	}
	return nil
}

type ownerInventoryResult struct {
	inventory domain.OwnerInventory
	fetchedAt time.Time
	stale     bool
	err       error
}

const projectListOwnerWidth = 20

// compactProjectListOwner bounds an already validated ASCII HostID for the
// human project table. Identity-bearing outputs keep the original value.
func compactProjectListOwner(value string) string {
	if len(value) <= projectListOwnerWidth {
		return value
	}
	return value[:projectListOwnerWidth-len("...")] + "..."
}

func printProjectListRow(writer io.Writer, name, mode, target, owner, yard string) {
	fmt.Fprintf(writer, "%-24s %-6s %-10s %-20s %s\n",
		name, mode, target, compactProjectListOwner(owner), yard)
}

func (cli *CLI) allOwnerInventories(
	ctx context.Context, loaded config.Loaded, force bool,
) []ownerInventoryResult {
	local, err := cli.ownerInventory(ctx, loaded)
	results := []ownerInventoryResult{{inventory: local, fetchedAt: local.ObservedAt, err: err}}
	root := loaded.Context.Paths.DataHome + "/owner-inventory"
	connectionStore := ownerinventory.Connections{Root: root}
	connections, err := connectionStore.List()
	if err != nil {
		return append(results, ownerInventoryResult{err: err})
	}
	legacy, err := cli.remoteControl(loaded, 0).List(ctx)
	if err != nil {
		return legacyRouteResult(results, loaded.Context.Paths.ConfigHome, err)
	}
	for index := range connections {
		original := connections[index]
		original.Yards = maps.Clone(original.Yards)
		original.LegacyNames = slices.Clone(original.LegacyNames)
		changed, mergeErr := mergeLegacyRoutes(&connections[index], legacy)
		if mergeErr != nil {
			return append(results, ownerInventoryResult{err: mergeErr})
		}
		if changed {
			if writeErr := connectionStore.Update(original, connections[index]); writeErr != nil {
				return append(results, ownerInventoryResult{err: writeErr})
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
		if _, mergeErr := mergeLegacyRoutes(&connection, legacy); mergeErr != nil {
			return append(results, ownerInventoryResult{err: mergeErr})
		}
		requests = append(requests, remoteRequest{
			connection: connection, discover: true,
		})
	}
	sort.Slice(requests, func(i, j int) bool {
		return requests[i].connection.Destination < requests[j].connection.Destination
	})
	remoteResults := make([]ownerInventoryResult, len(requests))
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
				process, clientErr := transport.SSH(
					"ssh", request.connection.Destination, 3*time.Second,
				)
				if clientErr != nil {
					remoteResults[index].err = clientErr
					return
				}
				process.Timeout = 8 * time.Second
				client := ownerinventory.Client{Transport: process}
				read := (ownerinventory.LegacyService{
					Store: connectionStore, Clock: cli.options.Clock,
					Fetch: func(fetchCtx context.Context, expected string) (domain.OwnerInventory, error) {
						return client.Fetch(fetchCtx, expected)
					},
				}).Read(common, request.connection, force)
				if read.Inventory.HostID == "" {
					read.Inventory.HostID = request.connection.HostID
				}
				remoteResults[index] = ownerInventoryResult{
					inventory: read.Inventory, fetchedAt: read.FetchedAt,
					stale: read.Stale, err: read.Err,
				}
				return
			}
			client, clientErr := connectionStore.TrustedSSHClient(
				request.connection, "ssh", 3*time.Second,
			)
			if clientErr != nil {
				remoteResults[index].err = clientErr
				return
			}
			service := ownerinventory.Service{
				Cache: ownerinventory.Cache{Root: root}, Store: &connectionStore, Clock: cli.options.Clock,
				Fetch: func(fetchCtx context.Context, expected string) (domain.OwnerInventory, error) {
					fetchedAt := time.Now().UTC()
					if cli.options.Clock != nil {
						fetchedAt = cli.options.Clock.Now().UTC()
					}
					return ownerinventory.RefreshConnectionWithAliases(
						fetchCtx, client, connectionStore, request.connection, fetchedAt, cli.aliasRegistrations(fetchCtx, loaded), cli.warnAdoption,
					)
				},
			}
			read := service.Read(common, request.connection.HostID, force)
			if read.Inventory.HostID == "" {
				read.Inventory.HostID = request.connection.HostID
			}
			remoteResults[index] = ownerInventoryResult{
				inventory: read.Inventory, fetchedAt: read.FetchedAt, stale: read.Stale, err: read.Err,
			}
		}(index, request)
	}
	wait.Wait()
	for index, request := range requests {
		if !request.discover || remoteResults[index].err != nil || remoteResults[index].inventory.HostID == "" {
			continue
		}
		request.connection.HostID = remoteResults[index].inventory.HostID
		cli.discoveredOwners[request.connection.HostID] = request.connection
	}
	return append(results, remoteResults...)
}

// Assessment reads preserve controller state until the owning operation is admitted.
func (cli *CLI) allOwnerInventoriesReadOnly(
	ctx context.Context, loaded config.Loaded, force bool,
) []ownerInventoryResult {
	return cli.observeOwnerInventories(ctx, loaded, force, false)
}

// Active queries refresh authenticated controller metadata at the inventory TTL.
func (cli *CLI) allOwnerInventoriesForQueries(ctx context.Context, loaded config.Loaded, force bool) []ownerInventoryResult {
	return cli.observeOwnerInventories(ctx, loaded, force, true)
}

// Status shares the trusted refresh contract with ordinary active owner queries.
func (cli *CLI) allOwnerInventoriesForStatus(
	ctx context.Context, loaded config.Loaded,
) []ownerInventoryResult {
	return cli.observeOwnerInventories(ctx, loaded, false, true)
}

func (cli *CLI) observeOwnerInventories(
	ctx context.Context, loaded config.Loaded, force, refreshTrusted bool,
) []ownerInventoryResult {
	if refreshTrusted {
		release, err := cli.admitOwnerWrite(ctx, loaded)
		if err != nil {
			return []ownerInventoryResult{{err: err}}
		}
		defer release()
	}
	local, err := cli.ownerInventoryReadOnly(ctx, loaded)
	results := []ownerInventoryResult{{inventory: local, fetchedAt: local.ObservedAt, err: err}}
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
		return append(results, ownerInventoryResult{err: err})
	}
	legacy, err := cli.remoteControl(loaded, 0).List(ctx)
	if err != nil {
		return legacyRouteResult(results, loaded.Context.Paths.ConfigHome, err)
	}
	knownDestinations := make(map[string]struct{}, len(connections))
	for index := range connections {
		if _, mergeErr := mergeLegacyRoutes(&connections[index], legacy); mergeErr != nil {
			return append(results, ownerInventoryResult{err: mergeErr})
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
		if _, mergeErr := mergeLegacyRoutes(&connection, legacy); mergeErr != nil {
			return append(results, ownerInventoryResult{err: mergeErr})
		}
		connections = append(connections, connection)
		knownDestinations[record.Spec.OwnerEndpoint] = struct{}{}
	}
	sort.Slice(connections, func(i, j int) bool {
		return connections[i].Destination < connections[j].Destination
	})
	cache := ownerinventory.Cache{Root: root}
	remote := make([]ownerInventoryResult, len(connections))
	common := ctx
	var wait sync.WaitGroup
	for index, connection := range connections {
		wait.Add(1)
		go func(index int, connection ownerinventory.Connection) {
			defer wait.Done()
			if connection.HostID == "" {
				process, transportErr := transport.SSH(
					"ssh", connection.Destination, 3*time.Second,
				)
				if transportErr != nil {
					remote[index].err = transportErr
					return
				}
				process.Timeout = 8 * time.Second
				inventory, fetchErr := (ownerinventory.Client{Transport: process}).Fetch(common, "")
				if fetchErr != nil {
					remote[index].err = fetchErr
					return
				}
				remote[index] = ownerInventoryResult{inventory: inventory, fetchedAt: nowUTC(cli)}
				return
			}
			snapshot, cacheErr := cache.Read(connection.HostID)
			now := nowUTC(cli)
			if cacheErr == nil && !force && snapshot.Fresh(now, ownerinventory.Freshness) {
				remote[index] = ownerInventoryResult{
					inventory: snapshot.Inventory, fetchedAt: snapshot.FetchedAt,
				}
				return
			}
			if refreshTrusted && connection.Trust != nil {
				read := (ownerinventory.Service{
					Cache: cache, Store: &connectionStore, Clock: cli.options.Clock,
					Fetch: func(fetchCtx context.Context, _ string) (domain.OwnerInventory, error) {
						client, err := connectionStore.TrustedSSHClient(connection, "ssh", 3*time.Second)
						if err != nil {
							return domain.OwnerInventory{}, err
						}
						return ownerinventory.RefreshConnectionWithAliases(fetchCtx, client, connectionStore, connection, nowUTC(cli), cli.aliasRegistrations(fetchCtx, loaded), cli.warnAdoption)
					},
				}).Read(common, connection.HostID, force)
				remote[index] = ownerInventoryResult{
					inventory: read.Inventory, fetchedAt: read.FetchedAt, stale: read.Stale, err: read.Err,
				}
				return
			}
			process, transportErr := transport.SSH("ssh", connection.Destination, 3*time.Second)
			if transportErr == nil {
				process.Timeout = 8 * time.Second
				inventory, fetchErr := (ownerinventory.Client{Transport: process}).Fetch(common, connection.HostID)
				if fetchErr == nil {
					remote[index] = ownerInventoryResult{inventory: inventory, fetchedAt: now}
					return
				}
				if refreshTrusted && connection.Trust == nil && errors.Is(fetchErr, ownerinventory.ErrIntegrity) &&
					inventory.HostID != "" && inventory.HostID != connection.HostID {
					fetchErr = fmt.Errorf("%w; legacy owner connection has no managed SSH trust; run yard host repair %s to confirm its SSH key and owner identity", fetchErr, connection.HostID)
				}
				transportErr = fetchErr
			}
			if cacheErr == nil {
				remote[index] = ownerInventoryResult{
					inventory: snapshot.Inventory, fetchedAt: snapshot.FetchedAt, stale: true, err: transportErr,
				}
				return
			}
			if errors.Is(cacheErr, os.ErrNotExist) {
				cacheErr = nil
			}
			remote[index].err = errors.Join(transportErr, cacheErr)
		}(index, connection)
	}
	wait.Wait()
	for index, connection := range connections {
		if connection.HostID != "" || remote[index].err != nil ||
			remote[index].inventory.HostID == "" {
			continue
		}
		connection.HostID = remote[index].inventory.HostID
		cli.discoveredOwners[connection.HostID] = connection
	}
	return append(results, remote...)
}

func nowUTC(cli *CLI) time.Time {
	if cli != nil && cli.options.Clock != nil {
		return cli.options.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func mergeLegacyRoutes(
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
func (cli *CLI) effectiveOwnerConnection(
	ctx context.Context, loaded config.Loaded, connection ownerinventory.Connection,
) (ownerinventory.Connection, error) {
	connection.Yards = maps.Clone(connection.Yards)
	connection.LegacyNames = slices.Clone(connection.LegacyNames)
	legacy, err := cli.remoteControl(loaded, 0).List(ctx)
	if err != nil {
		return ownerinventory.Connection{}, err
	}
	if _, err := mergeLegacyRoutes(&connection, legacy); err != nil {
		return ownerinventory.Connection{}, fmt.Errorf("%w: %v", domain.ErrPlanStale, err)
	}
	return connection, nil
}

func selectOwnerYards(
	results []ownerInventoryResult, selector string,
) ([]ownerInventoryResult, string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" || selector == "default" {
		return results, "", nil
	}
	hostID, yardName, canonical := strings.Cut(selector, "/")
	if canonical && (hostID == "" || yardName == "" || strings.Contains(yardName, "/")) {
		return nil, "", fmt.Errorf("invalid yard selector %q; use <HostID>/<yard>", selector)
	}
	type match struct {
		result ownerInventoryResult
		yard   domain.OwnerYard
	}
	var matches []match
	for _, result := range results {
		for _, yard := range result.inventory.Yards {
			if (canonical && result.inventory.HostID == hostID && yard.Name == yardName) ||
				(!canonical && yard.Name == selector) {
				copyResult := result
				copyResult.inventory.Yards = []domain.OwnerYard{yard}
				matches = append(matches, match{result: copyResult, yard: yard})
			}
		}
	}
	if len(matches) == 1 {
		return []ownerInventoryResult{matches[0].result}, "", nil
	}
	if len(matches) == 0 {
		return nil, "", fmt.Errorf("yard %q was not found in owner inventory", selector)
	}
	candidates := make([]string, 0, len(matches))
	for _, match := range matches {
		candidates = append(candidates, match.result.inventory.HostID+"/"+match.yard.Name)
	}
	sort.Strings(candidates)
	return nil, "", fmt.Errorf(
		"yard %q is ambiguous; use one of: %s", selector, strings.Join(candidates, ", "),
	)
}

func printOwnerCompletions(output io.Writer, results []ownerInventoryResult, kind string) {
	yardCounts := make(map[string]int)
	projectCounts := make(map[string]int)
	for _, result := range results {
		for _, yard := range result.inventory.Yards {
			yardCounts[yard.Name]++
			for _, project := range yard.Projects {
				projectCounts[domain.ProjectNameKey(project.Name)]++
			}
		}
	}
	values := make(map[string]struct{})
	for _, result := range results {
		for _, yard := range result.inventory.Yards {
			if kind == "yards" {
				values[result.inventory.HostID+"/"+yard.Name] = struct{}{}
				if yardCounts[yard.Name] == 1 {
					values[yard.Name] = struct{}{}
				}
				continue
			}
			for _, project := range yard.Projects {
				values[canonicalProjectSelector(
					project.Name, yard.Name, result.inventory.HostID,
				)] = struct{}{}
				if projectCounts[domain.ProjectNameKey(project.Name)] == 1 {
					values[project.Name] = struct{}{}
				}
			}
		}
	}
	sorted := make([]string, 0, len(values))
	for value := range values {
		sorted = append(sorted, value)
	}
	sort.Strings(sorted)
	for _, value := range sorted {
		fmt.Fprintln(output, value)
	}
}

func canonicalProjectSelector(project, yard, hostID string) string {
	if yard == "default" {
		return project + "/" + hostID
	}
	return project + "/" + yard + "/" + hostID
}

func projectSelectorMatches(selector, project, yard, hostID string, fold bool) bool {
	equal := func(left, right string) bool {
		if fold {
			return domain.ProjectNamesEqual(left, right)
		}
		return left == right
	}
	return equal(selector, project) ||
		equal(selector, canonicalProjectSelector(project, yard, hostID)) ||
		equal(selector, project+"/"+yard+"/"+hostID) ||
		equal(selector, yard+"/"+project) ||
		equal(selector, hostID+"/"+yard+"/"+project)
}

func (cli *CLI) resolveOwnerProject(
	ctx context.Context, loaded config.Loaded, selector string, explicit bool, force bool, readOnly bool,
) (state.Match, error) {
	if readOnly {
		results := cli.allOwnerInventoriesReadOnly(ctx, loaded, force)
		return cli.resolveOwnerProjectFromInventories(ctx, loaded, selector, explicit, readOnly, results)
	}
	results := cli.allOwnerInventories(ctx, loaded, force)
	return cli.resolveOwnerProjectFromInventories(ctx, loaded, selector, explicit, readOnly, results)
}

func (cli *CLI) resolveOwnerProjectFromInventories(
	ctx context.Context,
	loaded config.Loaded,
	selector string,
	explicit bool,
	readOnly bool,
	results []ownerInventoryResult,
) (state.Match, error) {
	for _, result := range results {
		if result.err != nil && len(result.inventory.Yards) == 0 {
			return state.Match{}, fmt.Errorf("refresh owner inventory: %w", result.err)
		}
	}
	scopeHost, scopeYard := "", ""
	if explicit {
		scopeYard = loaded.Context.YardName
		if loaded.Context.AccessKind == domain.AccessLocal {
			scopeHost = results[0].inventory.HostID
		} else {
			if loaded.Context.OwnerYardName != "" {
				scopeYard = loaded.Context.OwnerYardName
			} else {
				scopeYard = "default"
			}
			connectionStore := ownerinventory.Connections{
				Root: loaded.Context.Paths.DataHome + "/owner-inventory",
			}
			var connections []ownerinventory.Connection
			var err error
			if readOnly {
				connections, err = connectionStore.ListReadOnly()
			} else {
				connections, err = connectionStore.List()
			}
			if err != nil {
				return state.Match{}, err
			}
			for _, connection := range connections {
				if connection.Destination == loaded.Context.OwnerEndpoint {
					scopeHost = connection.HostID
					break
				}
			}
		}
	}
	if strings.Count(selector, "/") > 2 {
		return state.Match{}, fmt.Errorf(
			"invalid project selector %q; use <project>/<yard>/<HostID>", selector,
		)
	}
	type match struct {
		hostID  string
		yard    domain.OwnerYard
		project domain.OwnerProject
		err     error
	}
	var exact, named []match
	for _, result := range results {
		for _, yard := range result.inventory.Yards {
			if scopeHost != "" && (result.inventory.HostID != scopeHost || yard.Name != scopeYard) {
				continue
			}
			for _, project := range yard.Projects {
				candidate := match{hostID: result.inventory.HostID, yard: yard, project: project, err: result.err}
				if projectSelectorMatches(
					selector, project.ProjectID, yard.Name, result.inventory.HostID, false,
				) {
					exact = append(exact, candidate)
				}
				if projectSelectorMatches(
					selector, project.Name, yard.Name, result.inventory.HostID, true,
				) {
					named = append(named, candidate)
				}
			}
		}
	}
	matches := named
	if len(exact) != 0 {
		matches = exact
	}
	if len(matches) == 0 {
		return state.Match{}, fmt.Errorf("project %q was not found", selector)
	}
	if len(matches) > 1 {
		candidates := make([]string, 0, len(matches))
		for _, match := range matches {
			candidates = append(candidates, canonicalProjectSelector(
				match.project.Name, match.yard.Name, match.hostID,
			))
		}
		sort.Strings(candidates)
		return state.Match{}, fmt.Errorf("%w: use one of: %s",
			state.ErrAmbiguous, strings.Join(candidates, ", "))
	}
	selected := matches[0]
	if errors.Is(selected.err, ownerinventory.ErrIntegrity) && strings.HasPrefix(filepath.Clean(loaded.Context.Paths.StateDir),
		filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory", "routing")+string(filepath.Separator)) {
		return state.Match{}, fmt.Errorf("refresh canonical project owner: %w", selected.err)
	}
	var contextName string
	var contextValue domain.Context
	var err error
	if readOnly {
		contextName, contextValue, err = cli.ownerYardRouteReadOnly(
			ctx, loaded, selected.hostID, selected.yard.Name,
		)
	} else {
		contextName, contextValue, err = cli.ownerYardRoute(
			ctx, loaded, selected.hostID, selected.yard.Name,
		)
	}
	if err != nil {
		return state.Match{}, err
	}
	var record domain.ProjectRecord
	if readOnly || contextValue.AccessKind == domain.AccessRemote {
		store, storeErr := openProjectStoreReadOnly(contextValue.Paths.StateDir)
		if storeErr != nil {
			return state.Match{}, storeErr
		}
		record, err = store.Get(ctx, selected.project.ProjectID)
	} else {
		store, storeErr := openProjectStore(ctx, contextValue.Paths.StateDir)
		if storeErr != nil {
			return state.Match{}, storeErr
		}
		record, err = store.Get(ctx, selected.project.ProjectID)
	}
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return state.Match{}, err
	}
	if errors.Is(err, state.ErrNotFound) {
		record = domain.ProjectRecord{
			Schema: 1, IdentityVersion: selected.project.IdentityVersion,
			ProjectID: selected.project.ProjectID, Name: selected.project.Name,
			SourceKey: selected.project.SourceKey,
			YardPath:  state.YardPath(selected.project.ProjectID),
			Mode:      domain.ProjectMode(selected.project.Mode), SSHHost: contextValue.SSHHost,
			Target: selected.project.Target, RegistrySource: "yard",
		}
	}
	return state.Match{Yard: contextName, Record: record}, nil
}

func (cli *CLI) ownerYardRoute(
	ctx context.Context, loaded config.Loaded, hostID, yardName string,
) (string, domain.Context, error) {
	return cli.ownerYardRouteWithMode(ctx, loaded, hostID, yardName, false)
}

func (cli *CLI) ownerYardRouteReadOnly(
	ctx context.Context, loaded config.Loaded, hostID, yardName string,
) (string, domain.Context, error) {
	return cli.ownerYardRouteWithMode(ctx, loaded, hostID, yardName, true)
}

func (cli *CLI) ownerYardRouteWithMode(
	ctx context.Context, loaded config.Loaded, hostID, yardName string, readOnly bool,
) (string, domain.Context, error) {
	localHostID, _, err := configsync.ResolveHostID(
		loaded.Context.Paths.ConfigHome, loaded.Environment,
	)
	if err != nil {
		return "", domain.Context{}, err
	}
	if hostID == localHostID && loaded.Context.AccessKind != domain.AccessRemote {
		contextValue, err := cli.loadInventoryContext(yardName, loaded)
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
	discovered, legacyDiscovery := cli.discoveredOwners[hostID]
	if legacyDiscovery {
		connections = append(connections, discovered)
	}
	destination := ""
	var route ownerinventory.YardRoute
	for _, connection := range connections {
		if connection.HostID == hostID {
			effective, err := cli.effectiveOwnerConnection(ctx, loaded, connection)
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
		cli.env["SUBYARD_YARD_EXPLICIT"] != "" && cli.env["SUBYARD_YARD"] == loaded.Context.YardName {
		if route.SSHHost != "" && route.SSHHost != loaded.Context.SSHHost {
			return "", domain.Context{}, fmt.Errorf("%w: remote yard alias conflicts with the registered owner route", domain.ErrPlanStale)
		}
		return loaded.Context.YardName, loaded.Context, nil
	}
	// An explicitly selected remote registration can address this physical host.
	// Its owner yard still belongs to the remote config and data-plane authority.
	if hostID == localHostID {
		contextValue, err := cli.loadInventoryContext(yardName, loaded)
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
		cli.inventoryRoutes[routeKey] = config.Loaded{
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

// inventoryLoadError renders a configuration load refusal through the single
// config renderer, so inventory warnings never print values or absolute paths.
type inventoryLoadError struct {
	prefix, home string
	cause        error
}

func yardLoadError(name, home string, cause error) error {
	label := "a registered yard"
	if domain.SafeName(name) {
		label = fmt.Sprintf("%q", name)
	}
	return inventoryLoadError{prefix: "load yard " + label, home: home, cause: cause}
}

func (err inventoryLoadError) Error() string {
	return err.prefix + ": " + config.Diagnose(err.home, err.cause).Message("an input is invalid or unavailable")
}
func (err inventoryLoadError) Unwrap() error { return err.cause }

// legacyRouteResult reports a legacy route listing failure, unless it repeats the
// configuration source refusal the local inventory already reports.
func legacyRouteResult(results []ownerInventoryResult, home string, err error) []ownerInventoryResult {
	var legacy, local *config.SourceError
	if errors.As(err, &legacy) && errors.As(results[0].err, &local) && legacy.Path == local.Path {
		return results
	}
	return append(results, ownerInventoryResult{err: inventoryLoadError{prefix: "load legacy remote routes", home: home, cause: err}})
}
