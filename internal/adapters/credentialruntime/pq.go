package credentialruntime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

const (
	pqBundleLimit     = 1 << 20
	pqBundleEntries   = 256
	pqStatementLimit  = 8 << 10
	pqSignatureLimit  = 4 << 10
	pqStatementName   = "statement.json"
	pqUnknownExchange = `unknown keys exchange action "pq-statements"`
)

// actorKeys is the public identity of an actor for record verification:
// this host, an enrolled peer, or a retired actor kept for history only.
type actorKeys struct {
	AgeRecipient, SigningPublic string
	live                        bool
}

type retiredActor struct {
	SchemaVersion int    `json:"schemaVersion"`
	ActorID       string `json:"actorId"`
	AgeRecipient  string `json:"ageRecipient"`
	SigningPublic string `json:"signingPublic"`
}

type pqBundleEntry struct {
	Statement string `json:"statement"`
	Signature string `json:"signature"`
}

type pqBundle struct {
	SchemaVersion int             `json:"schemaVersion"`
	Statements    []pqBundleEntry `json:"statements"`
}

type pqImportSummary struct{ Imported, Unchanged, Skipped, Unknown, Conflicts int }

// resolveActor looks an actor up as this host, then enrolled peers, then
// retired actors when history is set.
func (runtime *Runtime) resolveActor(actor string, history bool) (actorKeys, bool, error) {
	identity, err := runtime.Identity()
	if err != nil {
		return actorKeys{}, false, err
	}
	if actor == identity.ActorID {
		return actorKeys{identity.AgeRecipient, identity.SigningPublic, true}, true, nil
	}
	peer, found, err := runtime.peerByActor(actor)
	if err != nil || found {
		return actorKeys{peer.AgeRecipient, peer.SigningPublic, true}, found, err
	}
	if !history || !domain.SafeID(actor) {
		return actorKeys{}, false, nil
	}
	var retired retiredActor
	if err := readProtectedJSON(filepath.Join(runtime.config.Root, "retired", actor+".json"), &retired); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return actorKeys{}, false, nil
		}
		return actorKeys{}, false, fmt.Errorf("read retired actor %q: %w", actor, err)
	}
	if retired.SchemaVersion != 1 || retired.ActorID != actor ||
		validateIdentity(Identity{SchemaVersion: credentialSchema, ActorID: actor, IdentityScope: "host",
			AgeRecipient: retired.AgeRecipient, SigningPublic: retired.SigningPublic}) != nil {
		return actorKeys{}, false, fmt.Errorf("retired actor %q is invalid", actor)
	}
	return actorKeys{retired.AgeRecipient, retired.SigningPublic, false}, true, nil
}

func (runtime *Runtime) pqStatementPath(actor string) string {
	return filepath.Join(runtime.config.Root, "pq", actor, pqStatementName)
}

// storedPQStatement reads a stored statement and its signature, if present.
func (runtime *Runtime) storedPQStatement(actor string) ([]byte, []byte, bool, error) {
	path := runtime.pqStatementPath(actor)
	statement, err := safefs.ReadRegular(path, safefs.ReadOptions{MaxBytes: pqStatementLimit, DenyPerm: 0o077})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("read post-quantum statement for %q: %w", actor, err)
	}
	signature, err := safefs.ReadRegular(path+".sig", safefs.ReadOptions{MaxBytes: pqSignatureLimit, DenyPerm: 0o077})
	if err != nil {
		return nil, nil, false, fmt.Errorf("read post-quantum statement signature for %q: %w", actor, err)
	}
	return statement, signature, true, nil
}

// pqRecipient is the actor's stored PQ recipient bound to keys, or empty.
func (runtime *Runtime) pqRecipient(actor string, keys actorKeys) (string, error) {
	payload, _, found, err := runtime.storedPQStatement(actor)
	if err != nil || !found {
		return "", err
	}
	statement, err := credential.ParsePQStatement(payload)
	if err != nil {
		return "", fmt.Errorf("stored post-quantum statement for %q: %w", actor, err)
	}
	if statement.ActorID != actor || statement.AgeRecipient != keys.AgeRecipient ||
		statement.SigningPublic != keys.SigningPublic {
		return "", nil
	}
	return statement.PQRecipient, nil
}

// recipientSets resolves the classic and, when complete, PQ recipient sets.
func (runtime *Runtime) recipientSets(actors []string, history bool) ([]string, []string, bool, error) {
	classic := make(map[string]string, len(actors))
	pq := make(map[string]string, len(actors))
	for _, actor := range actors {
		keys, found, err := runtime.resolveActor(actor, history)
		if err != nil {
			return nil, nil, false, err
		}
		if !found {
			continue
		}
		classic[actor] = keys.AgeRecipient
		if pq[actor], err = runtime.pqRecipient(actor, keys); err != nil {
			return nil, nil, false, err
		}
	}
	classicSet, pqSet, complete, err := credential.RecipientSets(actors, classic, pq)
	if err == nil && len(classicSet) == 0 {
		err = errors.New("a revision must have at least one age recipient")
	}
	return classicSet, pqSet, complete, err
}

// verifySignature checks an SSH signature file against one actor's signing
// key; a key not in allowed_signers gets a one-line temporary file.
func (runtime *Runtime) verifySignature(ctx context.Context, actor string, keys actorKeys, namespace, signature string, content io.Reader) error {
	allowed := runtime.allowedSigners
	if !keys.live {
		fields := strings.Fields(keys.SigningPublic)
		if len(fields) < 2 {
			return fmt.Errorf("actor %q has no signing key", actor)
		}
		temporary, err := os.MkdirTemp("", ".subyard-signers-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temporary)
		allowed = filepath.Join(temporary, "allowed_signers")
		if err := atomicWrite(allowed, []byte(actor+" "+fields[0]+" "+fields[1]+"\n"), 0o600); err != nil {
			return err
		}
	}
	_, err := runtime.run(ctx, runtime.sshKeygen,
		[]string{"-Y", "verify", "-q", "-f", allowed, "-I", actor, "-n", namespace, "-s", signature}, content, nil)
	return err
}

// decodePQBundle checks only the envelope; entries are validated one by one.
func decodePQBundle(payload []byte) ([]pqBundleEntry, error) {
	if len(payload) > pqBundleLimit {
		return nil, errors.New("post-quantum statement bundle exceeds 1 MiB")
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, nil
	}
	var bundle pqBundle
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		return nil, fmt.Errorf("post-quantum statement bundle is malformed: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("post-quantum statement bundle has trailing data")
	}
	if bundle.SchemaVersion != 1 || len(bundle.Statements) > pqBundleEntries {
		return nil, errors.New("post-quantum statement bundle has an unsupported version or too many entries")
	}
	return bundle.Statements, nil
}

// parsePQEntry decodes one entry; unknown reports a future kind or version.
func parsePQEntry(entry pqBundleEntry) (statement credential.PQStatement, payload, signature []byte, unknown bool, err error) {
	if payload, err = base64.StdEncoding.Strict().DecodeString(entry.Statement); err != nil {
		return statement, nil, nil, false, errors.New("statement is not base64")
	}
	if signature, err = base64.StdEncoding.Strict().DecodeString(entry.Signature); err != nil {
		return statement, nil, nil, false, errors.New("signature is not base64")
	}
	var head struct {
		SchemaVersion int    `json:"schemaVersion"`
		Kind          string `json:"kind"`
	}
	if err := json.Unmarshal(payload, &head); err != nil {
		return statement, nil, nil, false, errors.New("statement is not JSON")
	}
	if head.SchemaVersion != 1 || head.Kind != credential.PQStatementKind {
		return statement, nil, nil, true, nil
	}
	if len(payload) > pqStatementLimit || len(signature) > pqSignatureLimit || len(signature) == 0 {
		return statement, nil, nil, false, errors.New("statement or signature exceeds its size limit")
	}
	statement, err = credential.ParsePQStatement(payload)
	return statement, payload, signature, false, err
}

func (runtime *Runtime) verifyPQEntry(ctx context.Context, statement credential.PQStatement, payload, signature []byte, keys actorKeys) error {
	if statement.AgeRecipient != keys.AgeRecipient || statement.SigningPublic != keys.SigningPublic {
		return errors.New("statement does not match the actor's enrolled identity")
	}
	temporary, err := os.MkdirTemp("", ".subyard-pq-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)
	path := filepath.Join(temporary, "statement.sig")
	if err := atomicWrite(path, signature, 0o600); err != nil {
		return err
	}
	if err := runtime.verifySignature(ctx, statement.ActorID, keys, credential.PQStatementNamespace,
		path, bytes.NewReader(payload)); err != nil {
		return errors.New("statement signature does not verify")
	}
	return nil
}

// importPQBundle stores verified set-once statements of known actors. The
// caller holds the ledger lock. Only envelope violations fail the import.
func (runtime *Runtime) importPQBundle(ctx context.Context, payload []byte) (pqImportSummary, error) {
	var summary pqImportSummary
	entries, err := decodePQBundle(payload)
	if err != nil {
		return summary, err
	}
	previous := ""
	for index, entry := range entries {
		statement, statementBytes, signature, unknown, err := parsePQEntry(entry)
		if unknown {
			summary.Unknown++
			continue
		}
		skip := func(reason string) {
			summary.Skipped++
			fmt.Fprintf(runtime.config.Stderr, "  [warn] post-quantum statement %d (%s) skipped: %s\n",
				index, firstNonEmpty(statement.ActorID, "unknown actor"), reason)
		}
		if err != nil {
			skip(err.Error())
			continue
		}
		if statement.ActorID <= previous {
			skip("entries are not sorted by unique actor")
			continue
		}
		previous = statement.ActorID
		keys, found, err := runtime.resolveActor(statement.ActorID, true)
		if err != nil {
			return summary, err
		}
		if !found {
			skip("actor is not enrolled")
			continue
		}
		stored, _, exists, err := runtime.storedPQStatement(statement.ActorID)
		if err != nil {
			return summary, err
		}
		if exists && bytes.Equal(stored, statementBytes) {
			summary.Unchanged++
			continue
		}
		if err := runtime.verifyPQEntry(ctx, statement, statementBytes, signature, keys); err != nil {
			skip(err.Error())
			continue
		}
		if exists {
			summary.Conflicts++
			evidence := filepath.Join(runtime.quarantine, "pq", statement.ActorID, pqStatementName)
			if _, err := os.Lstat(evidence); errors.Is(err, fs.ErrNotExist) {
				if err := atomicWrite(evidence+".sig", signature, 0o600); err != nil {
					return summary, err
				}
				if err := atomicWrite(evidence, statementBytes, 0o600); err != nil {
					return summary, err
				}
			}
			fmt.Fprintf(runtime.config.Stderr,
				"  [warn] actor %q has a different post-quantum statement than the stored one; kept the stored statement, evidence in %s\n",
				statement.ActorID, evidence)
			continue
		}
		path := runtime.pqStatementPath(statement.ActorID)
		if err := atomicWrite(path+".sig", signature, 0o600); err != nil {
			return summary, err
		}
		if err := safefs.WriteFile(path, statementBytes, safefs.Options{
			Mode: 0o600, ParentMode: 0o700, TempPattern: ".subyard-write-*", NoReplace: true,
		}); err != nil {
			return summary, err
		}
		summary.Imported++
	}
	return summary, nil
}

// pqBundlePayload serves every stored statement; ReadDir sorts them by actor.
func (runtime *Runtime) pqBundlePayload() ([]byte, error) {
	entries, err := os.ReadDir(filepath.Join(runtime.config.Root, "pq"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	bundle := pqBundle{SchemaVersion: 1, Statements: []pqBundleEntry{}}
	for _, entry := range entries {
		if !entry.IsDir() || !domain.SafeID(entry.Name()) || len(bundle.Statements) == pqBundleEntries {
			continue
		}
		statement, signature, found, err := runtime.storedPQStatement(entry.Name())
		if err != nil {
			return nil, err
		}
		if found {
			bundle.Statements = append(bundle.Statements, pqBundleEntry{
				Statement: base64.StdEncoding.EncodeToString(statement),
				Signature: base64.StdEncoding.EncodeToString(signature),
			})
		}
	}
	payload, err := json.Marshal(bundle)
	if err == nil && len(payload) > pqBundleLimit {
		err = errors.New("post-quantum statement bundle exceeds 1 MiB")
	}
	return payload, err
}

// fetchPQBundle reads a peer bundle; an older peer without the action has none.
func fetchPQBundle(call func([]string, io.Reader) ([]byte, error)) ([]byte, error) {
	payload, err := call([]string{"_keys-exchange", "pq-statements"}, nil)
	if err != nil && strings.Contains(err.Error(), pqUnknownExchange) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read post-quantum statements: %w", err)
	}
	return payload, nil
}

// pullPQStatements imports an active peer's statements before its history is verified.
func (runtime *Runtime) pullPQStatements(ctx context.Context, peer domain.CredentialPeer) error {
	payload, err := fetchPQBundle(func(arguments []string, stdin io.Reader) ([]byte, error) {
		return runtime.callPeer(ctx, peer, arguments, stdin)
	})
	if err != nil {
		return err
	}
	_, err = runtime.importPQBundle(ctx, payload)
	return err
}

// recordRecipients returns the ciphertext recipients of a stored record.
func recordRecipients(path string) ([]string, error) {
	envelope, err := readRecord(path)
	if err != nil {
		return nil, err
	}
	var sops struct {
		Age []struct {
			Recipient string `json:"recipient"`
		} `json:"age"`
	}
	if err := json.Unmarshal(envelope.SOPS, &sops); err != nil {
		return nil, err
	}
	actual := make([]string, 0, len(sops.Age))
	for _, item := range sops.Age {
		actual = append(actual, item.Recipient)
	}
	return compactSorted(actual), nil
}

// refuseNonPQPeer refuses trust of an actor without a PQ recipient while
// a shared head is post-quantum: rekeying it would downgrade the record.
func (runtime *Runtime) refuseNonPQPeer(ctx context.Context, identity Identity, bundle []byte) error {
	keys := actorKeys{AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic}
	if credential.IsPQRecipient(identity.AgeRecipient) {
		return nil
	}
	if recipient, err := runtime.pqRecipient(identity.ActorID, keys); err != nil || recipient != "" {
		return err
	}
	entries, err := decodePQBundle(bundle)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		statement, payload, signature, unknown, err := parsePQEntry(entry)
		if !unknown && err == nil && statement.ActorID == identity.ActorID &&
			runtime.verifyPQEntry(ctx, statement, payload, signature, keys) == nil {
			return nil
		}
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return err
	}
	for _, credentialID := range credentialIDs(revisions) {
		for _, head := range credential.Heads(revisions, credentialID) {
			recipients, err := recordRecipients(runtime.recordPath(sharedLedger, credentialID, head.RevisionID))
			if err != nil {
				return err
			}
			if credential.IsPQRecordSet(recipients) {
				return fmt.Errorf("credential %s is post-quantum and actor %s has no post-quantum age recipient; update that host first",
					credentialID, identity.ActorID)
			}
		}
	}
	return nil
}

// pqConflicts lists actors with a quarantined conflicting statement.
func (runtime *Runtime) pqConflicts() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(runtime.quarantine, "pq"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var actors []string
	for _, entry := range entries {
		if entry.IsDir() && domain.SafeID(entry.Name()) {
			actors = append(actors, entry.Name())
		}
	}
	return actors, nil
}

// InspectPQIdentity compares this host's PQ identity with its own statement
// and returns every problem; R2 never creates either of them.
func (runtime *Runtime) InspectPQIdentity(ctx context.Context) ([]string, error) {
	identity, err := runtime.rawIdentity()
	if err != nil {
		return nil, err
	}
	payload, _, statementFound, statementErr := runtime.storedPQStatement(identity.ActorID)
	info, keyErr := os.Lstat(runtime.agePQIdentity)
	if keyErr != nil && !errors.Is(keyErr, fs.ErrNotExist) {
		return nil, domain.CollectRefusals(statementErr, keyErr)
	}
	if statementErr != nil || !statementFound {
		return nil, statementErr
	}
	if keyErr != nil {
		return []string{"own post-quantum statement exists without " + runtime.agePQIdentity + "; restore the key from a backup"}, nil
	}
	if !info.Mode().IsRegular() {
		return []string{runtime.agePQIdentity + " is not a regular file"}, nil
	}
	statement, err := credential.ParsePQStatement(payload)
	if err != nil {
		return []string{"own post-quantum statement is invalid: " + err.Error()}, nil
	}
	derived, err := runtime.run(ctx, runtime.ageKeygen, []string{"-y", runtime.agePQIdentity}, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("derive post-quantum recipient: %w", err)
	}
	if strings.TrimSpace(string(derived)) != statement.PQRecipient || statement.ActorID != identity.ActorID ||
		statement.AgeRecipient != identity.AgeRecipient || statement.SigningPublic != identity.SigningPublic {
		return []string{runtime.agePQIdentity + " does not match the own post-quantum statement"}, nil
	}
	return nil, nil
}
