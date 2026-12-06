package ownerinventory

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// AliasRegistrations are the controller registrations that name owner yards:
// alias registrations and credential peers. Yards names the owner yards
// addressed at one destination. Move points every registration there that
// addresses old at renamed and returns a notice for each one it leaves for
// the operator; one already moved is left alone, so a repeated adoption
// changes nothing.
type AliasRegistrations interface {
	Yards(destination string) ([]string, error)
	Move(destination, old, renamed string) ([]string, error)
}

// YardRename is one owner-side yard rename a controller follows.
type YardRename struct{ Old, New string }

// PlanYardAdoption is pure. known are the controller yard names that carry
// state for this owner (routes, routing directories and aliases). A name
// follows a rename only when the previous snapshot served it with an ID that
// the current inventory serves under one other name, and the name itself is
// gone. Otherwise the name wins.
func PlanYardAdoption(known []string, previous, current domain.OwnerInventory) []YardRename {
	previousID := map[string]string{}
	for _, yard := range previous.Yards {
		previousID[yard.Name] = yard.ID
	}
	served := map[string]bool{}
	byID := map[string][]string{}
	for _, yard := range current.Yards {
		served[yard.Name] = true
		if yard.ID != "" {
			byID[yard.ID] = append(byID[yard.ID], yard.Name)
		}
	}
	names := slices.Clone(known)
	slices.Sort(names)
	var renames []YardRename
	for _, name := range slices.Compact(names) {
		id := previousID[name]
		if served[name] || id == "" || len(byID[id]) != 1 {
			continue
		}
		renames = append(renames, YardRename{Old: name, New: byID[id][0]})
	}
	return renames
}

// AdoptYardRenames follows the owner-side yard renames between the cached
// snapshot and the one a trusted refresh just fetched: each renamed yard's
// route, routing directory and aliases move to the new name. Every move is
// skipped once done, so a refresh that fails here keeps its previous snapshot
// and the next one repeats the adoption. Controller state already present
// under the new name wins; the returned conflicts name what stayed behind.
func (store Connections) AdoptYardRenames(connection Connection, snapshot Snapshot, aliases AliasRegistrations) ([]string, error) {
	releaseMutation, err := store.acquireHostMutations(context.Background(), []string{connection.HostID}, true, false)
	if err != nil {
		return nil, err
	}
	defer releaseMutation()
	connectionsMu.Lock()
	defer connectionsMu.Unlock()
	release, err := store.lock()
	if err != nil {
		return nil, err
	}
	defer release()
	if err := store.recoverPendingLocked(connection.HostID); err != nil {
		return nil, err
	}
	previous, err := store.cache().Read(connection.HostID)
	if err != nil {
		// Without a previous snapshot there is no ID to follow.
		return nil, nil
	}
	// The caller may hold an effective connection with compatibility routes;
	// only the persisted registration is adopted.
	registered, err := store.list()
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(registered, func(current Connection) bool {
		return current.HostID == connection.HostID && current.Destination == connection.Destination
	})
	if index < 0 {
		return nil, nil
	}
	connection = registered[index]
	routing := store.routingPath(connection.HostID)
	known := slices.Collect(maps.Keys(connection.Yards))
	if entries, err := os.ReadDir(routing); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && domain.SafeName(entry.Name()) {
				known = append(known, entry.Name())
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// Registrations are read only when the owner renamed a yard it served,
	// so an unreadable alias or credential peer fails only that adoption.
	served := make([]string, 0, len(previous.Inventory.Yards))
	for _, yard := range previous.Inventory.Yards {
		served = append(served, yard.Name)
	}
	if aliases != nil && len(PlanYardAdoption(served, previous.Inventory, snapshot.Inventory)) > 0 {
		names, err := aliases.Yards(connection.Destination)
		if err != nil {
			return nil, fmt.Errorf("read alias registrations: %w", err)
		}
		known = append(known, names...)
	}
	var conflicts []string
	conflict := func(rename YardRename, what string) {
		conflicts = append(conflicts, fmt.Sprintf("OwnerHost %s yard %s was renamed to %s, but %s of %s already exists; the controller keeps %s under %s",
			connection.HostID, rename.Old, rename.New, what, rename.New, what, rename.Old))
	}
	renames := PlanYardAdoption(known, previous.Inventory, snapshot.Inventory)
	updated := connection
	updated.Yards = maps.Clone(connection.Yards)
	for _, rename := range renames {
		if route, ok := updated.Yards[rename.Old]; ok {
			if _, taken := updated.Yards[rename.New]; taken {
				conflict(rename, "the route")
			} else {
				updated.Yards[rename.New] = route
				delete(updated.Yards, rename.Old)
			}
		}
	}
	if !maps.Equal(updated.Yards, connection.Yards) {
		if err := store.writeConnectionFile(updated); err != nil {
			return conflicts, err
		}
	}
	for _, rename := range renames {
		oldPath, newPath := filepath.Join(routing, rename.Old), filepath.Join(routing, rename.New)
		if _, err := os.Lstat(oldPath); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return conflicts, err
		}
		if _, err := os.Lstat(newPath); err == nil {
			conflict(rename, "the routing state")
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return conflicts, err
		}
		if err := store.hitIO(ownerIORoutingRename); err != nil {
			return conflicts, err
		}
		if err := os.Rename(oldPath, newPath); err != nil {
			return conflicts, err
		}
		if err := store.syncDirectory(routing); err != nil {
			return conflicts, err
		}
	}
	if aliases != nil {
		for _, rename := range renames {
			notices, err := aliases.Move(connection.Destination, rename.Old, rename.New)
			conflicts = append(conflicts, notices...)
			if err != nil {
				return conflicts, fmt.Errorf("move the aliases of yard %s: %w", rename.Old, err)
			}
		}
	}
	return conflicts, nil
}

// MoveAliasYard points one controller alias registration from owner yard old
// to renamed by rewriting only its OWNER_YARD_NAME assignment; every other
// line, the file mode, owner and access ACL stay. The write holds the
// configuration root lock and replaces only the file it read. An alias that
// is gone, no longer a regular file or addresses another yard is left alone.
func MoveAliasYard(configHome, path, old, renamed string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return nil
	}
	if err != nil {
		return err
	}
	before, err := config.ReadPersistentFileSnapshot(configHome, path)
	if err != nil || !before.Exists {
		return err
	}
	assignments, err := config.ParsePersistentAssignments(path, before.Content)
	if err != nil {
		return err
	}
	value := "default"
	for _, assignment := range assignments {
		if assignment.Name == "OWNER_YARD_NAME" && assignment.Value != "" {
			value = assignment.Value
		}
	}
	if value != old {
		return nil
	}
	after, err := config.Catalog{}.EditPersistentAssignmentsContent(path, before.Content, []config.PersistentAssignment{{Name: "OWNER_YARD_NAME", Value: renamed}})
	if err != nil {
		return err
	}
	return config.CompareAndSwapLocalSettingsFile(configHome, path, before, after)
}
