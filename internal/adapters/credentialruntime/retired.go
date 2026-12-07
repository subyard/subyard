package credentialruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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
)

const (
	retiredBundleNamespace = "subyard-keys-retired-v1"
	retiredStatementKind   = "retired-actors"
	// retiredBundleLimit fits one retired file at its limit after base64.
	retiredBundleLimit     = 2 * retiredFileLimit
	retiredUnknownExchange = `unknown keys exchange action "retired"`
	retiredImportUnknown   = `unknown keys exchange action "retired-import"`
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
	Actors        []retiredEntry `json:"actors"`
}

// retiredEntry names a retired actor and its revision digests. Its keys come
// from this host's retired file or from the actor's own signed statement.
type retiredEntry struct {
	ActorID   string            `json:"actorId"`
	Revisions map[string]string `json:"revisions"`
	Statement *pqBundleEntry    `json:"statement,omitempty"`
}

// retiredLate is retired/late/<actor>.json: revisions a peer listed after
// this host had retired the actor. They verify but are never materialized.
type retiredLate struct {
	SchemaVersion int               `json:"schemaVersion"`
	Revisions     map[string]string `json:"revisions"`
}

func validateRetiredRevisions(actor string, revisions map[string]string) error {
	for revision, digest := range revisions {
		if !domain.SafeID(revision) || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
			return fmt.Errorf("retired actor %q lists an invalid revision", actor)
		}
	}
	return nil
}

func validateRetiredActor(actor string, retired retiredActor) error {
	if retired.SchemaVersion != 1 || retired.ActorID != actor ||
		validateIdentity(Identity{SchemaVersion: credentialSchema, ActorID: actor, IdentityScope: "host",
			AgeRecipient: retired.AgeRecipient, SigningPublic: retired.SigningPublic}) != nil {
		return fmt.Errorf("retired actor %q is invalid", actor)
	}
	return validateRetiredRevisions(actor, retired.Revisions)
}

func mergedRevisions(stored, incoming map[string]string) map[string]string {
	merged := maps.Clone(stored)
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, incoming)
	return merged
}

func (runtime *Runtime) retiredLatePath(actor string) string {
	return filepath.Join(runtime.config.Root, "retired", "late", actor+".json")
}

func writeBoundedJSON(path, actor string, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(payload) > retiredFileLimit {
		return fmt.Errorf("retired actor %q history exceeds %d bytes", actor, retiredFileLimit)
	}
	return atomicWrite(path, payload, 0o600)
}

// writeRetired stores a retired actor and, when late is not nil, the
// revisions peers listed after this host retired it. Late entries the file
// itself lists are dropped: this host vouched for them.
func (runtime *Runtime) writeRetired(retired retiredActor, late map[string]string) error {
	if retired.Revisions == nil {
		retired.Revisions = map[string]string{}
	}
	if err := validateRetiredActor(retired.ActorID, retired); err != nil {
		return err
	}
	if err := writeBoundedJSON(runtime.retiredPath(retired.ActorID), retired.ActorID, retired); err != nil {
		return err
	}
	stored, found, err := runtime.retiredKeys(retired.ActorID)
	if err != nil {
		return err
	}
	if late == nil && found {
		late = stored.late
	}
	late = maps.Clone(late)
	maps.DeleteFunc(late, func(revision, _ string) bool { _, listed := retired.Revisions[revision]; return listed })
	path := runtime.retiredLatePath(retired.ActorID)
	if len(late) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if err := writeBoundedJSON(path, retired.ActorID, retiredLate{SchemaVersion: 1, Revisions: late}); err != nil {
		return err
	}
	return runtime.rebuildRetiredSigners()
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

func (runtime *Runtime) retiredSignersPath() string {
	return filepath.Join(runtime.config.Root, "retired_signers")
}

// rebuildRetiredSigners writes the allowed signers of retired actors, which
// verify their listed records and their commits.
func (runtime *Runtime) rebuildRetiredSigners() error {
	actors, err := runtime.retiredActorIDs()
	if err != nil {
		return err
	}
	var payload []byte
	for _, actor := range actors {
		keys, found, err := runtime.retiredKeys(actor)
		if err != nil {
			return err
		}
		if fields := strings.Fields(keys.SigningPublic); found && len(fields) >= 2 {
			payload = append(payload, []byte(actor+" "+fields[0]+" "+fields[1]+"\n")...)
		}
	}
	return atomicWrite(runtime.retiredSignersPath(), payload, 0o600)
}

func (runtime *Runtime) retiredSignersFile() (string, error) {
	path := runtime.retiredSignersPath()
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return path, runtime.rebuildRetiredSigners()
	} else if err != nil {
		return "", err
	}
	return path, nil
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
	return os.ReadFile(path + ".sig")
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
		Actors: make([]retiredEntry, 0, len(actors))}
	for _, actor := range actors {
		keys, found, err := runtime.retiredKeys(actor)
		if err != nil || !found {
			return nil, err
		}
		entry := retiredEntry{ActorID: actor, Revisions: keys.revisions}
		if payload, signature, found, err := runtime.storedPQStatement(actor); err != nil {
			return nil, err
		} else if found {
			entry.Statement = &pqBundleEntry{Statement: base64.StdEncoding.EncodeToString(payload),
				Signature: base64.StdEncoding.EncodeToString(signature)}
		}
		statement.Actors = append(statement.Actors, entry)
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
	for _, entry := range statement.Actors {
		if entry.ActorID <= previous || !domain.SafeID(entry.ActorID) {
			return statement, nil, nil, errors.New("retired actor statement is not sorted by unique valid actor")
		}
		previous = entry.ActorID
		if err := validateRetiredRevisions(entry.ActorID, entry.Revisions); err != nil {
			return statement, nil, nil, err
		}
	}
	return statement, statementBytes, signature, nil
}

// retiredChange is what one bundle entry writes.
type retiredChange struct {
	retired   retiredActor
	late      map[string]string
	statement []byte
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
	var changes []retiredChange
	for _, entry := range statement.Actors {
		change, err := runtime.retiredUpdate(ctx, identity, signer.Name, entry)
		if err != nil {
			refusals = append(refusals, err)
		} else if change != nil {
			changes = append(changes, *change)
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return err
	}
	for _, change := range changes {
		if err := runtime.writeRetired(change.retired, change.late); err != nil {
			return err
		}
		if change.statement != nil {
			if _, err := runtime.importPQBundle(ctx, change.statement); err != nil {
				return err
			}
		}
	}
	return nil
}

// retiredUpdate classifies one entry of a peer's retired actors. An actor
// retired here gains the new revisions as late ones; an unknown actor is
// stored with the keys of its own signed statement; this host and trusted
// peers are refused.
func (runtime *Runtime) retiredUpdate(ctx context.Context, identity Identity, source string, entry retiredEntry) (*retiredChange, error) {
	if entry.ActorID == identity.ActorID {
		return nil, fmt.Errorf("peer %q retired this host; untrust @%s here or trust this host again there", source, source)
	}
	if peer, live, err := runtime.peerByActor(entry.ActorID); err != nil {
		return nil, err
	} else if live {
		return nil, fmt.Errorf("actor %s is retired on peer %q but trusted here as %q; untrust @%s here or trust it again there",
			entry.ActorID, source, peer.Name, peer.Name)
	}
	stored, found, err := runtime.retiredKeys(entry.ActorID)
	if err != nil {
		return nil, err
	}
	if !found {
		return runtime.anchoredRetired(ctx, source, entry)
	}
	var conflicts []string
	late := maps.Clone(stored.late)
	for revision, digest := range entry.Revisions {
		if current, listed := stored.revisions[revision]; listed && current != digest {
			conflicts = append(conflicts, revision)
		} else if !listed {
			late[revision] = digest
		}
	}
	if len(conflicts) != 0 {
		slices.Sort(conflicts)
		return nil, fmt.Errorf("retired actor %s: %d revisions have other digests on peer %q (first %s)",
			entry.ActorID, len(conflicts), source, conflicts[0])
	}
	if len(late) == len(stored.late) {
		return nil, nil
	}
	retired := retiredActor{SchemaVersion: 1, ActorID: entry.ActorID, AgeRecipient: stored.AgeRecipient,
		SigningPublic: stored.SigningPublic, Revisions: make(map[string]string)}
	for revision, digest := range stored.revisions {
		if _, isLate := stored.late[revision]; !isLate {
			retired.Revisions[revision] = digest
		}
	}
	return &retiredChange{retired: retired, late: late}, nil
}

// anchoredRetired accepts an actor unknown here only with its own statement,
// signed by a key whose digest is the actor ID.
func (runtime *Runtime) anchoredRetired(ctx context.Context, source string, entry retiredEntry) (*retiredChange, error) {
	if entry.Statement == nil {
		fmt.Fprintf(runtime.config.Stderr, "  [warn] retired actor %s of peer %q skipped: no statement of its own anchors its keys\n", entry.ActorID, source)
		return nil, nil
	}
	parsed, payload, signature, unknown, err := parsePQEntry(*entry.Statement)
	if err == nil && unknown {
		err = errors.New("unsupported statement")
	}
	if err == nil {
		err = runtime.verifyActorStatement(ctx, entry.ActorID, parsed, payload, signature)
	}
	if err != nil {
		return nil, fmt.Errorf("retired actor %s of peer %q: %w", entry.ActorID, source, err)
	}
	bundle, err := json.Marshal(pqBundle{SchemaVersion: 1, Statements: []pqBundleEntry{*entry.Statement}})
	if err != nil {
		return nil, err
	}
	return &retiredChange{retired: retiredActor{SchemaVersion: 1, ActorID: entry.ActorID, AgeRecipient: parsed.AgeRecipient,
		SigningPublic: parsed.SigningPublic, Revisions: entry.Revisions}, statement: bundle}, nil
}

// verifyActorStatement checks that a statement belongs to actor: its signing
// key derives the actor ID and signed the statement.
func (runtime *Runtime) verifyActorStatement(ctx context.Context, actor string, statement credential.PQStatement, payload, signature []byte) error {
	if statement.ActorID != actor || actorOfSigningKey(statement.SigningPublic) != actor {
		return errors.New("its statement signing key does not derive the actor ID")
	}
	return runtime.verifyPQEntry(ctx, statement, payload, signature,
		actorKeys{AgeRecipient: statement.AgeRecipient, SigningPublic: statement.SigningPublic})
}

// actorOfSigningKey derives the actor ID that Initialize gives a signing key.
func actorOfSigningKey(public string) string {
	digest := sha256.Sum256([]byte(public + "\n"))
	return "host-" + hex.EncodeToString(digest[:8])
}

// peerHasRetired reports whether a peer runs a release with retired actors.
func (runtime *Runtime) peerHasRetired(ctx context.Context, peer domain.CredentialPeer) (bool, []byte, error) {
	payload, err := runtime.callPeerLimit(ctx, peer, []string{"_keys-exchange", "retired"}, nil, retiredBundleLimit+1)
	if err != nil && strings.Contains(err.Error(), retiredUnknownExchange) {
		return false, nil, nil
	}
	return err == nil, payload, err
}

// exchangeRetired imports the peer's retired actors and sends this host's,
// before fetched history is verified. A peer without the actions has none.
func (runtime *Runtime) exchangeRetired(ctx context.Context, peer domain.CredentialPeer) error {
	var refusals []error
	if _, payload, err := runtime.peerHasRetired(ctx, peer); err != nil {
		refusals = append(refusals, fmt.Errorf("read retired actors of peer %q: %w", peer.Name, err))
	} else if err := runtime.importRetiredBundle(ctx, payload, peer.ActorID); err != nil {
		refusals = append(refusals, err)
	}
	own, err := runtime.retiredBundlePayload(ctx)
	if err != nil {
		return domain.CollectOrderedRefusals(append(refusals, err)...)
	}
	if _, err := runtime.callPeer(ctx, peer, []string{"_keys-exchange", "retired-import"}, bytes.NewReader(own)); err != nil &&
		!strings.Contains(err.Error(), retiredImportUnknown) {
		refusals = append(refusals, fmt.Errorf("peer %q refused this host's retired actors: %w", peer.Name, err))
	}
	return domain.CollectOrderedRefusals(refusals...)
}

// lateCredentials maps each shared credential to a retired actor when a head
// reaches a late revision of that actor without passing a revision this host
// signed. Such a credential is unresolved: it is neither materialized nor
// changed automatically until an explicit resolve, rotate or rollback.
func (runtime *Runtime) lateCredentials(revisions []domain.CredentialMetadata) (map[string]string, error) {
	actors, err := runtime.retiredActorIDs()
	if err != nil {
		return nil, err
	}
	late := map[string]string{}
	for _, actor := range actors {
		keys, found, err := runtime.retiredKeys(actor)
		if err != nil {
			return nil, err
		}
		for revision := range keys.late {
			if found {
				late[revision] = actor
			}
		}
	}
	result := map[string]string{}
	if len(late) == 0 {
		return result, nil
	}
	identity, err := runtime.Identity()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]domain.CredentialMetadata, len(revisions))
	for _, revision := range revisions {
		byID[revision.RevisionID] = revision
	}
	for _, credentialID := range credentialIDs(revisions) {
		pending := headIDs(credential.Heads(revisions, credentialID))
		seen := map[string]bool{}
		for len(pending) != 0 && result[credentialID] == "" {
			revision, found := byID[pending[0]]
			pending = pending[1:]
			if !found || seen[revision.RevisionID] || revision.ActorID == identity.ActorID {
				continue
			}
			seen[revision.RevisionID] = true
			if actor := late[revision.RevisionID]; actor != "" {
				result[credentialID] = actor
			}
			pending = append(pending, revision.Parents...)
		}
	}
	return result, nil
}

func lateCredentialError(credentialID, actor string) error {
	return fmt.Errorf("%s carries revisions retired actor %s wrote after its retirement here; resolve or rotate it before materializing",
		credentialID, actor)
}

// retiredRepair is a retired actor rebuilt from the local shared ledger.
type retiredRepair struct {
	Retired retiredActor
}

// planRetiredRepair rebuilds an untrusted actor's retired file from its own
// stored statement, whose signing key must derive the actor ID, and lists
// the local shared revisions that key signed.
func (runtime *Runtime) planRetiredRepair(ctx context.Context, actor string) (retiredRepair, error) {
	if _, live, err := runtime.resolveActor(actor, false); err != nil {
		return retiredRepair{}, err
	} else if live {
		return retiredRepair{}, fmt.Errorf("actor %s is this host or a trusted peer; there is nothing to repair", actor)
	}
	payload, signature, found, err := runtime.storedPQStatement(actor)
	if err != nil {
		return retiredRepair{}, err
	}
	if !found {
		return retiredRepair{}, fmt.Errorf("no statement of actor %s is stored; if that host is reachable, run trust @<peer> then untrust @<peer>", actor)
	}
	statement, err := credential.ParsePQStatement(payload)
	if err == nil {
		err = runtime.verifyActorStatement(ctx, actor, statement, payload, signature)
	}
	if err != nil {
		return retiredRepair{}, fmt.Errorf("stored statement of actor %s: %w", actor, err)
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return retiredRepair{}, err
	}
	keys := actorKeys{AgeRecipient: statement.AgeRecipient, SigningPublic: statement.SigningPublic}
	repair := retiredRepair{Retired: retiredActor{SchemaVersion: 1, ActorID: actor, AgeRecipient: statement.AgeRecipient,
		SigningPublic: statement.SigningPublic, Revisions: map[string]string{}}}
	var refusals []error
	for _, revision := range revisions {
		if revision.ActorID != actor {
			continue
		}
		path := runtime.recordPath(sharedLedger, revision.CredentialID, revision.RevisionID)
		record, err := os.ReadFile(path)
		if err == nil {
			var signature []byte
			if signature, err = os.ReadFile(path + ".sig"); err == nil {
				err = runtime.verifyPayload(ctx, actor, keys, "subyard-keys", record, signature)
			}
		}
		if err != nil {
			refusals = append(refusals, fmt.Errorf("revision %s does not verify with the stated signing key", revision.RevisionID))
			continue
		}
		digest := sha256.Sum256(record)
		repair.Retired.Revisions[revision.RevisionID] = hex.EncodeToString(digest[:])
	}
	if stored, found, err := runtime.retiredKeys(actor); err != nil {
		refusals = append(refusals, err)
	} else if found && (stored.SigningPublic != keys.SigningPublic || stored.AgeRecipient != keys.AgeRecipient) {
		refusals = append(refusals, fmt.Errorf("the stored retired file of actor %s has other keys", actor))
	} else if found {
		repair.Retired.Revisions = mergedRevisions(stored.revisions, repair.Retired.Revisions)
		maps.DeleteFunc(repair.Retired.Revisions, func(revision, _ string) bool { _, late := stored.late[revision]; return late })
	}
	return repair, domain.CollectRefusals(refusals...)
}
