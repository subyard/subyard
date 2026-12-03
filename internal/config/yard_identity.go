package config

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

const yardIdentitySchema = 1

var yardIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// YardIdentity is the stable owner-local identity of a yard. Its ID survives
// renames; FormerNames lets controllers recognize a route to a renamed yard.
type YardIdentity struct {
	Schema      int      `json:"schema"`
	ID          string   `json:"id"`
	FormerNames []string `json:"formerNames,omitempty"`
}

// LooksLikeYardID reports whether a selector has the yard ID form. Yard names
// may not have this form, so a selector is never both.
func LooksLikeYardID(value string) bool { return yardIDPattern.MatchString(value) }

// ValidateNewYardName refuses names that cannot address a new yard.
func ValidateNewYardName(name string) error {
	if !domain.SafeName(name) {
		return fmt.Errorf("invalid yard name %q", name)
	}
	if LooksLikeYardID(name) {
		return fmt.Errorf("yard name %q has the form of a yard ID; choose another name", name)
	}
	return nil
}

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

func (identity YardIdentity) Validate(name string) error {
	if identity.Schema != yardIdentitySchema || !LooksLikeYardID(identity.ID) || len(identity.FormerNames) > 64 {
		return errors.New("invalid yard identity record")
	}
	for index, former := range identity.FormerNames {
		if !domain.SafeName(former) || former == name || former == "default" || slices.Contains(identity.FormerNames[:index], former) {
			return errors.New("invalid former yard name in identity record")
		}
	}
	return nil
}

func (identity YardIdentity) Encode() ([]byte, error) {
	payload, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(payload, '\n'), nil
}

// DecodeYardIdentity strictly decodes one identity record for a yard name.
func DecodeYardIdentity(name string, payload []byte) (YardIdentity, error) {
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
	return identity, identity.Validate(name)
}

// ReadYardIdentity returns nil when the yard has no identity record yet.
func ReadYardIdentity(configHome, name string) (*YardIdentity, PersistentFileSnapshot, error) {
	if !domain.SafeName(name) {
		return nil, PersistentFileSnapshot{}, fmt.Errorf("invalid yard name %q", name)
	}
	path := YardIdentityPath(configHome, name)
	snapshot, err := ReadPersistentFileSnapshot(configHome, path)
	if err != nil || !snapshot.Exists {
		return nil, snapshot, err
	}
	identity, err := DecodeYardIdentity(name, snapshot.Content)
	if err != nil {
		return nil, snapshot, OwnerMetadataError(path, "yard identity record", "invalid record", "", err)
	}
	return &identity, snapshot, nil
}

// EnsureYardIdentity mints the identity of a registered yard once. A record
// that already exists is returned unchanged.
func EnsureYardIdentity(configHome, name string) (YardIdentity, bool, error) {
	current, _, err := ReadYardIdentity(configHome, name)
	if err != nil || current != nil {
		if current == nil {
			return YardIdentity{}, false, err
		}
		return *current, false, nil
	}
	id, err := NewYardID()
	if err != nil {
		return YardIdentity{}, false, err
	}
	identity := YardIdentity{Schema: yardIdentitySchema, ID: id}
	payload, err := identity.Encode()
	if err != nil {
		return YardIdentity{}, false, err
	}
	if err := CreatePersistentFile(configHome, YardIdentityPath(configHome, name), payload); err != nil {
		// A concurrent minter won; its record is authoritative.
		if again, _, readErr := ReadYardIdentity(configHome, name); readErr == nil && again != nil {
			return *again, false, nil
		}
		return YardIdentity{}, false, err
	}
	return identity, true, nil
}

// YardIdentities reads the identity of every configured yard. A yard without a
// record is absent from the result; unreadable records are collected refusals.
func YardIdentities(configHome string) (map[string]YardIdentity, error) {
	names, err := YardNames(configHome)
	if err != nil {
		return nil, err
	}
	result := make(map[string]YardIdentity, len(names))
	var refusals []error
	for _, name := range names {
		identity, _, err := ReadYardIdentity(configHome, name)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		if identity != nil {
			result[name] = *identity
		}
	}
	return result, domain.CollectRefusals(refusals...)
}

// ErrUnknownYardID reports a yard ID selector that names no configured yard.
var ErrUnknownYardID = errors.New("no configured yard has ID")

// ResolveYardSelector maps a yard ID selector to its current name. Any other
// selector is returned unchanged.
func ResolveYardSelector(configHome, selector string) (string, error) {
	if !LooksLikeYardID(selector) {
		return selector, nil
	}
	identities, err := YardIdentities(configHome)
	if err != nil {
		return "", err
	}
	var matches []string
	for name, identity := range identities {
		if identity.ID == selector {
			matches = append(matches, name)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("%w %s", ErrUnknownYardID, selector)
	default:
		slices.Sort(matches)
		return "", fmt.Errorf("yards %v share ID %s; restore a unique identity.json for each", matches, selector)
	}
}

// DuplicateYardIDs maps every yard ID that more than one yard records, as
// after copying a yard directory, to the sorted names that share it.
func DuplicateYardIDs(configHome string) (map[string][]string, error) {
	identities, err := YardIdentities(configHome)
	if err != nil {
		return nil, err
	}
	byID := map[string][]string{}
	for name, identity := range identities {
		byID[identity.ID] = append(byID[identity.ID], name)
	}
	for id, names := range byID {
		if len(names) < 2 {
			delete(byID, id)
			continue
		}
		slices.Sort(names)
	}
	return byID, nil
}

// DuplicateYardIDError names the yards that share an ID and the repair.
func DuplicateYardIDError(id string, names []string) error {
	return fmt.Errorf("yards %s share yard ID %s; remove identity.json from the copied yard so it gets its own ID", strings.Join(names, ", "), id)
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

// MissingYardIdentities lists configured owner-local yards without a record.
func MissingYardIdentities(configHome string) ([]string, error) {
	names, err := YardNames(configHome)
	if err != nil {
		return nil, err
	}
	var missing []string
	var refusals []error
	for _, name := range names {
		identity, _, err := ReadYardIdentity(configHome, name)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		if identity != nil {
			continue
		}
		if name != "default" {
			remote, err := RegisteredRemoteAlias(configHome, name)
			if err != nil {
				refusals = append(refusals, err)
				continue
			}
			if remote {
				continue
			}
		}
		missing = append(missing, name)
	}
	return missing, domain.CollectRefusals(refusals...)
}

// YardIdentityBackfillPath marks that every yard registered when this release
// first activated has its identity. Yards registered later, such as ones a
// configuration sync brings, get theirs at their first owner-local mutation.
func YardIdentityBackfillPath(configHome string) string {
	return filepath.Join(configHome, ".sync", "yard-identity-v1")
}

// YardIdentityBackfilled reports whether the one-time backfill finished.
func YardIdentityBackfilled(configHome string) (bool, error) {
	_, err := os.Lstat(YardIdentityBackfillPath(configHome))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// YardIdentityBackfill lists the yards the one-time backfill identifies:
// registered local yards without an ID. The implicit default yard has no
// yards/default directory on installations that predate it, since it reads
// the host-wide layer; the caller includes it when the installation is not
// cold. Otherwise it counts only once yards/default exists, so a cold
// installation stays untouched.
func YardIdentityBackfill(configHome string, includeDefault bool) ([]string, error) {
	missing, err := MissingYardIdentities(configHome)
	if err != nil {
		return nil, err
	}
	if slices.Contains(missing, "default") && !includeDefault {
		if _, err := os.Lstat(filepath.Join(configHome, "yards", "default")); errors.Is(err, os.ErrNotExist) {
			missing = slices.DeleteFunc(missing, func(name string) bool { return name == "default" })
		} else if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// DefaultYardDefined reports whether the implicit default yard exists:
// yards/default or yards/default.env, or the operator SSH snippet its init
// writes, which historical default yards without a yards/default directory
// left. Host-wide settings alone do not define it: host-scope configuration
// writes them on a host that only defines named yards.
func DefaultYardDefined(configHome, operatorHome string) (bool, error) {
	paths := []string{
		filepath.Join(configHome, "yards", "default"),
		filepath.Join(configHome, "yards", "default.env"),
	}
	if operatorHome != "" {
		paths = append(paths, domain.NameArtifacts(operatorHome, "", "default").SSHSnippet)
	}
	for _, path := range paths {
		if _, err := os.Lstat(path); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// BackfillYardIdentities mints every identity of the backfill, then records
// it. Both steps are idempotent, so an interrupted backfill reruns.
func BackfillYardIdentities(configHome string, includeDefault bool) error {
	missing, err := YardIdentityBackfill(configHome, includeDefault)
	if err != nil {
		return err
	}
	for _, name := range missing {
		if _, _, err := EnsureYardIdentity(configHome, name); err != nil {
			return fmt.Errorf("assign yard %s identity: %w", name, err)
		}
	}
	if done, err := YardIdentityBackfilled(configHome); err != nil || done {
		return err
	}
	// A cold installation has no yard to identify and stays unwritten; its
	// first yard is identified when it is created.
	if _, err := os.Lstat(filepath.Join(configHome, "yards")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(YardIdentityBackfillPath(configHome)), 0o700); err != nil {
		return err
	}
	if err := CreatePersistentFile(configHome, YardIdentityBackfillPath(configHome), []byte("1\n")); err != nil {
		if done, readErr := YardIdentityBackfilled(configHome); readErr == nil && done {
			return nil
		}
		return err
	}
	return nil
}
