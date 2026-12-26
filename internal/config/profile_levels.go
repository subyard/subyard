package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The profile set of a yard starts from its declared defaults. In each settings
// layer, in precedence order, a list resets it, then additions and removals apply.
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
	// saved marks an operator's settings file, git one of the Git source.
	saved, git bool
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
	Action     ProfileAction `json:"action"`
	Setting    string        `json:"setting,omitempty"`
	Scope      SettingScope  `json:"scope,omitempty"`
	Role       string        `json:"role,omitempty"`
	Path       string        `json:"path,omitempty"`
	Line       int           `json:"line,omitempty"`
	layer      settingLayerID
	saved, git bool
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

func (level ProfileLevel) step(action ProfileAction, setting string) ProfileStep {
	return ProfileStep{Action: action, Setting: setting, Scope: level.Scope, Role: level.Role,
		Path: level.Path, Line: level.Lines[setting], layer: level.layer, saved: level.saved, git: level.git}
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
			for _, name := range without(fold.names, listed...) {
				record(name, level.step(ProfileExcluded, ProfileListSetting))
			}
			for _, name := range listed {
				record(name, level.step(ProfileListed, ProfileListSetting))
			}
			fold.names, fold.present, fold.reset = listed, true, index
		}
		if !level.AppliesTo(yard) {
			continue
		}
		for _, name := range strings.Fields(level.Values[ProfileAddSetting]) {
			fold.names = append(fold.names, without([]string{name}, fold.names...)...)
			record(name, level.step(ProfileAdded, ProfileAddSetting))
		}
		for _, name := range strings.Fields(level.Values[ProfileRemoveSetting]) {
			if slices.Contains(fold.names, name) {
				fold.names = without(fold.names, name)
				record(name, level.step(ProfileRemoved, ProfileRemoveSetting))
			}
		}
	}
	return fold
}

// without copies names and leaves out the dropped ones.
func without(names []string, dropped ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(dropped, name) })
}

// foldProfiles folds planned levels of the loaded yard.
func (loaded Loaded) foldProfiles(levels []ProfileLevel) profileFold {
	return foldProfileLevels(loaded.Context.YardName, loaded.Catalog.defaultProfiles(loaded.Context.YardName), levels)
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

// profileLevels lists all six operator layers and any other that assigns a selection setting.
func (tracker *settingTracker) profileLevels() []ProfileLevel {
	var levels []ProfileLevel
	for _, layer := range tracker.layers {
		level := ProfileLevel{Scope: SettingScope(layer.Scope), Role: layer.Role, Path: layer.Path,
			Values: map[string]string{}, Lines: map[string]int{}, layer: layer.ID,
			saved: operatorSettingsLayer(layer), git: strings.HasPrefix(layer.Role, "Git ")}
		for _, name := range profileSelectionSettings {
			for _, assignment := range tracker.assignments[name] {
				if assignment.Layer == layer.ID {
					level.Values[name], level.Lines[name] = assignment.Value, assignment.Line
				}
			}
		}
		if level.saved || len(level.Values) != 0 {
			levels = append(levels, level)
		}
	}
	return levels
}

// observeProfileLevels records for the setting traces which additions and removals take part.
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
			values = append(values, without(strings.Fields(level.Values[name]), values...)...)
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
	loaded.Environment[ProfileListSetting] = strings.Join(loaded.foldProfiles(levels).authored(), " ")
	if err := validateProfileConstraints(configDir, yard, loaded.Environment); err != nil {
		return Loaded{}, err
	}
	selection, err := resolveEnvironmentProfiles(configDir, yard, loaded.Environment, loaded.Catalog, levels, nil)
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

// ProfileEdit selects or drops one profile at one settings level. Without
// assignments the level already decides so.
type ProfileEdit struct {
	Assignments []PersistentAssignment
	List        bool // the level has its own full list, which the edit changes
	Loaded      Loaded
}

// Describe names the saved assignments.
func (edit ProfileEdit) Describe() string {
	var changes []string
	for _, assignment := range edit.Assignments {
		changes = append(changes, assignment.Name+"=["+assignment.Value+"]")
	}
	return strings.Join(changes, ", ")
}

// PlanProfileEdit plans the smallest edit of one level. A level with a full
// list keeps it and has the list edited; no level gains one. It refuses an
// edit that a higher level overrides or a higher list hides, before anything
// is written.
func (loaded Loaded) PlanProfileEdit(scope SettingScope, git bool, name string, enable bool) (ProfileEdit, error) {
	yard := loaded.Context.YardName
	if scope != ScopeYard && yard != "default" {
		return ProfileEdit{}, fmt.Errorf("profile changes at %s scope apply only to yard default; select it with -Y default or use --scope yard", scope)
	}
	index := loaded.profileLevelIndex(scope, git)
	levels, values := loaded.editableProfileLevel(index)
	_, list := values[ProfileListSetting]
	edit := ProfileEdit{List: list}
	selected := func(levels []ProfileLevel) bool {
		return slices.Contains(loaded.foldProfiles(levels).names, name)
	}
	change := func(setting string, add bool) {
		old := strings.Fields(values[setting])
		if slices.Contains(old, name) == add {
			return
		}
		names := without(old, name)
		if add {
			names = append(names, name)
		}
		// An empty list still selects nothing; an empty addition or removal says nothing.
		unset := len(names) == 0 && setting != ProfileListSetting
		if values[setting] = strings.Join(names, " "); unset {
			delete(values, setting)
		}
		edit.Assignments = append(edit.Assignments, PersistentAssignment{Name: setting, Value: strings.Join(names, " "), Unset: unset})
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
	fold := loaded.foldProfiles(levels)
	step, hidden := fold.last(name), selected(levels) != enable
	if !hidden && len(edit.Assignments) != 0 && fold.reset > index {
		step, hidden = levels[fold.reset].step(ProfileListed, ProfileListSetting), true
	}
	if hidden {
		remedy := "remove that value first"
		if step.saved {
			remedy = "change it at that scope"
			if step.Setting != ProfileListSetting {
				remedy += ", or remove the whole setting with " + configUnsetCommand(yard, step.Setting, string(step.Scope), step.git)
			} else if _, commands := loaded.ProfileListRemoval(); len(commands) != 0 {
				remedy += ", or drop the full list with " + strings.Join(commands, " && ")
			}
		}
		return ProfileEdit{}, fmt.Errorf("%s decides profile %q for yard %s, so a change at %s scope would have no effect here; %s",
			step.Source(), name, yard, scope, remedy)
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
func (loaded Loaded) ProfileRemovalAssignment(name string) PersistentAssignment {
	setting, values := ProfileRemoveSetting, loaded.EnvironmentProfiles.Levels[loaded.profileLevelIndex(ScopeYard, false)].Values
	if _, list := values[ProfileListSetting]; list && !slices.Contains(strings.Fields(values[ProfileAddSetting]), name) {
		setting = ProfileListSetting
	}
	names := without(strings.Fields(values[setting]), name)
	if setting == ProfileRemoveSetting {
		names = append(names, name)
	}
	return PersistentAssignment{Name: setting, Value: strings.Join(names, " ")}
}

// ProfileSelectedWith reports whether a profile stays selected after one local
// or Git assignment; a nil value removes the assignment.
func (loaded Loaded) ProfileSelectedWith(scope SettingScope, git bool, setting string, value *string, profile string) bool {
	levels, values := loaded.editableProfileLevel(loaded.profileLevelIndex(scope, git))
	if delete(values, setting); value != nil {
		values[setting] = *value
	}
	return slices.Contains(loaded.foldProfiles(levels).names, profile)
}

// editableProfileLevel copies the levels with one level's values to change.
func (loaded Loaded) editableProfileLevel(index int) ([]ProfileLevel, map[string]string) {
	levels := slices.Clone(loaded.EnvironmentProfiles.Levels)
	levels[index].Values = maps.Clone(levels[index].Values)
	return levels, levels[index].Values
}

func (loaded Loaded) profileLevelIndex(scope SettingScope, git bool) int {
	return slices.IndexFunc(loaded.EnvironmentProfiles.Levels, func(level ProfileLevel) bool {
		return level.saved && level.Scope == scope && level.git == git
	})
}

// Source names the setting and the level that made the decision.
func (step ProfileStep) Source() string {
	if step.Action == ProfileDefault {
		return "profile default"
	}
	storage := ""
	if step.git {
		storage = "Git "
	}
	return fmt.Sprintf("%s (%s%s scope, %s:%d)", step.Setting, storage, step.Scope, step.Path, step.Line)
}

func configUnsetCommand(yard, name, scope string, git bool) string {
	return fmt.Sprintf("yard -Y %s config unset %s --scope %s %s", yard, name, scope, storageFlag(git))
}

func storageFlag(git bool) string {
	if git {
		return "--git"
	}
	return "--local"
}

// ProfileListRemoval finds the saved full list that hides the shared, host and
// default profiles of yard default, with the commands that drop it. They first
// save the profiles that only the list selects as additions of the yard. There
// are none elsewhere: a list of another yard hides nothing there.
func (loaded Loaded) ProfileListRemoval() (ProfileStep, []string) {
	levels := loaded.EnvironmentProfiles.Levels
	fold := loaded.foldProfiles(levels)
	if loaded.Context.YardName != "default" || fold.reset < 0 || !levels[fold.reset].saved {
		return ProfileStep{}, nil
	}
	step := levels[fold.reset].step(ProfileListed, ProfileListSetting)
	levels, values := loaded.editableProfileLevel(fold.reset)
	delete(values, ProfileListSetting)
	lost := without(fold.names, loaded.foldProfiles(levels).names...)
	var commands []string
	if index := loaded.profileLevelIndex(ScopeYard, step.git); len(lost) != 0 {
		// The assignment replaces the yard's additions, so it repeats them.
		added := without(strings.Fields(levels[index].Values[ProfileAddSetting]), lost...)
		commands = append(commands, fmt.Sprintf("yard -Y default config set %s '%s' --scope yard %s", ProfileAddSetting,
			strings.Join(append(added, lost...), " "), storageFlag(step.git)))
	}
	return step, append(commands, configUnsetCommand("default", ProfileListSetting, string(step.Scope), step.git))
}
