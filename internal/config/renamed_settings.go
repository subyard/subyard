package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// RenamedAssignment is one copy of a former setting's value under its
// current name in a local yard registration.
type RenamedAssignment struct {
	Path, From, To string
	Line           int
}

func (assignment RenamedAssignment) String() string {
	return fmt.Sprintf("%s:%d: %s is now %s; update adds %s with the same value and keeps %s for rollback", assignment.Path, assignment.Line, assignment.From, assignment.To, assignment.To, assignment.From)
}

// IntroducedAssignment is one preset value a local yard registration receives
// for a setting its profile's preset gained after the yard was registered.
type IntroducedAssignment struct {
	Path, Profile, Name, Value string
}

func (assignment IntroducedAssignment) String() string {
	return fmt.Sprintf("%s: profile %s now presets %s; update adds %s=%s", assignment.Path, assignment.Profile, assignment.Name, assignment.Name, assignment.Value)
}

// RenamedSettingsFile is the planned edit of one local yard registration.
type RenamedSettingsFile struct {
	Path     string
	Expected PersistentFileSnapshot
	Desired  []byte
}

// RenamedSettingsPlan copies each declared former setting into its current
// name and adds each declared introduced preset value. The former assignment
// stays, so an earlier release keeps reading it.
type RenamedSettingsPlan struct {
	Files      []RenamedSettingsFile
	Renamed    []RenamedAssignment
	Introduced []IntroducedAssignment
}

// PlanRenamedSettings does not change files. A rename applies to a local yard
// registration that selects the declaring profile in its own literal
// ENVIRONMENT_PROFILES, assigns the former name once with a valid value and
// does not assign the current name. An introduced setting applies to such a
// registration when no local, Git, host or shared settings file assigns it.
// Anything else is left to ordinary configuration loading and its diagnostics.
func (settings Catalog) PlanRenamedSettings(home string, files *ProspectiveFiles) (RenamedSettingsPlan, error) {
	plan := RenamedSettingsPlan{}
	if len(settings.renamed) == 0 && len(settings.introduced) == 0 {
		return plan, nil
	}
	read := func(path string) (PersistentFileSnapshot, error) {
		snapshot, handled, err := files.snapshot(path)
		if !handled && err == nil {
			snapshot, err = ReadPersistentFileSnapshot(home, path)
		}
		if errors.Is(err, os.ErrNotExist) {
			return PersistentFileSnapshot{}, nil
		}
		return snapshot, err
	}
	var yards []string
	if files != nil && files.Yards != nil {
		yards = slices.Clone(files.Yards)
	} else {
		var err error
		if yards, err = YardNames(home); err != nil {
			return plan, err
		}
	}
	var refusals []error
	// One host-wide refusal for every yard; Apply checks each target again under the root lock.
	var writable error
	writableChecked := false
	for _, yard := range yards {
		if yard == "default" || !domain.SafeName(yard) {
			continue
		}
		expected, path, err := ReadLocalYardSettingsSnapshot(home, yard, read)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		// A projected file without a native identity is planned by its own owner.
		if !expected.Exists || expected.Identity == (PersistentFileIdentity{}) {
			continue
		}
		values, lines, counts := map[string]string{}, map[string]int{}, map[string]int{}
		if scanLiteralEnv(bytes.NewReader(expected.Content), path, "scalar settings", func(record envRecord, name, value string) {
			name = CanonicalSettingName(name)
			if name != "" {
				values[name], lines[name] = value, record.line
				counts[name]++
			}
		}) != nil {
			continue
		}
		selected := strings.Fields(values[ProfileListSetting] + " " + values[ProfileAddSetting])
		var assignments []PersistentAssignment
		relevant := false
		for _, rename := range settings.renamed {
			if !slices.Contains(selected, rename.Profile) || counts[rename.From] != 1 {
				continue
			}
			relevant = true
			if counts[rename.To] != 0 || settings.ValidateSetting(ScopeYard, rename.To, values[rename.From], false) != nil {
				continue
			}
			assignments = append(assignments, PersistentAssignment{Name: rename.To, Value: values[rename.From]})
			plan.Renamed = append(plan.Renamed, RenamedAssignment{Path: path, From: rename.From, To: rename.To, Line: lines[rename.From]})
		}
		var layers map[string]bool
		for _, introduced := range settings.introduced {
			if !slices.Contains(selected, introduced.Profile) {
				continue
			}
			relevant = true
			if layers == nil {
				if layers, err = assignedInLayers(home, yard, read); err != nil {
					refusals = append(refusals, err)
					break
				}
			}
			// An unparsable layer is left to configuration loading, as for renames.
			if layers[""] || counts[introduced.Name] != 0 || layers[introduced.Name] || slices.ContainsFunc(assignments, func(assignment PersistentAssignment) bool { return assignment.Name == introduced.Name }) {
				continue
			}
			assignments = append(assignments, PersistentAssignment{Name: introduced.Name, Value: introduced.Value})
			plan.Introduced = append(plan.Introduced, IntroducedAssignment{Path: path, Profile: introduced.Profile, Name: introduced.Name, Value: introduced.Value})
		}
		if !relevant {
			continue
		}
		// A converged file stays in the plan, so Desired is the same before and after the copy.
		desired := slices.Clone(expected.Content)
		if len(assignments) != 0 {
			// Refuse before consent, as endpoint import does.
			if !writableChecked {
				writable, writableChecked = CheckLocalSettingsWritable(home), true
				refusals = append(refusals, writable)
			}
			if writable != nil {
				continue
			}
			desired, err = settings.EditPersistentAssignmentsContent(path, expected.Content, assignments)
			if err != nil {
				refusals = append(refusals, err)
				continue
			}
		}
		plan.Files = append(plan.Files, RenamedSettingsFile{Path: path, Expected: expected, Desired: desired})
	}
	return plan, domain.CollectRefusals(refusals...)
}

// assignedInLayers lists the setting names assigned by the yard's Git settings
// and by the local and Git host and shared settings files. The empty name marks
// a file that does not parse.
func assignedInLayers(home, yard string, read func(string) (PersistentFileSnapshot, error)) (map[string]bool, error) {
	names := map[string]bool{}
	for _, git := range []bool{false, true} {
		for _, scope := range []SettingScope{ScopeYard, ScopeHost, ScopeShared} {
			if scope == ScopeYard && !git {
				continue
			}
			path := authoredSettingsPath(home, yard, string(scope), git)
			snapshot, err := read(path)
			if err != nil {
				return nil, err
			}
			if scanLiteralEnv(bytes.NewReader(snapshot.Content), path, "scalar settings", func(_ envRecord, name, _ string) {
				if name = CanonicalSettingName(name); name != "" {
					names[name] = true
				}
			}) != nil {
				names[""] = true
			}
		}
	}
	return names, nil
}

// Converged reports that every planned file already assigns the current names
// and the introduced settings.
func (plan RenamedSettingsPlan) Converged() bool {
	return len(plan.Renamed) == 0 && len(plan.Introduced) == 0
}

// Apply publishes each changed file with one atomic compare-and-swap. A file that
// changed since planning refuses; files already published stay, and a fresh
// plan skips them because they now assign the current name.
func (plan RenamedSettingsPlan) Apply(home string) error {
	for _, file := range plan.Files {
		if bytes.Equal(file.Expected.Content, file.Desired) {
			continue
		}
		err := compareAndSwapPersistentFileGuarded(home, file.Path, file.Expected, file.Desired, func() error {
			return checkLocalSettingsTargetWritable(home, file.Path)
		}, nil, true)
		if err != nil {
			return err
		}
	}
	return nil
}

// RenamedSettings returns the shipped profiles' rename declarations.
func (settings Catalog) RenamedSettings() []profile.RenamedSetting {
	return slices.Clone(settings.renamed)
}
