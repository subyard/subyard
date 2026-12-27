package ownerapi

import (
	"strings"

	"github.com/Subyard/Subyard/internal/config"
)

const (
	maxValidationNotes = 64
	maxNoteText        = 128
)

// SettingsRefusal is one typed configuration refusal, as in RPC error data.
type SettingsRefusal struct {
	Code string `json:"code"`
	Text string `json:"text"`
	Next string `json:"next,omitempty"`
	// Names are the validated names the refusal refers to.
	Names []string `json:"names,omitempty"`
}

// SettingsNote is one assignment that loads but needs attention. It carries no
// value and no path.
type SettingsNote struct {
	Kind        string `json:"kind"`
	Setting     string `json:"setting"`
	Scope       string `json:"scope"`
	Source      string `json:"source"`
	Replacement string `json:"replacement,omitempty"`
}

type YardValidation struct {
	Yard  string `json:"yard"`
	Valid bool   `json:"valid"`
	// Incomplete means that some causes are not in Refusals.
	Incomplete bool              `json:"incomplete"`
	Refusals   []SettingsRefusal `json:"refusals"`
	// Next is present whenever Incomplete is true or one exact repair applies.
	Next         string         `json:"next,omitempty"`
	Notes        []SettingsNote `json:"notes"`
	NotesOmitted int            `json:"notesOmitted"`
}

type SettingsValidation struct {
	SchemaVersion int              `json:"schemaVersion"`
	Yards         []YardValidation `json:"yards"`
	// InventoryValid is false when the local yards cannot all be listed.
	InventoryValid bool `json:"inventoryValid"`
}

// SettingsValidate checks the configuration sources of every local yard. It
// uses only the source environment, never the loaded owner context.
func (service Service) SettingsValidate(environment map[string]string) SettingsValidation {
	result := SettingsValidation{SchemaVersion: 1, Yards: []YardValidation{}}
	home, err := config.ResolveConfigHome(environment["SUBYARD_OPERATOR_HOME"], environment)
	if err != nil {
		return result
	}
	names, err := config.LocalBatchYardNames(home)
	result.InventoryValid = err == nil
	for _, check := range config.CheckSources(config.LoadOptions{RepositoryRoot: service.RepositoryRoot,
		OperatorHome: environment["SUBYARD_OPERATOR_HOME"], Environment: environment}, names, true) {
		yard := YardValidation{Yard: check.Yard, Valid: check.Err == nil, Refusals: []SettingsRefusal{}, Notes: []SettingsNote{}}
		if check.Err != nil {
			yard.Refusals, yard.Incomplete = service.ConfigRefusals(check.Err)
			yard.Incomplete = yard.Incomplete || len(yard.Refusals) == 0
			if next := config.SourceNext(home, check.Yard, check.Err); yard.Incomplete || strings.Contains(next, "config repair-alias") {
				yard.Next = next
			}
		}
		for _, note := range settingsNotes(check.Loaded) {
			// An unknown file has only a path for a name, and is counted.
			if note.Setting == "" || len(note.Setting) > maxNoteText || len(yard.Notes) == maxValidationNotes {
				yard.NotesOmitted++
				continue
			}
			yard.Notes = append(yard.Notes, note)
		}
		result.Yards = append(result.Yards, yard)
	}
	return result
}

func settingsNotes(loaded config.Loaded) []SettingsNote {
	source := func(scope string, git bool) string {
		switch {
		case scope == string(config.ScopeCommand):
			return "command"
		case git:
			return "git"
		}
		return "local"
	}
	var notes []SettingsNote
	for _, assignment := range loaded.DeadAssignments() {
		notes = append(notes, SettingsNote{Kind: "dead", Setting: assignment.Name, Scope: string(config.ScopeHost), Source: "local"})
	}
	for _, assignment := range loaded.DeprecatedAssignments() {
		notes = append(notes, SettingsNote{Kind: "deprecated", Setting: assignment.Name, Scope: assignment.Scope,
			Source: source(assignment.Scope, assignment.Git), Replacement: assignment.Replacement})
	}
	for _, assignment := range loaded.IgnoredAssignments() {
		name := assignment.Name
		if assignment.Unknown == config.UnknownFileInput {
			name = ""
		}
		notes = append(notes, SettingsNote{Kind: "ignored", Setting: name, Scope: assignment.Scope, Source: source(assignment.Scope, assignment.Git)})
	}
	return notes
}
