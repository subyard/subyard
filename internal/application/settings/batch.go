package settings

import (
	"fmt"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func checkBatchTarget(loaded config.Loaded, scope config.SettingScope) (string, *config.PersistentFileSnapshot, error) {
	home := loaded.Context.Paths.ConfigHome
	storageErr := config.CheckLocalBatchStorage(home)
	path, err := ScalarPath(loaded, scope)
	if err != nil {
		return "", nil, domain.CollectOrderedRefusals(storageErr, Usage(err))
	}
	snapshot, err := ReadSnapshot(home, path)
	if err != nil {
		return path, nil, domain.CollectOrderedRefusals(storageErr, err)
	}
	return path, &snapshot, storageErr
}

func CheckBatchAssignments(catalog config.Catalog, requests []Request) ([]config.LocalBatchAssignment, []error) {
	seen := make(map[string]int, len(requests))
	assignments := make([]config.LocalBatchAssignment, len(requests))
	refusals := make([]error, len(requests))
	for index, request := range requests {
		name := config.CanonicalSettingName(request.Name)
		first, repeated := seen[name]
		if !repeated {
			seen[name] = index
		}
		var checks []error
		var repeatedIDs error
		if repeated {
			message := "multiple arguments assign the same setting"
			_, firstSafe := domain.ConfigSettingName(requests[first].Name)
			_, currentSafe := domain.ConfigSettingName(request.Name)
			if firstSafe && currentSafe {
				message = requests[first].Name + " and " + request.Name + " assign the same setting"
			}
			checks = append(checks, PublicRefusal(message))
			assignments[first].Valid = false
		}
		assignment := &assignments[index]
		assignment.PersistentAssignment = config.PersistentAssignment{Name: name, Value: request.Value}
		definition, err := AuthoringDefinition(catalog, request.Action, request.Scope, request.Name, false)
		if err != nil {
			checks = append(checks, NamedRefusal{request.Name, err})
		} else {
			syntax, writable := scalarSyntaxRefusal(catalog, definition, request)
			assignment.Writable, assignment.Valid = writable, writable && syntax == nil && !repeated
			checks = append(checks, syntax)
			if writable && name == "CODING_TOOL_INTEGRATIONS" {
				ids := strings.Fields(assignment.Value)
				retired := catalog.CheckSelectableIntegrations(ids)
				repeatedIDs = catalog.CheckRepeatedIntegrations(ids)
				assignment.Valid = assignment.Valid && retired == nil && repeatedIDs == nil
				checks = append(checks, retired)
			}
		}
		if err := domain.CollectRefusals(checks...); err != nil {
			refusals[index] = Usage(err)
		}
		refusals[index] = domain.CollectRefusals(refusals[index], repeatedIDs)
	}
	return assignments, refusals
}

func (service *Service) checkBatchConstraints(loaded config.Loaded, scope config.SettingScope, path string, baseline *config.PersistentFileSnapshot, assignments []config.LocalBatchAssignment, locked bool) ([]error, error) {
	paths := loaded.Context.Paths
	refusals := make([]error, len(assignments))
	names := []string{loaded.Context.YardName}
	var constraints []error
	if scope != config.ScopeYard {
		var err error
		names, err = config.LocalBatchYardNames(paths.ConfigHome)
		constraints = append(constraints, err)
	}
	environment := service.prospectiveEnvironment(loaded)
	for _, name := range names {
		perAssignment, err := loaded.Catalog.CheckLocalBatchConstraints(config.LoadOptions{
			Resources: service.ResourceRegistry, RepositoryRoot: service.RepositoryRoot,
			OperatorHome: paths.OperatorHome, YardName: name, Environment: environment, ConfigLocked: locked,
		}, scope, path, baseline, assignments)
		for index, refusal := range perAssignment {
			refusals[index] = domain.CollectRefusals(refusals[index], refusal)
		}
		if err != nil {
			constraints = append(constraints, fmt.Errorf("yard %s: %w", name, err))
		}
	}
	return refusals, domain.CollectOrderedRefusals(constraints...)
}
