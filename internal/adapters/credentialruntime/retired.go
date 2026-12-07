package credentialruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"golang.org/x/crypto/ssh"
)

const (
	retiredBundleNamespace = "subyard-keys-retired-v1"
	retiredStatementKind   = "retired-actors"
	retiredBundleLimit     = maximumOutput - 1
	retiredUnknownExchange = `unknown keys exchange action "retired"`
	retiredImportUnknown   = `unknown keys exchange action "retired-import"`
	signingKeyComment      = "subyard-credentials-host"
)

// retiredBundle is the signed exchange form of the actors a host retired.
type retiredBundle struct {
	SchemaVersion int    `json:"schemaVersion"`
	Statement     string `json:"statement"`
	Signature     string `json:"signature"`
}

type retiredStatement struct {
	SchemaVersion int            `json:"schemaVersion"`
	Kind          string         `json:"kind"`
	SignerActorID string         `json:"signerActorId"`
	Actors        []retiredActor `json:"actors"`
}

func validateRetiredActor(actor string, retired retiredActor) error {
	if retired.SchemaVersion != 1 || retired.ActorID != actor ||
		validateIdentity(Identity{SchemaVersion: credentialSchema, ActorID: actor, IdentityScope: "host",
			AgeRecipient: retired.AgeRecipient, SigningPublic: retired.SigningPublic}) != nil {
		return fmt.Errorf("retired actor %q is invalid", actor)
	}
	for revision, digest := range retired.Revisions {
		if !domain.SafeID(revision) || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
			return fmt.Errorf("retired actor %q lists an invalid revision", actor)
		}
	}
	return nil
}

func (runtime *Runtime) writeRetired(retired retiredActor) error {
	if retired.Revisions == nil {
		retired.Revisions = map[string]string{}
	}
	if err := validateRetiredActor(retired.ActorID, retired); err != nil {
		return err
	}
	payload, err := json.Marshal(retired)
	if err != nil {
		return err
	}
	if len(payload) > retiredFileLimit {
		return fmt.Errorf("retired actor %q history exceeds %d bytes", retired.ActorID, retiredFileLimit)
	}
	return atomicWrite(runtime.retiredPath(retired.ActorID), payload, 0o600)
}

// storedRetired reads an actor's retired file as written, if present.
func (runtime *Runtime) storedRetired(actor string) (retiredActor, bool, error) {
	keys, found, err := runtime.retiredKeys(actor)
	if err != nil || !found {
		return retiredActor{}, found, err
	}
	return retiredActor{SchemaVersion: 1, ActorID: actor, AgeRecipient: keys.AgeRecipient,
		SigningPublic: keys.SigningPublic, Revisions: maps.Clone(keys.revisions)}, true, nil
}

// mergeRetired adds revisions to the stored file of the same actor and keys.
// A stored file with other keys is replaced: live trust of those keys ended.
func (runtime *Runtime) mergeRetired(update retiredActor) error {
	stored, found, err := runtime.storedRetired(update.ActorID)
	if err != nil {
		return err
	}
	if found && stored.AgeRecipient == update.AgeRecipient && stored.SigningPublic == update.SigningPublic {
		if stored.Revisions == nil {
			stored.Revisions = map[string]string{}
		}
		maps.Copy(stored.Revisions, update.Revisions)
		update = stored
	}
	return runtime.writeRetired(update)
}

// retiredActorIDs lists retired actors that are neither this host nor a peer.
func (runtime *Runtime) retiredActorIDs() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(runtime.config.Root, "retired"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var actors []string
	for _, entry := range entries {
		actor, found := strings.CutSuffix(entry.Name(), ".json")
		if !found || entry.IsDir() || !domain.SafeID(actor) {
			continue
		}
		if _, live, err := runtime.resolveActor(actor, false); err != nil {
			return nil, err
		} else if !live {
			actors = append(actors, actor)
		}
	}
	return actors, nil
}

// withoutRetired drops retired actors from a new revision's recipients.
func (runtime *Runtime) withoutRetired(actors []string) ([]string, error) {
	kept := make([]string, 0, len(actors))
	for _, actor := range actors {
		if _, live, err := runtime.resolveActor(actor, false); err != nil {
			return nil, err
		} else if !live && domain.SafeID(actor) {
			if _, retired, err := runtime.retiredKeys(actor); err != nil {
				return nil, err
			} else if retired {
				continue
			}
		}
		kept = append(kept, actor)
	}
	return kept, nil
}

// historySigners writes allowed signers for history: live signers and the
// retired actors. Retired commit signatures carry no content: every record a
// retired actor signed must still be listed with its digest.
func (runtime *Runtime) historySigners(directory string) (string, error) {
	payload, err := os.ReadFile(runtime.allowedSigners)
	if err != nil {
		return "", err
	}
	actors, err := runtime.retiredActorIDs()
	if err != nil {
		return "", err
	}
	for _, actor := range actors {
		keys, found, err := runtime.retiredKeys(actor)
		if err != nil {
			return "", err
		}
		if fields := strings.Fields(keys.SigningPublic); found && len(fields) >= 2 {
			payload = append(payload, []byte(actor+" "+fields[0]+" "+fields[1]+"\n")...)
		}
	}
	path := filepath.Join(directory, "allowed_signers")
	return path, atomicWrite(path, payload, 0o600)
}

func (runtime *Runtime) signPayload(ctx context.Context, namespace string, payload []byte) ([]byte, error) {
	temporary, err := os.MkdirTemp("", ".subyard-sign-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	path := filepath.Join(temporary, "payload")
	if err := atomicWrite(path, payload, 0o600); err != nil {
		return nil, err
	}
	if _, err := runtime.run(ctx, runtime.sshKeygen,
		[]string{"-Y", "sign", "-q", "-f", runtime.signingKey, "-n", namespace, path}, nil, nil); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(temporary, "payload.sig"))
}

func (runtime *Runtime) verifyPayload(ctx context.Context, actor string, keys actorKeys, namespace string, payload, signature []byte) error {
	temporary, err := os.MkdirTemp("", ".subyard-verify-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)
	path := filepath.Join(temporary, "payload.sig")
	if err := atomicWrite(path, signature, 0o600); err != nil {
		return err
	}
	return runtime.verifySignature(ctx, actor, keys, namespace, path, bytes.NewReader(payload))
}

// retiredBundlePayload serves this host's retired actors, signed by it.
func (runtime *Runtime) retiredBundlePayload(ctx context.Context) ([]byte, error) {
	identity, err := runtime.Identity()
	if err != nil {
		return nil, err
	}
	actors, err := runtime.retiredActorIDs()
	if err != nil {
		return nil, err
	}
	statement := retiredStatement{SchemaVersion: 1, Kind: retiredStatementKind, SignerActorID: identity.ActorID,
		Actors: make([]retiredActor, 0, len(actors))}
	for _, actor := range actors {
		retired, found, err := runtime.storedRetired(actor)
		if err != nil {
			return nil, err
		}
		if found {
			if retired.Revisions == nil {
				retired.Revisions = map[string]string{}
			}
			statement.Actors = append(statement.Actors, retired)
		}
	}
	payload, err := json.Marshal(statement)
	if err != nil {
		return nil, err
	}
	signature, err := runtime.signPayload(ctx, retiredBundleNamespace, payload)
	if err != nil {
		return nil, fmt.Errorf("sign retired actors: %w", err)
	}
	bundle, err := json.Marshal(retiredBundle{SchemaVersion: 1,
		Statement: base64.StdEncoding.EncodeToString(payload), Signature: base64.StdEncoding.EncodeToString(signature)})
	if err == nil && len(bundle) > retiredBundleLimit {
		err = fmt.Errorf("retired actor bundle exceeds %d bytes", retiredBundleLimit)
	}
	return bundle, err
}

func decodeStrict(payload []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

func decodeRetiredBundle(payload []byte) (retiredStatement, []byte, []byte, error) {
	var bundle retiredBundle
	var statement retiredStatement
	if len(payload) > retiredBundleLimit {
		return statement, nil, nil, fmt.Errorf("retired actor bundle exceeds %d bytes", retiredBundleLimit)
	}
	if err := decodeStrict(payload, &bundle); err != nil || bundle.SchemaVersion != 1 {
		return statement, nil, nil, errors.New("retired actor bundle is malformed or of an unsupported version")
	}
	statementBytes, err := base64.StdEncoding.Strict().DecodeString(bundle.Statement)
	if err != nil {
		return statement, nil, nil, errors.New("retired actor statement is not base64")
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(bundle.Signature)
	if err != nil || len(signature) == 0 {
		return statement, nil, nil, errors.New("retired actor signature is not base64")
	}
	if err := decodeStrict(statementBytes, &statement); err != nil ||
		statement.SchemaVersion != 1 || statement.Kind != retiredStatementKind || !domain.SafeID(statement.SignerActorID) {
		return statement, nil, nil, errors.New("retired actor statement is malformed or of an unsupported version")
	}
	previous := ""
	for _, retired := range statement.Actors {
		if retired.ActorID <= previous {
			return statement, nil, nil, errors.New("retired actor statement is not sorted by unique actor")
		}
		previous = retired.ActorID
		if !domain.SafeID(retired.ActorID) {
			return statement, nil, nil, errors.New("retired actor statement names an invalid actor")
		}
		if err := validateRetiredActor(retired.ActorID, retired); err != nil {
			return statement, nil, nil, err
		}
	}
	return statement, statementBytes, signature, nil
}

// importRetiredBundle merges a live peer's retired actors. Every independent
// refusal is reported and nothing is written while any remains. The caller
// holds the ledger lock; expectedSigner is empty when any peer may sign.
func (runtime *Runtime) importRetiredBundle(ctx context.Context, payload []byte, expectedSigner string) error {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil
	}
	statement, statementBytes, signature, err := decodeRetiredBundle(payload)
	if err != nil {
		return err
	}
	if expectedSigner != "" && statement.SignerActorID != expectedSigner {
		return fmt.Errorf("retired actor bundle is signed by %s instead of the peer %s", statement.SignerActorID, expectedSigner)
	}
	signer, found, err := runtime.peerByActor(statement.SignerActorID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("retired actor bundle signer %s is not a trusted peer", statement.SignerActorID)
	}
	if err := runtime.verifyPayload(ctx, signer.ActorID, actorKeys{AgeRecipient: signer.AgeRecipient,
		SigningPublic: signer.SigningPublic, live: true}, retiredBundleNamespace, statementBytes, signature); err != nil {
		return fmt.Errorf("retired actor bundle of peer %q does not verify", signer.Name)
	}
	identity, err := runtime.Identity()
	if err != nil {
		return err
	}
	var refusals []error
	var updates []retiredActor
	for _, entry := range statement.Actors {
		update, changed, err := runtime.retiredUpdate(identity, signer.Name, entry)
		if err != nil {
			refusals = append(refusals, err)
		} else if changed {
			updates = append(updates, update)
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return err
	}
	for _, update := range updates {
		if err := runtime.writeRetired(update); err != nil {
			return err
		}
	}
	return nil
}

// retiredUpdate classifies one entry of a peer's retired actors: a locally
// retired actor merges its revisions, an unknown one is accepted, and one
// trusted here is refused.
func (runtime *Runtime) retiredUpdate(identity Identity, source string, entry retiredActor) (retiredActor, bool, error) {
	if entry.ActorID == identity.ActorID {
		return entry, false, fmt.Errorf("peer %q retired this host; untrust @%s here or trust this host again there", source, source)
	}
	if peer, live, err := runtime.peerByActor(entry.ActorID); err != nil {
		return entry, false, err
	} else if live {
		return entry, false, fmt.Errorf("actor %s is retired on peer %q but trusted here as %q; untrust @%s here or trust it again there",
			entry.ActorID, source, peer.Name, peer.Name)
	}
	stored, found, err := runtime.storedRetired(entry.ActorID)
	if err != nil || !found {
		return entry, err == nil, err
	}
	if stored.AgeRecipient != entry.AgeRecipient || stored.SigningPublic != entry.SigningPublic {
		return entry, false, fmt.Errorf("retired actor %s has other keys on peer %q", entry.ActorID, source)
	}
	if stored.Revisions == nil {
		stored.Revisions = map[string]string{}
	}
	var conflicts []string
	changed := false
	for revision, digest := range entry.Revisions {
		current, listed := stored.Revisions[revision]
		switch {
		case listed && current != digest:
			conflicts = append(conflicts, revision)
		case !listed:
			stored.Revisions[revision], changed = digest, true
		}
	}
	if len(conflicts) != 0 {
		slices.Sort(conflicts)
		return entry, false, fmt.Errorf("retired actor %s: %d revisions have other digests on peer %q (first %s)",
			entry.ActorID, len(conflicts), source, conflicts[0])
	}
	return stored, changed, nil
}

// exchangeRetired imports the peer's retired actors and sends this host's,
// before fetched history is verified. A peer without the actions has none.
func (runtime *Runtime) exchangeRetired(ctx context.Context, peer domain.CredentialPeer) error {
	var refusals []error
	payload, err := runtime.callPeer(ctx, peer, []string{"_keys-exchange", "retired"}, nil)
	switch {
	case err != nil && strings.Contains(err.Error(), retiredUnknownExchange):
	case err != nil:
		refusals = append(refusals, fmt.Errorf("read retired actors of peer %q: %w", peer.Name, err))
	default:
		if err := runtime.importRetiredBundle(ctx, payload, peer.ActorID); err != nil {
			refusals = append(refusals, err)
		}
	}
	own, err := runtime.retiredBundlePayload(ctx)
	if err != nil {
		return errors.Join(append(refusals, err)...)
	}
	if _, err := runtime.callPeer(ctx, peer, []string{"_keys-exchange", "retired-import"}, bytes.NewReader(own)); err != nil &&
		!strings.Contains(err.Error(), retiredImportUnknown) {
		refusals = append(refusals, fmt.Errorf("peer %q refused this host's retired actors: %w", peer.Name, err))
	}
	return domain.CollectOrderedRefusals(refusals...)
}

// sshSignaturePublicKey returns the authorized-key form of the key that made
// an armored SSH signature.
func sshSignaturePublicKey(armored []byte) (string, error) {
	text := strings.TrimSpace(string(armored))
	text, found := strings.CutPrefix(text, "-----BEGIN SSH SIGNATURE-----")
	if !found {
		return "", errors.New("not an SSH signature")
	}
	text, found = strings.CutSuffix(text, "-----END SSH SIGNATURE-----")
	if !found {
		return "", errors.New("not an SSH signature")
	}
	blob, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), ""))
	if err != nil || len(blob) < 14 || string(blob[:6]) != "SSHSIG" {
		return "", errors.New("SSH signature is malformed")
	}
	length := binary.BigEndian.Uint32(blob[10:14])
	if uint64(length) > uint64(len(blob)-14) {
		return "", errors.New("SSH signature is malformed")
	}
	key, err := ssh.ParsePublicKey(blob[14 : 14+length])
	if err != nil || key.Type() != ssh.KeyAlgoED25519 {
		return "", errors.New("SSH signature key is not ed25519")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " " + signingKeyComment, nil
}

// actorOfSigningKey derives the actor ID that Initialize gives a signing key.
func actorOfSigningKey(public string) string {
	digest := sha256.Sum256([]byte(public + "\n"))
	return "host-" + hex.EncodeToString(digest[:8])
}

// retiredRepair is a retired actor rebuilt from the local shared ledger.
type retiredRepair struct {
	Retired         retiredActor
	RecipientSource string
	Signed          int
}

// planRetiredRepair rebuilds an untrusted actor's retired file from the
// local shared ledger: the signing key from its record signatures, checked
// against the actor ID, and the age recipient from its post-quantum statement
// or from ciphertexts where it is the only unknown recipient.
func (runtime *Runtime) planRetiredRepair(ctx context.Context, actor string) (retiredRepair, error) {
	if _, live, err := runtime.resolveActor(actor, false); err != nil {
		return retiredRepair{}, err
	} else if live {
		return retiredRepair{}, fmt.Errorf("actor %s is this host or a trusted peer; there is nothing to repair", actor)
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return retiredRepair{}, err
	}
	stored, storedFound, err := runtime.storedRetired(actor)
	if err != nil {
		return retiredRepair{}, err
	}
	repair := retiredRepair{Retired: retiredActor{SchemaVersion: 1, ActorID: actor, Revisions: map[string]string{}}}
	var refusals []error
	keys := map[string]int{}
	for _, revision := range revisions {
		if revision.ActorID != actor {
			continue
		}
		path := runtime.recordPath(sharedLedger, revision.CredentialID, revision.RevisionID)
		signature, err := os.ReadFile(path + ".sig")
		if err == nil {
			var public string
			if public, err = sshSignaturePublicKey(signature); err == nil {
				keys[public]++
			}
		}
		if err != nil {
			refusals = append(refusals, fmt.Errorf("revision %s: %w", revision.RevisionID, err))
			continue
		}
		digest, err := recordDigest(path)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		repair.Retired.Revisions[revision.RevisionID] = digest
		repair.Signed++
	}
	signing := ""
	switch {
	case len(keys) > 1:
		refusals = append(refusals, fmt.Errorf("revisions of actor %s are signed by %d different keys", actor, len(keys)))
	case len(keys) == 1:
		for public := range keys {
			signing = public
		}
	case storedFound:
		signing = stored.SigningPublic
	}
	if signing == "" {
		if statement, err := runtime.pqStatementKeys(ctx, actor); err == nil {
			signing = statement.SigningPublic
		}
	}
	if signing == "" {
		refusals = append(refusals, fmt.Errorf("no signing key of actor %s is in the local ledger", actor))
	} else if actorOfSigningKey(signing) != actor {
		refusals = append(refusals, fmt.Errorf("the signing key in the signatures does not belong to actor %s", actor))
		signing = ""
	}
	repair.Retired.SigningPublic = signing
	if signing != "" {
		keys := actorKeys{SigningPublic: signing}
		for revision := range repair.Retired.Revisions {
			if err := runtime.verifyRepairedRevision(ctx, revisions, revision, actor, keys); err != nil {
				refusals = append(refusals, err)
			}
		}
		recipient, source, err := runtime.repairedRecipient(ctx, actor, signing, revisions)
		if err != nil {
			refusals = append(refusals, err)
		}
		repair.Retired.AgeRecipient, repair.RecipientSource = recipient, source
	}
	if storedFound && signing != "" && repair.Retired.AgeRecipient != "" &&
		(stored.SigningPublic != signing || stored.AgeRecipient != repair.Retired.AgeRecipient) {
		refusals = append(refusals, fmt.Errorf("the stored retired file of actor %s has other keys", actor))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return retiredRepair{}, err
	}
	if storedFound {
		for revision, digest := range stored.Revisions {
			if _, listed := repair.Retired.Revisions[revision]; !listed {
				repair.Retired.Revisions[revision] = digest
			}
		}
	}
	return repair, nil
}

func (runtime *Runtime) verifyRepairedRevision(ctx context.Context, revisions []domain.CredentialMetadata, revisionID, actor string, keys actorKeys) error {
	for _, revision := range revisions {
		if revision.RevisionID != revisionID {
			continue
		}
		path := runtime.recordPath(sharedLedger, revision.CredentialID, revision.RevisionID)
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		if err := runtime.verifySignature(ctx, actor, keys, "subyard-keys", path+".sig", file); err != nil {
			return fmt.Errorf("revision %s signature does not verify with the recovered key", revisionID)
		}
		return nil
	}
	return fmt.Errorf("revision %s is missing", revisionID)
}

// pqStatementKeys returns the actor's stored statement when its own key
// signed it and the key belongs to the actor ID.
func (runtime *Runtime) pqStatementKeys(ctx context.Context, actor string) (credential.PQStatement, error) {
	payload, signature, found, err := runtime.storedPQStatement(actor)
	if err != nil || !found {
		return credential.PQStatement{}, firstError(err, errors.New("no statement"))
	}
	statement, err := credential.ParsePQStatement(payload)
	if err != nil || statement.ActorID != actor || actorOfSigningKey(statement.SigningPublic) != actor {
		return credential.PQStatement{}, errors.New("statement does not belong to the actor")
	}
	keys := actorKeys{AgeRecipient: statement.AgeRecipient, SigningPublic: statement.SigningPublic}
	if err := runtime.verifyPQEntry(ctx, statement, payload, signature, keys); err != nil {
		return credential.PQStatement{}, err
	}
	return statement, nil
}

// repairedRecipient finds the actor's classic age recipient.
func (runtime *Runtime) repairedRecipient(ctx context.Context, actor, signing string, revisions []domain.CredentialMetadata) (string, string, error) {
	if statement, err := runtime.pqStatementKeys(ctx, actor); err == nil && statement.SigningPublic == signing {
		return statement.AgeRecipient, "post-quantum statement", nil
	}
	candidates := map[string]struct{}{}
	for _, revision := range revisions {
		if !slices.Contains(revision.RecipientActors, actor) {
			continue
		}
		recipients, err := recordRecipients(runtime.recordPath(sharedLedger, revision.CredentialID, revision.RevisionID))
		if err != nil {
			return "", "", err
		}
		if credential.IsPQRecordSet(recipients) {
			continue
		}
		remaining := slices.Clone(recipients)
		complete := true
		for _, other := range revision.RecipientActors {
			if other == actor {
				continue
			}
			keys, found, err := runtime.resolveActor(other, true)
			if err != nil {
				return "", "", err
			}
			if !found {
				complete = false
				break
			}
			remaining = slices.DeleteFunc(remaining, func(recipient string) bool { return recipient == keys.AgeRecipient })
		}
		if complete && len(remaining) == 1 {
			candidates[remaining[0]] = struct{}{}
		}
	}
	switch len(candidates) {
	case 0:
		return "", "", fmt.Errorf("no age recipient of actor %s can be determined from the local ledger", actor)
	case 1:
		for recipient := range candidates {
			return recipient, "ciphertext recipients", nil
		}
	}
	return "", "", fmt.Errorf("revisions name %d different age recipients for actor %s", len(candidates), actor)
}
