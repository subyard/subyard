package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The profile set of a yard is folded over the settings layers in precedence
// order. ENVIRONMENT_PROFILES resets the set at its level; then the level's
// additions and its removals apply. Without a list the declared defaults of
// the yard are the initial set.
const (
	ProfileListSetting   = "ENVIRONMENT_PROFILES"
	ProfileAddSetting    = "ENVIRONMENT_PROFILES_ADD"
	ProfileRemoveSetting = "ENVIRONMENT_PROFILES_REMOVE"
)

var profileSelectionSettings = []string{ProfileListSetting, ProfileAddSetting, ProfileRemoveSetting}

// IsProfileSelectionSetting reports the settings that together select profiles.
func IsProfileSelectionSetting(name string) bool {
	return slices.Contains(profileSelectionSettings, name)
}

// ProfileLevel is one settings layer that can take part in the selection.
type ProfileLevel struct {
	Scope SettingScope
	Role  string
	Path  string
	// Values and Lines hold the settings the layer assigns, by setting name.
	Values map[string]string
	Lines  map[string]int
	layer  settingLayerID
}

// ProfileAction is what one level decides about one profile.
type ProfileAction string

const (
	ProfileDefault  ProfileAction = "default"
	ProfileListed   ProfileAction = "list"
	ProfileExcluded ProfileAction = "excluded"
	ProfileAdded    ProfileAction = "add"
	ProfileRemoved  ProfileAction = "remove"
)

// ProfileStep records one level's decision. The last step of a profile
// decides; the earlier ones are overridden.
type ProfileStep struct {
	Action  ProfileAction `json:"action"`
	Setting string        `json:"setting,omitempty"`
	Scope   SettingScope  `json:"scope,omitempty"`
	Role    string        `json:"role,omitempty"`
	Path    string        `json:"path,omitempty"`
	Line    int           `json:"line,omitempty"`
	layer   settingLayerID
}

// Selects reports whether the step leaves the profile in the set.
func (step ProfileStep) Selects() bool {
	return step.Action != ProfileExcluded && step.Action != ProfileRemoved
}

type profileFold struct {
	names   []string
	steps   map[string][]ProfileStep
	present bool
	reset   int // index of the last level with a list, or -1
}

// AppliesTo reports whether the level's additions and removals reach yard.
// Those of the shared and host levels belong to the yard default only.
func (level ProfileLevel) AppliesTo(yard string) bool {
	return level.Scope == ScopeYard || yard == "default"
}

// Git reports whether the level is stored in the Git settings source.
func (level ProfileLevel) Git() bool { return strings.HasPrefix(level.Role, "Git ") }

func (level ProfileLevel) operator() bool {
	return level.Role == "scalar settings" || level.Role == "Git scalar settings"
}

func (level ProfileLevel) step(action ProfileAction, setting string) ProfileStep {
	return ProfileStep{Action: action, Setting: setting, Scope: level.Scope, Role: level.Role,
		Path: level.Path, Line: level.Lines[setting], layer: level.layer}
}

func foldProfileLevels(yard string, defaults []string, levels []ProfileLevel) profileFold {
	fold := profileFold{names: slices.Clone(defaults), steps: map[string][]ProfileStep{}, reset: -1}
	record := func(name string, step ProfileStep) { fold.steps[name] = append(fold.steps[name], step) }
	for _, name := range defaults {
		record(name, ProfileStep{Action: ProfileDefault})
	}
	for index, level := range levels {
		if value, assigned := level.Values[ProfileListSetting]; assigned {
			listed := strings.Fields(value)
			for _, name := range fold.names {
				if !slices.Contains(listed, name) {
					record(name, level.step(ProfileExcluded, ProfileListSetting))
				}
			}
			for _, name := range listed {
				record(name, level.step(ProfileListed, ProfileListSetting))
			}
			fold.names, fold.present, fold.reset = listed, true, index
		}
		if !level.AppliesTo(yard) {
			continue
		}
		// A name in both settings of one level is removed.
		removed := strings.Fields(level.Values[ProfileRemoveSetting])
		for _, name := range strings.Fields(level.Values[ProfileAddSetting]) {
			if slices.Contains(removed, name) {
				continue
			}
			if !slices.Contains(fold.names, name) {
				fold.names = append(fold.names, name)
			}
			record(name, level.step(ProfileAdded, ProfileAddSetting))
		}
		for _, name := range removed {
			if slices.Contains(fold.names, name) {
				fold.names = slices.DeleteFunc(fold.names, func(selected string) bool { return selected == name })
				record(name, level.step(ProfileRemoved, ProfileRemoveSetting))
			}
		}
	}
	return fold
}

func (fold profileFold) last(name string) ProfileStep {
	if steps := fold.steps[name]; len(steps) != 0 {
		return steps[len(steps)-1]
	}
	return ProfileStep{}
}

// requested lists the selected profiles that a setting names, not the defaults.
func (fold profileFold) requested() []string {
	return slices.DeleteFunc(append([]string{}, fold.names...), func(name string) bool {
		return fold.last(name).Action == ProfileDefault
	})
}

// authored lists the profiles this yard names itself. Placement refusals apply
// only to them: a shared or host addition that a yard cannot take is
// ineligible there and does not make its configuration fail to load.
func (fold profileFold) authored() []string {
	return slices.DeleteFunc(fold.requested(), func(name string) bool {
		step := fold.last(name)
		return step.Action == ProfileAdded && step.Scope != ScopeYard
	})
}

func (settings Catalog) defaultProfiles(yard string) []string {
	var names []string
	for _, definition := range settings.Profiles() {
		if slices.Contains(definition.DefaultYards, yard) {
			names = append(names, definition.Name)
		}
	}
	return names
}

// profileLevels lists every operator settings layer, assigned or not, and any
// other layer that assigns a selection setting.
func (tracker *settingTracker) profileLevels() []ProfileLevel {
	var levels []ProfileLevel
	for _, layer := range tracker.layers {
		level := ProfileLevel{Scope: SettingScope(layer.Scope), Role: layer.Role, Path: layer.Path,
			Values: map[string]string{}, Lines: map[string]int{}, layer: layer.ID}
		for _, name := range profileSelectionSettings {
			for _, assignment := range tracker.assignments[name] {
				if assignment.Layer == layer.ID {
					level.Values[name], level.Lines[name] = assignment.Value, assignment.Line
				}
			}
		}
		if operatorSettingsLayer(layer) || len(level.Values) != 0 {
			levels = append(levels, level)
		}
	}
	return levels
}

// observeProfileLevels keeps which additions and removals take part, for the
// setting traces: several levels of these settings are effective together.
func (tracker *settingTracker) observeProfileLevels(yard string, levels []ProfileLevel, fold profileFold) {
	tracker.unions = map[string]settingUnion{}
	for _, name := range []string{ProfileAddSetting, ProfileRemoveSetting} {
		union := settingUnion{layers: map[settingLayerID]bool{}}
		var values []string
		for index, level := range levels {
			// A list resets the lower levels; its own level still adds and removes.
			if level.Values[name] == "" || index < fold.reset || !level.AppliesTo(yard) {
				continue
			}
			union.layers[level.layer] = true
			for _, value := range strings.Fields(level.Values[name]) {
				if !slices.Contains(values, value) {
					values = append(values, value)
				}
			}
		}
		union.value = strings.Join(values, " ")
		tracker.unions[name] = union
	}
}

// applyProfileLevels folds the loaded levels and replaces the raw list value
// with the names whose placement this yard answers for.
func (tracker *settingTracker) applyProfileLevels(yard string, values environment) []ProfileLevel {
	levels := tracker.profileLevels()
	fold := foldProfileLevels(yard, tracker.catalog.defaultProfiles(yard), levels)
	tracker.observeProfileLevels(yard, levels, fold)
	if authored := fold.authored(); fold.present || len(authored) != 0 {
		values[ProfileListSetting] = strings.Join(authored, " ")
	}
	return levels
}

// withProfileLevels resolves a planned selection without writing settings.
func (loaded Loaded) withProfileLevels(levels []ProfileLevel) (Loaded, error) {
	yard, configDir := loaded.Context.YardName, loaded.Context.Paths.ConfigDir
	loaded.Environment = cloneEnvironment(loaded.Environment)
	fold := foldProfileLevels(yard, loaded.Catalog.defaultProfiles(yard), levels)
	loaded.Environment[ProfileListSetting] = strings.Join(fold.authored(), " ")
	if err := validateProfileConstraints(configDir, yard, loaded.Environment); err != nil {
		return Loaded{}, err
	}
	selection, err := resolveEnvironmentProfiles(configDir, yard, loaded.Environment, loaded.Catalog, levels)
	if err != nil {
		return Loaded{}, err
	}
	loaded.EnvironmentProfiles = selection
	loaded.Environment[ProfileListSetting] = strings.Join(selection.Effective, " ")
	if err := validateHostListenerCollisions(loaded.Environment, loaded.Catalog); err != nil {
		return Loaded{}, err
	}
	return loaded, nil
}

// ProfileEdit is the change of one settings level that selects or drops one
// profile. Without assignments the level already decides so.
type ProfileEdit struct {
	Assignments []PersistentAssignment
	// List reports that the level keeps its own full list, which the edit
	// changes in place of the additions and removals.
	List   bool
	Loaded Loaded
}

// PlanProfileEdit plans the smallest edit of one level. A level with a full
// list keeps it and has the list edited; no level gains one. It refuses an
// edit that a higher level overrides, before anything is written.
func (loaded Loaded) PlanProfileEdit(scope SettingScope, git bool, name string, enable bool) (ProfileEdit, error) {
	yard := loaded.Context.YardName
	if scope != ScopeYard && yard != "default" {
		return ProfileEdit{}, fmt.Errorf("profile changes at %s scope apply only to yard default; select it with -Y default or use --scope yard", scope)
	}
	levels := slices.Clone(loaded.EnvironmentProfiles.Levels)
	index := loaded.profileLevelIndex(scope, git)
	if index < 0 {
		return ProfileEdit{}, fmt.Errorf("profile settings at %s scope are unavailable", scope)
	}
	level := levels[index]
	level.Values = maps.Clone(level.Values)
	levels[index] = level
	defaults := loaded.Catalog.defaultProfiles(yard)
	_, list := level.Values[ProfileListSetting]
	edit := ProfileEdit{List: list}
	selected := func(levels []ProfileLevel) bool {
		return slices.Contains(foldProfileLevels(yard, defaults, levels).names, name)
	}
	change := func(setting string, add bool) {
		values := strings.Fields(level.Values[setting])
		if slices.Contains(values, name) == add {
			return
		}
		if add {
			values = append(values, name)
		} else {
			values = slices.DeleteFunc(values, func(value string) bool { return value == name })
		}
		level.Values[setting] = strings.Join(values, " ")
		edit.Assignments = append(edit.Assignments, PersistentAssignment{Name: setting, Value: level.Values[setting]})
	}
	if enable {
		change(ProfileRemoveSetting, false)
		if !selected(levels[:index+1]) {
			if list {
				change(ProfileListSetting, true)
			} else {
				change(ProfileAddSetting, true)
			}
		}
	} else if selected(levels[:index+1]) {
		change(ProfileAddSetting, false)
		if list {
			change(ProfileListSetting, false)
		}
		if selected(levels[:index+1]) {
			change(ProfileRemoveSetting, true)
		}
	}
	if selected(levels) != enable {
		step := foldProfileLevels(yard, defaults, levels).last(name)
		return ProfileEdit{}, fmt.Errorf("%s decides profile %q for yard %s, so a change at %s scope would have no effect here; %s",
			step.Source(), name, yard, scope, step.unset(yard))
	}
	edit.Loaded = loaded
	if len(edit.Assignments) == 0 {
		return edit, nil
	}
	var err error
	edit.Loaded, err = loaded.withProfileLevels(levels)
	return edit, err
}

// ProfileRemovalAssignment is the one assignment at the local yard level that
// drops a profile. Recovery of an interrupted activation edits one setting.
func (loaded Loaded) ProfileRemovalAssignment(name string) (PersistentAssignment, error) {
	edit, err := loaded.PlanProfileEdit(ScopeYard, false, name, false)
	if err != nil || len(edit.Assignments) == 1 {
		return append(edit.Assignments, PersistentAssignment{})[0], err
	}
	values := loaded.EnvironmentProfiles.Levels[loaded.profileLevelIndex(ScopeYard, false)].Values
	if edit.List && len(edit.Assignments) == 0 {
		return PersistentAssignment{Name: ProfileListSetting, Value: values[ProfileListSetting]}, nil
	}
	removed := strings.Fields(values[ProfileRemoveSetting])
	if !slices.Contains(removed, name) {
		removed = append(removed, name)
	}
	return PersistentAssignment{Name: ProfileRemoveSetting, Value: strings.Join(removed, " ")}, nil
}

// ProfileSelectedWith reports whether a profile stays selected after one local
// or Git assignment; a nil value removes the assignment.
func (loaded Loaded) ProfileSelectedWith(scope SettingScope, git bool, setting string, value *string, profile string) bool {
	levels := slices.Clone(loaded.EnvironmentProfiles.Levels)
	if index := loaded.profileLevelIndex(scope, git); index >= 0 {
		levels[index].Values = maps.Clone(levels[index].Values)
		delete(levels[index].Values, setting)
		if value != nil {
			levels[index].Values[setting] = *value
		}
	}
	yard := loaded.Context.YardName
	return slices.Contains(foldProfileLevels(yard, loaded.Catalog.defaultProfiles(yard), levels).names, profile)
}

func (loaded Loaded) profileLevelIndex(scope SettingScope, git bool) int {
	return slices.IndexFunc(loaded.EnvironmentProfiles.Levels, func(level ProfileLevel) bool {
		return level.operator() && level.Scope == scope && level.Git() == git
	})
}

// Source names the setting and the level that made the decision.
func (step ProfileStep) Source() string {
	if step.Action == ProfileDefault {
		return "profile default"
	}
	storage := ""
	if strings.HasPrefix(step.Role, "Git ") {
		storage = "Git "
	}
	return fmt.Sprintf("%s (%s%s scope, %s:%d)", step.Setting, storage, step.Scope, step.Path, step.Line)
}

// unset names the command that removes the deciding assignment.
func (step ProfileStep) unset(yard string) string {
	level := ProfileLevel{Role: step.Role}
	if !level.operator() {
		return "remove that value first"
	}
	return "change it at that scope, or remove the whole setting with " + configUnsetCommand(yard, step.Setting, string(step.Scope), level.Git())
}

func configUnsetCommand(yard, name, scope string, git bool) string {
	storage := "--local"
	if git {
		storage = "--git"
	}
	return fmt.Sprintf("yard -Y %s config unset %s --scope %s %s", yard, name, scope, storage)
}

// ProfileListRemoval is the command that removes the saved full list that hides
// the shared, host and default profiles of yard default. It is "" elsewhere:
// a list of another yard hides nothing there.
func (loaded Loaded) ProfileListRemoval() (ProfileStep, string) {
	if loaded.Context.YardName != "default" {
		return ProfileStep{}, ""
	}
	levels := loaded.EnvironmentProfiles.Levels
	for index := len(levels) - 1; index >= 0; index-- {
		if _, assigned := levels[index].Values[ProfileListSetting]; assigned {
			if !levels[index].operator() {
				return ProfileStep{}, ""
			}
			step := levels[index].step(ProfileListed, ProfileListSetting)
			return step, configUnsetCommand("default", ProfileListSetting, string(step.Scope), levels[index].Git())
		}
	}
	return ProfileStep{}, ""
}
