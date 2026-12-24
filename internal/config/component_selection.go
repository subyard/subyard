package config

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// ComponentSelection is a projection of the same loaded resolver snapshot used
// by apply. Runtime health is deliberately supplied by the observing boundary.
type ComponentSelection struct {
	ID           string              `json:"id"`
	Kind         string              `json:"kind"`
	Requested    bool                `json:"requested"`
	Effective    bool                `json:"effective"`
	Eligible     bool                `json:"eligible"`
	Present      bool                `json:"selection_present"`
	Reason       string              `json:"reason"`
	SourceGroup  string              `json:"source_group"`
	Source       SettingResolution   `json:"source"`
	Overridden   []SettingResolution `json:"overridden"`
	Dependencies []string            `json:"dependency_reasons"`
}

// InstalledSettingScope and InstalledSettingRole mark an init-owned value taken
// from the installed record (applied snapshot or protected receipt) rather than
// from a configuration source. Active-release repair observes these values.
const (
	InstalledSettingScope = "release"
	InstalledSettingRole  = "activation context"
)

func ComponentSelectionSource(trace SettingTrace) (SettingResolution, []SettingResolution, string) {
	source := SettingResolution{Status: "unset"}
	overridden := []SettingResolution{}
	for _, resolution := range trace.Resolutions {
		if resolution.Status == "effective" {
			source = resolution
		} else {
			overridden = append(overridden, resolution)
		}
	}
	return source, overridden, sourceGroup(source)
}

// ProfileSourceGroup is the source group of one profile's deciding level.
func ProfileSourceGroup(step ProfileStep) string {
	return sourceGroup(SettingResolution{Scope: string(step.Scope), Role: step.Role})
}

func sourceGroup(source SettingResolution) string {
	group := "shipped defaults"
	switch {
	case source.Scope == "command":
		group = "command override"
	case source.Scope == InstalledSettingScope && source.Role == InstalledSettingRole:
		group = "installed configuration"
	case strings.Contains(source.Role, "Git"):
		group = "Git settings"
	case source.Role == "scalar settings" || source.Role == "file settings":
		group = "local overrides"
	}
	return group
}

func (loaded Loaded) IntegrationInventory() []ComponentSelection {
	names := map[string]bool{} // Values track descriptor retirement.
	for key := range loaded.Environment {
		if !strings.HasPrefix(key, "AGENT_") {
			continue
		}
		for _, suffix := range integrationMetadataSuffixes {
			if strings.HasSuffix(key, "_"+suffix) {
				names[strings.TrimSuffix(strings.TrimPrefix(key, "AGENT_"), "_"+suffix)] = false
				break
			}
		}
	}
	for _, declaration := range loaded.Catalog.Integrations() {
		names[declaration.Name] = declaration.Retired
	}
	source, overridden, group := ComponentSelectionSource(loaded.Settings["CODING_TOOL_INTEGRATIONS"])
	result := make([]ComponentSelection, 0, len(names))
	for name, retired := range names {
		entry := ComponentSelection{ID: name, Kind: "coding-integration", Requested: slices.Contains(loaded.Integrations.Requested, name),
			Effective: slices.Contains(loaded.Integrations.Effective, name), Eligible: loaded.Integrations.AllowsCodingTools && !retired,
			Present: loaded.Integrations.Present, Source: source, SourceGroup: group, Overridden: overridden,
			Dependencies: slices.Clone(loaded.Integrations.DependencyReasons[name])}
		switch {
		case retired:
			entry.Reason = "retired"
		case !entry.Eligible:
			entry.Reason = "role-restricted"
		case !entry.Requested && entry.Effective:
			entry.Reason = "dependency"
		case entry.Requested && group == "shipped defaults":
			entry.Reason = "inherited-default"
		case entry.Requested && group == "Git settings":
			entry.Reason = "Git-fallback"
		case entry.Requested:
			entry.Reason = "explicit-selection"
		case !entry.Present:
			entry.Reason = "selection-absent"
		default:
			entry.Reason = "excluded-by-replace-list"
		}
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

func (loaded Loaded) IntegrationSelectionExplanation() string {
	source, _, group := ComponentSelectionSource(loaded.Settings["CODING_TOOL_INTEGRATIONS"])
	explanation := fmt.Sprintf("yard %s: requested coding integrations [%s], effective [%s], from %s",
		loaded.Context.YardName, strings.Join(loaded.Integrations.Requested, " "), strings.Join(loaded.Integrations.Effective, " "), loaded.componentSelectionOrigin(source, group))
	if len(loaded.Integrations.Retired) != 0 {
		explanation += "; retired and ignored [" + strings.Join(loaded.Integrations.Retired, " ") + "]"
	}
	if len(loaded.Integrations.Unknown) != 0 {
		explanation += fmt.Sprintf("; %d unknown to this release and ignored", len(loaded.Integrations.Unknown))
	}
	return explanation
}

// An installed record has no configuration file; desired source changes that
// differ from it are listed separately as awaiting yard init.
func (loaded Loaded) componentSelectionOrigin(source SettingResolution, group string) string {
	if group == "installed configuration" {
		return "installed configuration (applied record)"
	}
	return fmt.Sprintf("%s (%s scope, %s:%d)", group, source.Scope, loaded.componentSelectionSourcePath(source), source.Line)
}

func (loaded Loaded) componentSelectionSourcePath(source SettingResolution) string {
	// A sealed candidate can be read through different process-owned directory
	// descriptors during inspection and convergence. Its shipped asset identity
	// is relative to that candidate, not the transient /proc pin used to read it.
	// Keep the original trace and all local source identities unchanged.
	if source.Scope == "default" && source.Role == "shipped defaults" && loaded.Context.Paths.RepositoryRoot != "" {
		relative, err := filepath.Rel(loaded.Context.Paths.RepositoryRoot, source.Path)
		if err == nil && !filepath.IsAbs(relative) && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(relative)
		}
	}
	return source.Path
}

func (loaded Loaded) EnvironmentProfileSelectionExplanation() string {
	source, _, group := ComponentSelectionSource(loaded.Settings["ENVIRONMENT_PROFILES"])
	changes := loaded.profileLevelChanges()
	if !loaded.EnvironmentProfiles.Present {
		if changes != "" {
			return fmt.Sprintf("yard %s: declared default environment profiles%s, effective [%s]", loaded.Context.YardName, changes, strings.Join(loaded.EnvironmentProfiles.Effective, " "))
		}
		return fmt.Sprintf("yard %s: environment profiles selection absent; effective declared defaults [%s]", loaded.Context.YardName, strings.Join(loaded.EnvironmentProfiles.Effective, " "))
	}
	requested := slices.DeleteFunc(slices.Clone(loaded.EnvironmentProfiles.Requested), func(name string) bool {
		return slices.Contains(loaded.EnvironmentProfiles.Unknown, name)
	})
	explanation := fmt.Sprintf("yard %s: requested environment profiles [%s], effective [%s], from %s",
		loaded.Context.YardName, strings.Join(requested, " "), strings.Join(loaded.EnvironmentProfiles.Effective, " "), loaded.componentSelectionOrigin(source, group)) + changes
	if len(loaded.EnvironmentProfiles.Unknown) != 0 {
		explanation += fmt.Sprintf("; %d unknown to this release and ignored", len(loaded.EnvironmentProfiles.Unknown))
	}
	return explanation
}

// profileLevelChanges names what additions and removals decide. A name this
// release does not know is never rendered.
func (loaded Loaded) profileLevelChanges() string {
	names := map[ProfileAction][]string{}
	for _, name := range slices.Sorted(maps.Keys(loaded.EnvironmentProfiles.Steps)) {
		steps := loaded.EnvironmentProfiles.Steps[name]
		if !UnknownProfile(loaded.Context.Paths.ConfigDir, loaded.Catalog, name) {
			action := steps[len(steps)-1].Action
			names[action] = append(names[action], name)
		}
	}
	changes := ""
	if added := names[ProfileAdded]; len(added) != 0 {
		changes += " with additions [" + strings.Join(added, " ") + "]"
	}
	if removed := names[ProfileRemoved]; len(removed) != 0 {
		changes += " without removed [" + strings.Join(removed, " ") + "]"
	}
	return changes
}
