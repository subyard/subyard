package settings

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// AuthoringDefinition validates the setting for its scope. Operator
// scopes may only remove a profile-only setting, which the loader ignores,
// never assign it.
func AuthoringDefinition(catalog config.Catalog, action string, scope config.SettingScope, name string, syncable bool) (config.SettingDefinition, error) {
	if action == "set" && catalog.RetiredSetting(name) {
		return config.SettingDefinition{}, PublicRefusal("setting is retired and can no longer be set")
	}
	if !config.IsProfileOnlySetting(name) || scope == config.ScopeShipped {
		return catalog.ValidateSettingName(scope, name, syncable)
	}
	if action != "unset" {
		return config.SettingDefinition{}, PublicRefusal(name + " is declared only by environment profiles; select the profile instead")
	}
	return catalog.ValidateSettingName(config.ScopeShipped, name, syncable)
}

func SameSnapshot(left, right config.PersistentFileSnapshot) bool {
	return left.Exists == right.Exists && bytes.Equal(left.Content, right.Content)
}

// ScalarRefusal reports every independent refusal of one typed
// scalar write before planning.
func ScalarRefusal(loaded config.Loaded, definition config.SettingDefinition, request Request) error {
	syntax, writable := scalarSyntaxRefusal(loaded.Catalog, definition, request)
	refusals := []error{syntax}
	if writable {
		if request.Action == "set" && request.Name == "CODING_TOOL_INTEGRATIONS" {
			refusals = append(refusals, loaded.Catalog.CheckSelectableIntegrations(strings.Fields(request.Value)))
		}
		refusals = append(refusals, scalarStateRefusals(loaded, request)...)
	}
	return domain.CollectRefusals(refusals...)
}

// scalarSyntaxRefusal checks one value on its own. A setting that
// cannot be written this way is not writable, so state checks do not apply.
func scalarSyntaxRefusal(catalog config.Catalog, definition config.SettingDefinition, request Request) (error, bool) {
	if request.Git && (!definition.Syncable || definition.Sensitive) {
		return PublicRefusal(request.Name + " cannot be saved in Git"), false
	}
	if definition.Kind != config.SettingScalar {
		return PublicRefusal(request.Name + " is a file setting; use config import or config edit"), false
	}
	if request.Action == "set" {
		return catalog.ValidateSetting(request.Scope, request.Name, request.Value, request.Git), true
	}
	return nil, true
}

// scalarStateRefusals checks one value against the configuration state
// it must be consistent with: the current state for a single write, or the
// combined target state for a batch.
func scalarStateRefusals(state config.Loaded, request Request) []error {
	var refusals []error
	if request.Action == "set" && request.Name == "CODING_TOOL_INTEGRATIONS" {
		requested := strings.Fields(request.Value)
		if _, err := state.Catalog.ResolveIntegrationSelection(state.Environment, requested); err != nil {
			refusals = append(refusals, err)
		}
		refusals = append(refusals, integrationRoleRefusal(state, request))
	}
	if request.Scope == config.ScopeYard && request.Name == "YARD_TEMPLATE" {
		refusals = append(refusals, config.ValidateYardTemplateIntegrations(state, request.Value))
	}
	return refusals
}

func integrationRoleRefusal(state config.Loaded, request Request) error {
	if request.Scope == config.ScopeYard && !state.Integrations.AllowsCodingTools && strings.TrimSpace(request.Value) != "" {
		return domain.NewConfigRefusal(domain.ConfigRoleForbidsCodingTools)
	}
	return nil
}

// Git assignments are also checked against their combined resolver state.
func (service *Service) GitScalarsRefusal(loaded config.Loaded, requests []Request) error {
	var refusals []error
	seen := make(map[string]string, len(requests))
	for _, request := range requests {
		definition, err := AuthoringDefinition(loaded.Catalog, request.Action, request.Scope, request.Name, false)
		if err != nil {
			refusals = append(refusals, NamedRefusal{request.Name, err})
			continue
		}
		if prior, ok := seen[definition.Name]; ok {
			refusals = append(refusals, PublicRefusal(prior+" and "+request.Name+" assign the same setting"))
		}
		seen[definition.Name] = request.Name
		syntax, writable := scalarSyntaxRefusal(loaded.Catalog, definition, request)
		refusals = append(refusals, syntax)
		if writable && definition.Name == "CODING_TOOL_INTEGRATIONS" {
			refusals = append(refusals, loaded.Catalog.CheckSelectableIntegrations(strings.Fields(request.Value)))
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return Usage(err)
	}
	target, err := service.gitScalarsTarget(loaded, requests)
	if err != nil {
		return fmt.Errorf("combined configuration: %w", err)
	}
	for _, request := range requests {
		refusals = append(refusals, scalarStateRefusals(target, request)...)
	}
	return domain.CollectRefusals(refusals...)
}

// gitScalarsTarget loads the selected yard with the assignments applied
// to the Git settings cache of their scope, keeping every other layer.
func (service *Service) gitScalarsTarget(loaded config.Loaded, requests []Request) (config.Loaded, error) {
	paths := loaded.Context.Paths
	yard := loaded.Context.YardName
	if yard == "" {
		yard = "default"
	}
	root := filepath.Join(paths.ConfigHome, filepath.FromSlash(config.GitSettingsRelativePath))
	path := filepath.Join(root, "config.env")
	switch requests[0].Scope {
	case config.ScopeShared:
		path = filepath.Join(root, "overrides", "shared", "config.env")
	case config.ScopeYard:
		path = filepath.Join(root, "yards", yard, "config.env")
	}
	content, err := ReadInput(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return config.Loaded{}, err
	}
	content, err = service.Catalog.EditPersistentAssignmentsContent(path, content, Assignments(requests))
	if err != nil {
		return config.Loaded{}, err
	}
	draft, err := writeDraft(content)
	if err != nil {
		return config.Loaded{}, err
	}
	defer os.Remove(draft)
	environment := maps.Clone(service.Environment)
	selectRoots(environment, paths)
	return config.Load(config.LoadOptions{Resources: service.ResourceRegistry, RepositoryRoot: service.RepositoryRoot,
		OperatorHome: paths.OperatorHome, YardName: yard, Environment: environment, FileOverrides: map[string]string{path: draft}})
}

func ScalarPath(
	loaded config.Loaded,
	scope config.SettingScope,
) (string, error) {
	switch scope {
	case config.ScopeShared:
		return filepath.Join(
			loaded.Context.Paths.ConfigHome, "overrides", "shared", "config.env",
		), nil
	case config.ScopeHost:
		return filepath.Join(loaded.Context.Paths.ConfigHome, "config.env"), nil
	case config.ScopeYard:
		return config.LocalYardSettingsFile(filepath.Join(loaded.Context.Paths.ConfigHome, "yards"), cmp.Or(loaded.Context.YardName, "default"))
	default:
		return "", errors.New("unsupported persistent scope")
	}
}

func ReadSnapshot(root, path string) (config.PersistentFileSnapshot, error) {
	snapshot, err := config.ReadPersistentFileSnapshot(root, path)
	if errors.Is(err, os.ErrNotExist) {
		return config.PersistentFileSnapshot{}, nil
	}
	return snapshot, err
}
