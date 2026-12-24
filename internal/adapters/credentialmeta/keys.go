package credentialmeta

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

const (
	PQStatementLimit = 8 << 10
	PQSignatureLimit = 4 << 10
	PQStatementName  = "statement.json"
)

func (reader Reader) PQStatementPath(actor string) string {
	return filepath.Join(reader.Root, "pq", actor, PQStatementName)
}

func (reader Reader) PQEvidencePath(actor string) string {
	return filepath.Join(reader.Root, "quarantine", "pq", actor, PQStatementName)
}

// PQStatement reads a stored statement and its signature, if present.
func (reader Reader) PQStatement(actor string) ([]byte, []byte, bool, error) {
	path := reader.PQStatementPath(actor)
	statement, err := safefs.ReadRegular(path, safefs.ReadOptions{MaxBytes: PQStatementLimit, DenyPerm: 0o077})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("read post-quantum statement for %q: %w", actor, err)
	}
	signature, err := safefs.ReadRegular(path+".sig", safefs.ReadOptions{MaxBytes: PQSignatureLimit, DenyPerm: 0o077})
	if err != nil {
		return nil, nil, false, fmt.Errorf("read post-quantum statement signature for %q: %w", actor, err)
	}
	return statement, signature, true, nil
}

// PQRecipient is the actor's stored PQ recipient bound to its keys, or empty.
func (reader Reader) PQRecipient(actor, ageRecipient, signingPublic string) (string, error) {
	payload, _, found, err := reader.PQStatement(actor)
	if err != nil || !found {
		return "", err
	}
	statement, err := credential.ParsePQStatement(payload)
	if err != nil {
		return "", fmt.Errorf("stored post-quantum statement for %q: %w", actor, err)
	}
	if statement.ActorID != actor || statement.AgeRecipient != ageRecipient ||
		statement.SigningPublic != signingPublic {
		return "", nil
	}
	return statement.PQRecipient, nil
}

// PQConflict reports whether the actor's quarantined statement differs from
// the stored one. Evidence without a stored statement is stale.
func (reader Reader) PQConflict(actor string) (bool, error) {
	stored, _, found, err := reader.PQStatement(actor)
	if err != nil || !found {
		return false, err
	}
	evidence, err := safefs.ReadRegular(reader.PQEvidencePath(actor), safefs.ReadOptions{MaxBytes: PQStatementLimit, DenyPerm: 0o077})
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && !bytes.Equal(stored, evidence), err
}

// ownKeys are the public fingerprints of this host, or nil while the ledger
// has no readable identity.
func (reader Reader) ownKeys() *domain.CredentialKeys {
	var identity struct {
		SchemaVersion int    `json:"schemaVersion"`
		ActorID       string `json:"actorId"`
		IdentityScope string `json:"identityScope"`
		AgeRecipient  string `json:"ageRecipient"`
		SigningPublic string `json:"signingPublic"`
	}
	if err := readProtectedJSON(filepath.Join(reader.Root, "identity.json"), &identity); err != nil || !domain.SafeID(identity.ActorID) {
		return nil
	}
	keys := reader.keys(identity.ActorID, identity.AgeRecipient, identity.SigningPublic, "pending")
	if keys.PQ == "yes" && !credential.IsPQRecipient(identity.AgeRecipient) {
		if _, err := os.Lstat(filepath.Join(reader.Root, "identity", "age-pq.txt")); err != nil {
			keys.PQ = "blocked"
		}
	}
	return &keys
}

// keys projects public keys to fingerprints; missing is the PQ state of an
// actor that has no post-quantum recipient.
func (reader Reader) keys(actor, ageRecipient, signingPublic, missing string) domain.CredentialKeys {
	keys := domain.CredentialKeys{ActorID: actor, AgeFingerprint: credential.AgeFingerprint(ageRecipient), PQ: missing}
	keys.SigningFingerprint, _ = credential.SigningFingerprint(signingPublic)
	recipient, err := reader.PQRecipient(actor, ageRecipient, signingPublic)
	conflict, conflictErr := reader.PQConflict(actor)
	switch {
	case conflict:
		keys.PQ = "conflict"
	case credential.IsPQRecipient(ageRecipient):
		keys.PQ = "yes"
	case err != nil || conflictErr != nil:
		keys.PQ = "unknown"
	case recipient != "":
		keys.PQ = "yes"
	}
	return keys
}
