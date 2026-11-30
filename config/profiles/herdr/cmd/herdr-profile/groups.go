package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/safefs"
)

// The groups file of the Grouped Spaces Herdr Desktop mod, schema 1:
// https://github.com/Dmitry-Borodin/herdr-grouped-spaces/blob/master/docs/groups-file.md
const (
	groupsFile      = ".config/herdr-grouped-spaces/groups.json"
	groupsGenerator = "subyard"
	groupsBytes     = 256 << 10
	groupsLimit     = 200
	groupSpaces     = 500
	groupTitle      = 80
	groupIDLength   = 64
)

type spaceGroup struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Main    string   `json:"main"`
	Folders []string `json:"folders"`
	Spaces  []string `json:"spaces,omitempty"`
}

// groupsNote is Subyard's own data in the file: what the mod's limits left out.
type groupsNote struct {
	OmittedGroups int `json:"omittedGroups,omitempty"`
	OmittedSpaces int `json:"omittedSpaces,omitempty"`
}

type groupsDocument struct {
	Schema    int          `json:"schema"`
	Generator string       `json:"generator"`
	Groups    []spaceGroup `json:"groups"`
	Note      *groupsNote  `json:"x-subyard,omitempty"`
}

func groupsPath(home string) string { return filepath.Join(home, groupsFile) }

func groupIDChar(char rune) bool {
	return char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' ||
		char == '.' || char == '_' || char == '-'
}

func validGroupID(id string) bool {
	return id != "" && len(id) <= groupIDLength && !strings.ContainsFunc(id, func(char rune) bool { return !groupIDChar(char) })
}

// hashedGroupID maps any project ID to a distinct valid group ID: the allowed
// characters of the ID, cut to fit, and a digest of the whole ID.
func hashedGroupID(id string) string {
	clean := strings.Map(func(char rune) rune {
		if groupIDChar(char) {
			return char
		}
		return '-'
	}, id)
	sum := sha256.Sum256([]byte(id))
	suffix := fmt.Sprintf("-%x", sum[:8])
	if len(clean) > groupIDLength-len(suffix) {
		clean = clean[:groupIDLength-len(suffix)]
	}
	return clean + suffix
}

func groupID(id string) string {
	if validGroupID(id) {
		return id
	}
	return hashedGroupID(id)
}

func groupTitleOf(name string) string {
	if runes := []rune(name); len(runes) > groupTitle {
		return string(runes[:groupTitle])
	}
	return name
}

// planGroups makes one group per registered project, in the order its spaces
// first appear in the layout; projects without a space follow by ID. A project
// that a scan problem hides keeps its group while it keeps its spaces. A group
// lists the project's Subyard-owned spaces, its main checkout first.
func planGroups(workspaces string, inventory inventory, spaces []space) groupsDocument {
	members := make(map[string][]string)
	titles := make(map[string]string)
	var order []string
	for _, entry := range spaces {
		id := entry.Subyard.ProjectID
		if !entry.owned() {
			continue
		}
		if project, registered := inventory.Checkouts[id]; registered {
			titles[id] = project.Name
		} else if !inventory.retains(id) {
			continue
		}
		if _, seen := members[id]; !seen {
			order = append(order, id)
		}
		if entry.Subyard.Checkout == "" {
			members[id] = append([]string{entry.ID}, members[id]...)
			if _, registered := titles[id]; !registered {
				titles[id] = entry.Subyard.Name
			}
		} else {
			members[id] = append(members[id], entry.ID)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(inventory.Checkouts)) {
		if _, seen := members[key]; !seen && !strings.Contains(key, "/") {
			members[key], titles[key] = nil, inventory.Checkouts[key].Name
			order = append(order, key)
		}
	}
	document := groupsDocument{Schema: 1, Generator: groupsGenerator, Groups: []spaceGroup{}}
	note := groupsNote{}
	used := make(map[string]bool)
	for _, id := range order {
		// A valid ID can equal another project's hashed one; the later project rehashes.
		group := groupID(id)
		for attempt := 1; used[group]; attempt++ {
			group = hashedGroupID(fmt.Sprintf("%s\x00%d", id, attempt))
		}
		if len(document.Groups) == groupsLimit {
			note.OmittedGroups++
			continue
		}
		used[group] = true
		listed := members[id]
		if len(listed) > groupSpaces {
			note.OmittedSpaces += len(listed) - groupSpaces
			listed = listed[:groupSpaces]
		}
		document.Groups = append(document.Groups, spaceGroup{
			ID: group, Title: groupTitleOf(titles[id]), Main: filepath.Join(workspaces, id, "src"),
			Folders: []string{filepath.Join(workspaces, id)}, Spaces: listed,
		})
	}
	if note != (groupsNote{}) {
		document.Note = &note
	}
	return document
}

func encodeGroups(document groupsDocument) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	err := encoder.Encode(document)
	return buffer.Bytes(), err
}

// fitGroups encodes the document within the mod's size limit. Folders alone
// place every Subyard space, so space lists go first, from the last group.
func fitGroups(document groupsDocument) ([]byte, error) {
	document.Groups = slices.Clone(document.Groups)
	for index := len(document.Groups); ; index-- {
		data, err := encodeGroups(document)
		if err != nil || len(data) <= groupsBytes {
			return data, err
		}
		if index == 0 {
			return nil, errors.New("Herdr project groups exceed the 256 KiB groups file limit")
		}
		if dropped := len(document.Groups[index-1].Spaces); dropped > 0 {
			note := groupsNote{}
			if document.Note != nil {
				note = *document.Note
			}
			note.OmittedSpaces += dropped
			document.Note = &note
			document.Groups[index-1].Spaces = nil
		}
	}
}

type groupsOwner int

const (
	groupsMissing groupsOwner = iota
	groupsOwned
	groupsForeign
)

type groupsState struct {
	owner  groupsOwner
	data   []byte
	reason string
}

// readGroups classifies the file at path. Only a missing file or one Subyard
// wrote may be replaced; anything else belongs to the user or another tool.
func readGroups(path string) (groupsState, error) {
	data, err := safefs.ReadRegular(path, safefs.ReadOptions{MaxBytes: groupsBytes})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return groupsState{owner: groupsMissing}, nil
	case errors.Is(err, safefs.ErrSymlink), errors.Is(err, safefs.ErrNotRegular):
		return groupsState{owner: groupsForeign, reason: "is not a regular file"}, nil
	case errors.Is(err, safefs.ErrTooLarge):
		return groupsState{owner: groupsForeign, reason: "is larger than 256 KiB"}, nil
	case err != nil:
		return groupsState{}, fmt.Errorf("Herdr project groups file could not be read: %w", err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return groupsState{owner: groupsForeign, reason: "is not a JSON object"}, nil
	}
	var generator string
	if json.Unmarshal(fields["generator"], &generator) != nil || generator == "" {
		return groupsState{owner: groupsForeign, reason: "was written by another tool"}, nil
	}
	if generator != groupsGenerator {
		if len(generator) > 64 {
			generator = generator[:64]
		}
		return groupsState{owner: groupsForeign, reason: fmt.Sprintf("was written by %q", strings.ToValidUTF8(generator, "?"))}, nil
	}
	return groupsState{owner: groupsOwned, data: data}, nil
}

// publishGroups writes the planned groups when they changed, unless the file
// belongs to someone else, which status reports.
func publishGroups(path string, document groupsDocument) error {
	data, err := fitGroups(document)
	if err != nil {
		return err
	}
	current, err := readGroups(path)
	if err != nil || current.owner == groupsForeign || bytes.Equal(current.data, data) {
		return err
	}
	pending, err := safefs.Create(path, safefs.Options{Mode: 0o600, ParentMode: 0o700, Fault: groupsFault})
	if err != nil {
		return fmt.Errorf("Herdr project groups file could not be written: %w", err)
	}
	defer pending.Abort()
	if _, err := pending.File().Write(data); err != nil {
		return fmt.Errorf("Herdr project groups file could not be written: %w", err)
	}
	// Leave a file that another writer replaced meanwhile; the next reconcile reclassifies it.
	if again, err := readGroups(path); err != nil || again.owner != current.owner || !bytes.Equal(again.data, current.data) {
		return err
	}
	if err := pending.Commit(); err != nil {
		return fmt.Errorf("Herdr project groups file could not be written: %w", err)
	}
	return nil
}

// groupsFault interrupts the groups file write in tests.
var groupsFault func(safefs.Point) error

func syncGroups(workspaces string, plan registrationPlan) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	_, spaces, err := loadLayout(plan.document.Value)
	if err != nil {
		return err
	}
	return publishGroups(groupsPath(home), planGroups(workspaces, plan.inventory, spaces))
}

// reportGroups describes the groups file for status: a state, never a warning.
func reportGroups(home string) error {
	const shown = "~/" + groupsFile
	current, err := readGroups(groupsPath(home))
	if err != nil {
		return err
	}
	switch current.owner {
	case groupsMissing:
		fmt.Printf("Project groups: %s is not written yet\n", shown)
	case groupsForeign:
		fmt.Printf("Project groups: %s %s; Subyard leaves it unchanged\n", shown, current.reason)
	default:
		var document groupsDocument
		if json.Unmarshal(current.data, &document) != nil {
			fmt.Printf("Project groups: %s is not a valid Subyard groups file; sync replaces it\n", shown)
			return nil
		}
		fmt.Printf("Project groups: %d in %s\n", len(document.Groups), shown)
		if note := document.Note; note != nil && note.OmittedGroups > 0 {
			fmt.Printf("Project groups omit %d projects to stay within the limit of %d groups\n", note.OmittedGroups, groupsLimit)
		}
		if note := document.Note; note != nil && note.OmittedSpaces > 0 {
			fmt.Printf("Project groups list %d fewer space IDs to stay within the file limits; folders still group those spaces\n", note.OmittedSpaces)
		}
	}
	return nil
}
