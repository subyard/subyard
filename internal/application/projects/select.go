package projects

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
)

// ResolveForCommand resolves a selector for a command on an existing project.
// readOnly keeps the resolution from migrating project records.
func (service Service) ResolveForCommand(
	ctx context.Context,
	loaded config.Loaded,
	selector string,
	explicit bool,
	force bool,
	readOnly bool,
) (state.Match, error) {
	if !ExplicitPath(selector) {
		return service.Owners.ResolveProject(ctx, loaded, selector, explicit, force, readOnly)
	}
	if explicit {
		selector = stripCurrentYardQualifier(selector, loaded.Context.YardName)
		var store ports.ProjectStore
		var err error
		if readOnly || loaded.Context.AccessKind == domain.AccessRemote {
			store, err = state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
		} else {
			store, err = state.OpenProjects(ctx, loaded.Context.Paths.StateDir)
		}
		if err != nil {
			return state.Match{}, err
		}
		match, resolveErr := service.ResolveLocal(ctx, loaded.Context, store, selector)
		if resolveErr == nil {
			return match, nil
		}
		return state.Match{}, resolveErr
	}
	if readOnly {
		return service.ResolveGlobalReadOnly(ctx, loaded.Context, selector)
	}
	return service.ResolveGlobal(ctx, loaded.Context, selector)
}

// ResolveLocal resolves a selector among one yard's projects.
func (service Service) ResolveLocal(
	ctx context.Context,
	yard domain.Context,
	store ports.ProjectStore,
	selector string,
) (state.Match, error) {
	if !ExplicitPath(selector) {
		return (state.Resolver{
			Stores: map[string]ports.ProjectStore{yard.YardName: store},
		}).Resolve(ctx, selector)
	}
	path := service.selectorPath(selector)
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return state.Match{}, err
	}
	realPath, err = filepath.Abs(realPath)
	if err != nil {
		return state.Match{}, err
	}
	records, err := store.List(ctx)
	if err != nil {
		return state.Match{}, err
	}
	matches := RecordsBySource(records, realPath)
	if len(matches) == 0 {
		return state.Match{}, fmt.Errorf("project path %q is not in yard %s", selector, yard.YardName)
	}
	if len(matches) > 1 {
		return state.Match{}, fmt.Errorf("%w: project path %q has %d records in yard %s",
			state.ErrAmbiguous, selector, len(matches), yard.YardName)
	}
	return state.Match{Yard: yard.YardName, Record: matches[0]}, nil
}

func (service Service) stores(ctx context.Context, yard domain.Context) (map[string]ports.ProjectStore, error) {
	names, err := config.YardNames(yard.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	stores := make(map[string]ports.ProjectStore, len(names))
	loaded := config.Loaded{Context: yard}
	for _, name := range names {
		contextForYard, err := service.loadYardContext(name, loaded)
		if err != nil {
			return nil, err
		}
		var store ports.ProjectStore
		if contextForYard.AccessKind == domain.AccessRemote {
			store, err = state.OpenProjectsReadOnly(contextForYard.Paths.StateDir)
		} else {
			store, err = state.OpenProjects(ctx, contextForYard.Paths.StateDir)
		}
		if err != nil {
			return nil, err
		}
		if _, err := store.List(ctx); err != nil {
			return nil, err
		}
		stores[name] = store
	}
	return stores, nil
}

func (service Service) storesReadOnly(
	ctx context.Context, yard domain.Context,
) (map[string]ports.ProjectStore, error) {
	names, err := config.YardNames(yard.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	stores := make(map[string]ports.ProjectStore, len(names))
	loaded := config.Loaded{Context: yard}
	for _, name := range names {
		contextForYard, loadErr := service.loadYardContext(name, loaded)
		if loadErr != nil {
			return nil, loadErr
		}
		store, storeErr := state.OpenProjectsReadOnly(contextForYard.Paths.StateDir)
		if storeErr != nil {
			return nil, storeErr
		}
		if _, listErr := store.List(ctx); listErr != nil {
			return nil, listErr
		}
		stores[name] = store
	}
	return stores, nil
}

func (service Service) ResolveGlobal(
	ctx context.Context,
	yard domain.Context,
	selector string,
) (state.Match, error) {
	stores, err := service.stores(ctx, yard)
	if err != nil {
		return state.Match{}, err
	}
	return service.resolveInStores(ctx, stores, selector)
}

func (service Service) ResolveGlobalReadOnly(
	ctx context.Context,
	yard domain.Context,
	selector string,
) (state.Match, error) {
	stores, err := service.storesReadOnly(ctx, yard)
	if err != nil {
		return state.Match{}, err
	}
	return service.resolveInStores(ctx, stores, selector)
}

func (service Service) resolveInStores(
	ctx context.Context,
	stores map[string]ports.ProjectStore,
	selector string,
) (state.Match, error) {
	resolver := state.Resolver{Stores: stores}
	if !ExplicitPath(selector) {
		return resolver.Resolve(ctx, selector)
	}
	path, err := filepath.EvalSymlinks(service.selectorPath(selector))
	if err != nil {
		return state.Match{}, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return state.Match{}, err
	}
	matches := make([]state.Match, 0)
	for yardName, store := range stores {
		records, listErr := store.List(ctx)
		if listErr != nil {
			return state.Match{}, listErr
		}
		for _, record := range RecordsBySource(records, path) {
			matches = append(matches, state.Match{Yard: yardName, Record: record})
		}
	}
	if len(matches) > 1 {
		yard := matches[0].Yard
		names := make([]string, 0, len(matches))
		for _, match := range matches {
			if match.Yard != yard {
				return state.Match{}, fmt.Errorf("%w: project path %q is registered in multiple yards",
					state.ErrAmbiguous, selector)
			}
			names = append(names, yard+"/"+match.Record.Name)
		}
		sort.Strings(names)
		return state.Match{}, fmt.Errorf(
			"%w: project path %q has multiple copies in yard %q; select by name: %s",
			state.ErrAmbiguous, selector, yard, strings.Join(names, ", "),
		)
	}
	if len(matches) == 0 {
		return state.Match{}, fmt.Errorf("project path %q is not in any yard", selector)
	}
	return matches[0], nil
}

// ExplicitPath reports whether a selector names a host path, not a project.
func ExplicitPath(selector string) bool {
	separator := string(filepath.Separator)
	return filepath.IsAbs(selector) || selector == "." || selector == ".." ||
		strings.HasPrefix(selector, "."+separator) ||
		strings.HasPrefix(selector, ".."+separator)
}

func (service Service) selectorPath(selector string) string {
	if filepath.IsAbs(selector) || service.WorkingDir == "" {
		return selector
	}
	return filepath.Join(service.WorkingDir, selector)
}

// RouteSource picks the yard that receives a project source: the explicit one,
// the only yard that already has it, or the selected yard.
func (service Service) RouteSource(
	ctx context.Context,
	yard domain.Context,
	source string,
	explicitTarget string,
) (string, error) {
	stores, err := service.storesReadOnly(ctx, yard)
	if err != nil {
		return "", err
	}
	if service.ExplicitYard() {
		if explicitTarget != "" && explicitTarget != yard.YardName {
			return "", domain.UsageError{Cause: fmt.Errorf("conflicting yard: context is -Y %s but @%s was given", yard.YardName, explicitTarget)}
		}
		return yard.YardName, nil
	}
	if explicitTarget != "" {
		if _, ok := stores[explicitTarget]; !ok {
			return "", fmt.Errorf("unknown yard %q", explicitTarget)
		}
		return explicitTarget, nil
	}
	matches := make([]string, 0)
	for name, store := range stores {
		records, err := store.List(ctx)
		if err != nil {
			return "", err
		}
		if len(RecordsBySource(records, source)) != 0 {
			matches = append(matches, name)
		}
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return yard.YardName, nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("this path is already in multiple yards (%s) — pick one with @<yard> or -Y <yard>",
			strings.Join(matches, " "))
	}
}

// RecordsBySource are the records of projects made from one source.
func RecordsBySource(
	records []domain.ProjectRecord,
	source string,
) []domain.ProjectRecord {
	result := make([]domain.ProjectRecord, 0)
	for _, record := range records {
		if record.SourceKey == state.SourceKey(source) ||
			record.SourceKey == "" && record.HostPath == source {
			result = append(result, record)
		}
	}
	return result
}

func stripCurrentYardQualifier(selector, yard string) string {
	prefix, rest, qualified := strings.Cut(selector, "/")
	if qualified && prefix == yard && rest != "" {
		return rest
	}
	return selector
}
