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
// host's own settings (yards/NAME/config.env). A yard only in the synced Git
// source has no stable ID here.
func LocalYardRegistered(configHome, name string) (bool, error) {
	if !domain.SafeName(name) {
		return false, fmt.Errorf("invalid yard name %q", name)
	}
	info, err := os.Lstat(filepath.Join(configHome, "yards", name, "config.env"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

// LocalYardIDs maps each yard with an identity record to its ID.
func LocalYardIDs(configHome string) (map[string]string, error) {
	entries, err := os.ReadDir(filepath.Join(configHome, "yards"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	ids, owners := map[string]string{}, map[string]string{}
	var refusals []error
	for _, entry := range entries {
		if !entry.IsDir() || !domain.SafeName(entry.Name()) {
			continue
		}
		id, err := ReadYardID(configHome, entry.Name())
		if err != nil || id == "" {
			refusals = append(refusals, err)
			continue
		}
		if owner, duplicate := owners[id]; duplicate {
			refusals = append(refusals, fmt.Errorf("yards %s and %s share one stable yard ID; run yard migrate", owner, entry.Name()))
			continue
		}
		ids[entry.Name()], owners[id] = id, entry.Name()
	}
	return ids, domain.CollectRefusals(refusals...)
}
