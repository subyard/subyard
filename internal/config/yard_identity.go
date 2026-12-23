package config

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

const yardIdentitySchema = 1

// YardIdentity is the stable host-local identity of a yard. It lives in the
// yard's registration directory and ends with it.
type YardIdentity struct {
	Schema int    `json:"schema"`
	ID     string `json:"id"`
}

// NewYardID returns a random version 4 UUID.
func NewYardID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

// YardIdentityPath is the identity record inside the local yard directory.
func YardIdentityPath(configHome, name string) string {
	return filepath.Join(configHome, "yards", name, "identity.json")
}

// DecodeYardIdentity strictly decodes one identity record.
func DecodeYardIdentity(payload []byte) (YardIdentity, error) {
	var identity YardIdentity
	if len(payload) > 16384 {
		return identity, errors.New("yard identity record is too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&identity); err != nil {
		return YardIdentity{}, fmt.Errorf("invalid yard identity record: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return YardIdentity{}, errors.New("yard identity record has trailing data")
	}
	if identity.Schema != yardIdentitySchema || !domain.YardIDShape(identity.ID) {
		return YardIdentity{}, errors.New("invalid yard identity record")
	}
	return identity, nil
}

// ReadYardIdentity returns the yard's ID, or "" when it has no identity
// record, with the snapshot that a replacement must still match.
func ReadYardIdentity(configHome, name string) (string, PersistentFileSnapshot, error) {
	if !domain.SafeName(name) {
		return "", PersistentFileSnapshot{}, fmt.Errorf("invalid yard name %q", name)
	}
	path := YardIdentityPath(configHome, name)
	// A configuration root or yard directory that does not exist yet has no record.
	if _, err := os.Lstat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return "", PersistentFileSnapshot{}, nil
	}
	snapshot, err := ReadPersistentFileSnapshot(configHome, path)
	if err != nil || !snapshot.Exists {
		return "", snapshot, err
	}
	identity, err := DecodeYardIdentity(snapshot.Content)
	if err != nil {
		return "", snapshot, OwnerMetadataError(path, "yard identity record", "invalid record", "", err)
	}
	return identity.ID, snapshot, nil
}

// ReadYardID returns the yard's stable ID, or "" when it has none.
func ReadYardID(configHome, name string) (string, error) {
	id, _, err := ReadYardIdentity(configHome, name)
	return id, err
}

// WriteYardIdentity records id when the identity record still matches
// expected: it creates an absent record and replaces an unchanged one.
func WriteYardIdentity(configHome, name, id string, expected PersistentFileSnapshot) error {
	if !domain.SafeName(name) || !domain.YardIDShape(id) {
		return errors.New("invalid yard identity")
	}
	payload, err := json.Marshal(YardIdentity{Schema: yardIdentitySchema, ID: id})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	path := YardIdentityPath(configHome, name)
	if !expected.Exists {
		if err := CreatePersistentFile(configHome, path, payload); err != nil {
			return errors.Join(ErrPersistentTargetStale, err)
		}
		return nil
	}
	return WritePersistentFileIfUnchanged(configHome, path, expected, payload)
}

// LocalYardRegistered reports whether a named yard is registered in this
// host's own settings, in either local layout (yards/NAME/config.env or
// yards/NAME.env). A yard only in the synced Git source has no stable ID here.
func LocalYardRegistered(configHome, name string) (bool, error) {
	if !domain.SafeName(name) {
		return false, fmt.Errorf("invalid yard name %q", name)
	}
	for _, path := range LocalYardSettingsCandidates(filepath.Join(configHome, "yards"), name) {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if info.Mode().IsRegular() {
			return true, nil
		}
	}
	return false, nil
}

// YardIDRecords maps each yard with a readable identity record to its ID.
// Unreadable records are left out; LocalYardIDs reports them.
func YardIDRecords(configHome string) map[string]string {
	ids, _, _ := yardIDRecords(configHome)
	return ids
}

// yardIDRecords returns the readable IDs and the refusal of each other
// record by yard name. It fails when it cannot list the yards.
func yardIDRecords(configHome string) (map[string]string, map[string]error, error) {
	ids, unread := map[string]string{}, map[string]error{}
	entries, err := os.ReadDir(filepath.Join(configHome, "yards"))
	if errors.Is(err, os.ErrNotExist) {
		return ids, unread, nil
	}
	if err != nil {
		return ids, unread, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !domain.SafeName(entry.Name()) {
			continue
		}
		id, err := ReadYardID(configHome, entry.Name())
		if err != nil {
			unread[entry.Name()] = err
		} else if id != "" {
			ids[entry.Name()] = id
		}
	}
	return ids, unread, nil
}

// YardIDShared reports whether another yard records the same ID as name.
func YardIDShared(records map[string]string, name, id string) bool {
	for other, recorded := range records {
		if other != name && recorded == id {
			return true
		}
	}
	return false
}

// LocalYardIDs maps each yard with an identity record to its ID. It refuses an
// unreadable record and an ID that several yards record.
func LocalYardIDs(configHome string) (map[string]string, error) {
	ids, unread, err := yardIDRecords(configHome)
	refusals := append(slices.Collect(maps.Values(unread)), err)
	names := make([]string, 0, len(ids))
	for name := range ids {
		names = append(names, name)
	}
	slices.Sort(names)
	owners := map[string]string{}
	for _, name := range names {
		if owner, duplicate := owners[ids[name]]; duplicate {
			refusals = append(refusals, fmt.Errorf("yards %s and %s share one stable yard ID; run yard migrate to give each its own", owner, name))
			continue
		}
		owners[ids[name]] = name
	}
	return ids, domain.CollectRefusals(refusals...)
}

// UnreadYardID is a yard whose stable ID is unknown.
type UnreadYardID struct {
	Name string
	// ID is the recorded ID when other yards record it too.
	ID  string
	Err error
}

// ReportYardIDs is LocalYardIDs for a report that goes on without the yards
// whose record is unreadable or whose ID another yard records too: it returns
// those apart, by name, and leaves every one of them out of the map.
func ReportYardIDs(configHome string) (map[string]string, []UnreadYardID, error) {
	ids, broken, err := yardIDRecords(configHome)
	if err != nil {
		return nil, nil, err
	}
	var unread []UnreadYardID
	known := map[string]string{}
	for name, id := range ids {
		if YardIDShared(ids, name, id) {
			unread = append(unread, UnreadYardID{Name: name, ID: id, Err: publicReason("another yard records the same stable yard ID (next: run yard migrate to give each its own)")})
		} else {
			known[name] = id
		}
	}
	for name, err := range broken {
		unread = append(unread, UnreadYardID{Name: name, Err: err})
	}
	slices.SortFunc(unread, func(a, b UnreadYardID) int { return strings.Compare(a.Name, b.Name) })
	return known, unread, nil
}

// ResolveYardSelector maps a yard selector of the stable ID form to the one
// local yard whose identity record holds that ID. A registered yard with that
// exact name wins, and any other selector is returned unchanged. Callers that
// assign credentials by ID address yards this way.
func ResolveYardSelector(configHome, selector string) (string, error) {
	if !domain.YardIDShape(selector) {
		return selector, nil
	}
	if _, err := FindYardRegistrationFile(configHome, selector); !errors.Is(err, ErrUnknownYard) {
		return selector, nil
	}
	records := YardIDRecords(configHome)
	var owners []string
	for name, id := range records {
		if id != selector {
			continue
		}
		if registered, err := LocalYardRegistered(configHome, name); name == "default" || err == nil && registered {
			owners = append(owners, name)
		}
	}
	switch len(owners) {
	case 0:
		return selector, nil
	case 1:
		return owners[0], nil
	}
	slices.Sort(owners)
	return "", fmt.Errorf("yards %s share the stable yard ID %s; run yard migrate to give each its own", strings.Join(owners, " and "), selector)
}

// RegisteredRemoteAlias reports whether a yard registration is a controller
// alias of a remote owner yard rather than an owner-local yard.
func RegisteredRemoteAlias(configHome, name string) (bool, error) {
	path, err := FindYardRegistrationFile(configHome, name)
	if err != nil {
		return false, err
	}
	snapshot, err := ReadPersistentFileSnapshot(configHome, path)
	if err != nil || !snapshot.Exists {
		return false, err
	}
	assignments, err := ParsePersistentAssignments(path, snapshot.Content)
	if err != nil {
		return false, err
	}
	for _, assignment := range assignments {
		switch assignment.Name {
		case "ACCESS_KIND":
			if assignment.Value == string(domain.AccessRemote) {
				return true, nil
			}
		case "OWNER_ENDPOINT", "REMOTE_DEST":
			if assignment.Value != "" {
				return true, nil
			}
		}
	}
	return false, nil
}

// PendingYardSourceRenamePath records that config sync kept yard old
// registered after the Git source renamed its settings; it holds the new name
// until yard rename adopts them.
func PendingYardSourceRenamePath(configHome, old string) string {
	return filepath.Join(configHome, ".sync", "pending-yard-renames", old)
}
