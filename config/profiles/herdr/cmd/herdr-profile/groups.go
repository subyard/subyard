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
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/safefs"
)

// The groups file of the Grouped Spaces Herdr Desktop mod, schema 1, with its
// rules for several writers:
// https://github.com/Dmitry-Borodin/herdr-grouped-spaces/blob/master/docs/groups-file.md
const (
	groupsFile   = ".config/herdr-grouped-spaces/groups.json"
	groupMarkKey = "x-subyard"
	// groupsBytes is the largest file Herdr reads.
	groupsBytes = 1 << 20
)

// groupIDPattern is the mod's group ID pattern.
var groupIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// spaceGroup is one group Subyard writes; its x-subyard field marks it as
// Subyard's and names the project.
type spaceGroup struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Main    string    `json:"main"`
	Folders []string  `json:"folders"`
	Mark    groupMark `json:"x-subyard"`
}

type groupMark struct {
	Project string `json:"project"`
}

// groupEntry is one group of the file, kept exactly as written.
type groupEntry struct {
	raw     json.RawMessage
	own     bool   // Subyard's: a JSON object with an x-subyard key, whatever its value
	project string // the project its mark names, if any
	id      string
}

// topEntry is one top-level member of the file: its name and value as written.
type topEntry struct {
	key   string
	name  []byte
	value json.RawMessage
}

// groupsContent is a schema 1 groups file: its groups and the other top-level
// keys in file order.
type groupsContent struct {
	groups []groupEntry
	extra  []topEntry
}

func groupsPath(home string) string { return filepath.Join(home, groupsFile) }

func validGroupID(id string) bool { return groupIDPattern.MatchString(id) }

// hashedGroupID maps any project ID to a distinct valid group ID: the allowed
// characters of the ID, cut to fit the pattern's 64, and a digest of the whole ID.
func hashedGroupID(id string) string {
	clean := strings.Map(func(char rune) rune {
		if validGroupID(string(char)) {
			return char
		}
		return '-'
	}, id)
	sum := sha256.Sum256([]byte(id))
	suffix := fmt.Sprintf("-%x", sum[:8])
	if len(clean) > 64-len(suffix) {
		clean = clean[:64-len(suffix)]
	}
	return clean + suffix
}

// planGroups makes one group per registered project, sorted by project ID.
// Folders place every space of the project, so groups list no space IDs.
func planGroups(workspaces string, inventory inventory) []spaceGroup {
	var groups []spaceGroup
	for _, id := range slices.Sorted(maps.Keys(inventory.Checkouts)) {
		if strings.Contains(id, "/") {
			continue
		}
		groups = append(groups, spaceGroup{
			ID: id, Title: inventory.Checkouts[id].Name, Main: filepath.Join(workspaces, id, "src"),
			Folders: []string{filepath.Join(workspaces, id)}, Mark: groupMark{Project: id},
		})
	}
	return groups
}

// parseGroups splits a groups file, or explains why Subyard leaves it as it is.
// Exactly the groups that carry Subyard's mark are its own.
func parseGroups(data []byte) (*groupsContent, string) {
	if !utf8.Valid(data) {
		return nil, "is not valid UTF-8"
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); !json.Valid(data) || err != nil || token != json.Delim('{') {
		return nil, "is not a JSON object"
	}
	var top []topEntry
	values := make(map[string]json.RawMessage)
	for decoder.More() {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		key, _ := token.(string)
		name := bytes.TrimLeft(data[start:decoder.InputOffset()], " \t\r\n,")
		var value json.RawMessage
		if err != nil || decoder.Decode(&value) != nil {
			return nil, "is not a JSON object"
		}
		// Which of two equal names counts is up to each reader; Subyard would drop one.
		if _, repeated := values[key]; repeated {
			return nil, "repeats a top-level key"
		}
		top = append(top, topEntry{key, name, value})
		values[key] = value
	}
	var schema float64
	if json.Unmarshal(values["schema"], &schema) != nil || schema != 1 {
		return nil, "is not written for schema 1"
	}
	var raws []json.RawMessage
	if raw := values["groups"]; raw == nil || string(raw) == "null" || json.Unmarshal(raw, &raws) != nil {
		return nil, "has no groups list"
	}
	file := &groupsContent{}
	for _, entry := range top {
		if entry.key != "schema" && entry.key != "groups" {
			file.extra = append(file.extra, entry)
		}
	}
	for _, raw := range raws {
		entry := groupEntry{raw: raw}
		var group map[string]json.RawMessage
		if json.Unmarshal(raw, &group) == nil && group != nil {
			if mark, marked := group[groupMarkKey]; marked {
				entry.own = true
				var named groupMark
				if json.Unmarshal(mark, &named) == nil {
					entry.project = named.Project
				}
			}
			_ = json.Unmarshal(group["id"], &entry.id)
		}
		file.groups = append(file.groups, entry)
	}
	return file, ""
}

// mergeGroups returns file with Subyard's groups replaced by planned ones.
// Every unmarked group stays as written, in place. A marked group is replaced
// in place by its project's planned group (the first one per project), kept
// while a scan problem hides its project, and dropped otherwise. Projects
// without a group go last; an ID that another group uses is hashed instead.
func mergeGroups(file *groupsContent, inventory inventory, planned []spaceGroup) []groupEntry {
	byProject := make(map[string]*spaceGroup)
	for index := range planned {
		byProject[planned[index].Mark.Project] = &planned[index]
	}
	retained := func(entry groupEntry) bool {
		return byProject[entry.project] == nil && entry.project != "" && inventory.retains(entry.project)
	}
	used := make(map[string]bool)
	for _, entry := range file.groups {
		if !entry.own || retained(entry) {
			used[entry.id] = true
		}
	}
	// The IDs the projects' existing groups keep, so that no other project takes one.
	holder := make(map[string]string)
	holds := make(map[string]bool)
	for _, entry := range file.groups {
		if entry.own && byProject[entry.project] != nil && !holds[entry.project] {
			holds[entry.project] = true
			if validGroupID(entry.id) && !used[entry.id] && holder[entry.id] == "" {
				holder[entry.id] = entry.project
			}
		}
	}
	placed := make(map[string]bool)
	// take places group under the ID it has, else its project's hashed ID.
	take := func(group *spaceGroup, id string) groupEntry {
		taken := func(id string) bool { return used[id] || holder[id] != "" && holder[id] != group.Mark.Project }
		for attempt := 0; !validGroupID(id) || taken(id); attempt++ {
			id = hashedGroupID(group.Mark.Project)
			if attempt > 0 {
				id = hashedGroupID(fmt.Sprintf("%s\x00%d", group.Mark.Project, attempt))
			}
		}
		group.ID = id
		used[id], placed[group.Mark.Project] = true, true
		return groupEntry{raw: encodeValue(group, 2), own: true, project: group.Mark.Project, id: id}
	}
	var result []groupEntry
	for _, entry := range file.groups {
		switch group := byProject[entry.project]; {
		case !entry.own, retained(entry):
			result = append(result, entry)
		case group != nil && !placed[entry.project]:
			result = append(result, take(group, entry.id))
		}
	}
	for index := range planned {
		if group := &planned[index]; !placed[group.Mark.Project] {
			result = append(result, take(group, group.Mark.Project))
		}
	}
	return result
}

// encodeValue encodes value as JSON indented for its place at depth, without
// HTML escapes.
func encodeValue(value any, depth int) json.RawMessage {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent(strings.Repeat("  ", depth), "  ")
	if err := encoder.Encode(value); err != nil {
		panic(err) // Subyard's own groups always encode.
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
}

// encodeGroups writes the file: schema 1, groups, then the other top-level
// keys as read.
func encodeGroups(groups []groupEntry, extra []topEntry) []byte {
	var buffer bytes.Buffer
	buffer.WriteString("{\n  \"schema\": 1,\n  \"groups\": [")
	for index, entry := range groups {
		if index > 0 {
			buffer.WriteString(",")
		}
		buffer.WriteString("\n    ")
		buffer.Write(entry.raw)
	}
	if len(groups) > 0 {
		buffer.WriteString("\n  ")
	}
	buffer.WriteString("]")
	for _, entry := range extra {
		buffer.WriteString(",\n  ")
		buffer.Write(entry.name)
		buffer.WriteString(": ")
		buffer.Write(entry.value)
	}
	buffer.WriteString("\n}\n")
	return buffer.Bytes()
}

func sameGroups(left, right []groupEntry) bool {
	return slices.EqualFunc(left, right, func(a, b groupEntry) bool { return bytes.Equal(a.raw, b.raw) })
}

type groupsKind int

const (
	groupsMissing groupsKind = iota
	groupsMergeable
	groupsUntouched
)

type groupsState struct {
	kind   groupsKind
	data   []byte
	file   *groupsContent
	reason string
}

// readGroups classifies the file at path. Subyard merges its groups into a
// missing file or a schema 1 JSON object with a groups list; anything else
// stays as it is.
func readGroups(path string) (groupsState, error) {
	// Lstat first: opening a socket or FIFO fails or blocks.
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return groupsState{kind: groupsUntouched, reason: "is not a regular file"}, nil
	}
	data, err := safefs.ReadRegular(path, safefs.ReadOptions{MaxBytes: groupsBytes})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return groupsState{kind: groupsMissing, file: &groupsContent{}}, nil
	case errors.Is(err, safefs.ErrSymlink), errors.Is(err, safefs.ErrNotRegular):
		return groupsState{kind: groupsUntouched, reason: "is not a regular file"}, nil
	case errors.Is(err, safefs.ErrTooLarge):
		return groupsState{kind: groupsUntouched, reason: "is larger than 1 MiB"}, nil
	case err != nil:
		return groupsState{}, fmt.Errorf("Herdr project groups file could not be read: %w", err)
	}
	file, reason := parseGroups(data)
	if file == nil {
		return groupsState{kind: groupsUntouched, data: data, reason: reason}, nil
	}
	return groupsState{kind: groupsMergeable, data: data, file: file}, nil
}

// publishGroups merges the planned groups into the file and writes it when
// the groups change. A file Subyard cannot merge into stays as it is, which
// status reports; so does one another writer replaces during the write, which
// the next reconcile merges again.
func publishGroups(path string, inventory inventory, planned []spaceGroup) error {
	current, err := readGroups(path)
	if err != nil || current.kind == groupsUntouched {
		return err
	}
	groups := mergeGroups(current.file, inventory, planned)
	if current.kind == groupsMergeable && sameGroups(groups, current.file.groups) {
		return nil
	}
	data := encodeGroups(groups, current.file.extra)
	if len(data) > groupsBytes {
		return errors.New("Herdr project groups file is left unchanged: with Subyard's groups it would be larger than 1 MiB")
	}
	pending, err := safefs.Create(path, safefs.Options{Mode: 0o600, ParentMode: 0o700, Fault: groupsFault})
	if err != nil {
		return fmt.Errorf("Herdr project groups file could not be written: %w", err)
	}
	defer pending.Abort()
	if _, err := pending.File().Write(data); err != nil {
		return fmt.Errorf("Herdr project groups file could not be written: %w", err)
	}
	if again, err := readGroups(path); err != nil || again.kind != current.kind || !bytes.Equal(again.data, current.data) {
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
	return publishGroups(groupsPath(home), plan.inventory, planGroups(workspaces, plan.inventory))
}

// reportGroups describes the groups file for status: a state, never a warning.
func reportGroups(home string) error {
	const shown = "~/" + groupsFile
	current, err := readGroups(groupsPath(home))
	if err != nil {
		return err
	}
	switch current.kind {
	case groupsMissing:
		fmt.Printf("Project groups: %s is not written yet\n", shown)
	case groupsUntouched:
		fmt.Printf("Project groups: %s %s; Subyard leaves it unchanged\n", shown, current.reason)
	default:
		own := 0
		for _, entry := range current.file.groups {
			if entry.own {
				own++
			}
		}
		fmt.Printf("Project groups: %d from Subyard, %d other in %s\n", own, len(current.file.groups)-own, shown)
	}
	return nil
}
