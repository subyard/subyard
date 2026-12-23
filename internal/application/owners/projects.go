package owners

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/state"
)

func ProjectSelector(project, yard, hostID string) string {
	if yard == "default" {
		return project + "/" + hostID
	}
	return project + "/" + yard + "/" + hostID
}

func ProjectSelectorMatches(selector, project, yard, hostID string, fold bool) bool {
	equal := func(left, right string) bool {
		if fold {
			return domain.ProjectNamesEqual(left, right)
		}
		return left == right
	}
	return equal(selector, project) ||
		equal(selector, ProjectSelector(project, yard, hostID)) ||
		equal(selector, project+"/"+yard+"/"+hostID) ||
		equal(selector, yard+"/"+project) ||
		equal(selector, hostID+"/"+yard+"/"+project)
}

func (service Service) ResolveProject(
	ctx context.Context, loaded config.Loaded, selector string, explicit bool, force bool, readOnly bool,
) (state.Match, error) {
	if readOnly {
		results := service.AllReadOnly(ctx, loaded, force)
		return service.ResolveProjectFromInventories(ctx, loaded, selector, explicit, readOnly, results)
	}
	results := service.All(ctx, loaded, force)
	return service.ResolveProjectFromInventories(ctx, loaded, selector, explicit, readOnly, results)
}

func (service Service) ResolveProjectFromInventories(
	ctx context.Context,
	loaded config.Loaded,
	selector string,
	explicit bool,
	readOnly bool,
	results []Result,
) (state.Match, error) {
	for _, result := range results {
		if result.Err != nil && len(result.Inventory.Yards) == 0 {
			return state.Match{}, fmt.Errorf("refresh owner inventory: %w", result.Err)
		}
	}
	scopeHost, scopeYard := "", ""
	if explicit {
		scopeYard = loaded.Context.YardName
		if loaded.Context.AccessKind == domain.AccessLocal {
			scopeHost = results[0].Inventory.HostID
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
		for _, yard := range result.Inventory.Yards {
			if scopeHost != "" && (result.Inventory.HostID != scopeHost || yard.Name != scopeYard) {
				continue
			}
			for _, project := range yard.Projects {
				candidate := match{hostID: result.Inventory.HostID, yard: yard, project: project, err: result.Err}
				if ProjectSelectorMatches(
					selector, project.ProjectID, yard.Name, result.Inventory.HostID, false,
				) {
					exact = append(exact, candidate)
				}
				if ProjectSelectorMatches(
					selector, project.Name, yard.Name, result.Inventory.HostID, true,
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
			candidates = append(candidates, ProjectSelector(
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
		contextName, contextValue, err = service.YardRouteReadOnly(
			ctx, loaded, selected.hostID, selected.yard.Name,
		)
	} else {
		contextName, contextValue, err = service.YardRoute(
			ctx, loaded, selected.hostID, selected.yard.Name,
		)
	}
	if err != nil {
		return state.Match{}, err
	}
	var record domain.ProjectRecord
	if readOnly || contextValue.AccessKind == domain.AccessRemote {
		store, storeErr := state.OpenProjectsReadOnly(contextValue.Paths.StateDir)
		if storeErr != nil {
			return state.Match{}, storeErr
		}
		record, err = store.Get(ctx, selected.project.ProjectID)
	} else {
		store, storeErr := state.OpenProjects(ctx, contextValue.Paths.StateDir)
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

func (service Service) CleanupObsoleteProjectState(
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
		legacy, err := service.LoadYard(name, loaded)
		if err != nil {
			continue
		}
		store, err := state.OpenProjects(ctx, legacy.Context.Paths.StateDir)
		if err != nil {
			return err
		}
		if err := store.Delete(ctx, projectID); err != nil && !errors.Is(err, state.ErrNotFound) {
			return err
		}
	}
	return nil
}
