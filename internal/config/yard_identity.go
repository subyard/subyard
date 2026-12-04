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

// YardIdentity is the stable owner-local identity of a yard. Its ID lives in
// the yard's registration directory and survives renames.
type YardIdentity struct {
	Schema int    `json:"schema"`
	ID     string `json:"id"`
}

// LooksLikeYardID reports whether a value has the yard ID form.
func LooksLikeYardID(value string) bool { return domain.OwnerYardIDShape(value) }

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

func (identity YardIdentity) Validate() error {
	if identity.Schema != yardIdentitySchema || !LooksLikeYardID(identity.ID) {
		return errors.New("invalid yard identity record")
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
	return identity, identity.Validate()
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
	identity, err := DecodeYardIdentity(snapshot.Content)
	if err != nil {
		return nil, snapshot, OwnerMetadataError(path, "yard identity record", "invalid record", "", err)
	}
	return &identity, snapshot, nil
}

// EnsureYardIdentity mints the identity of an owner-local yard lazily, on its
// first local change or when the owner inventory serves it. A record that
// already exists is returned unchanged. A remote alias has no identity of its
// own, and the implicit default yard gets one only once yards/default exists,
// so a cold installation stays untouched; neither is an error.
func EnsureYardIdentity(configHome, name string) (*YardIdentity, error) {
	current, _, err := ReadYardIdentity(configHome, name)
	if err != nil || current != nil {
		return current, err
	}
	if name == "default" {
		if _, err := os.Lstat(filepath.Join(configHome, "yards", "default")); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	} else {
		// Only a locally registered yard gets an ID: a yard only in the
		// synced Git source may be the pending new name of a renamed yard.
		if _, err := os.Lstat(filepath.Join(configHome, "yards", name, "config.env")); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		remote, err := RegisteredRemoteAlias(configHome, name)
		if errors.Is(err, ErrUnknownYard) || err == nil && remote {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	id, err := NewYardID()
	if err != nil {
		return nil, err
	}
	identity := YardIdentity{Schema: yardIdentitySchema, ID: id}
	payload, err := identity.Encode()
	if err != nil {
		return nil, err
	}
	if err := CreatePersistentFile(configHome, YardIdentityPath(configHome, name), payload); err != nil {
		// A concurrent minter won; its record is authoritative.
		if again, _, readErr := ReadYardIdentity(configHome, name); readErr == nil && again != nil {
			return again, nil
		}
		return nil, err
	}
	return &identity, nil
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
