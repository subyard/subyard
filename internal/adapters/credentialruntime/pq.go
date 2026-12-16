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
	"slices"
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
	retiredAt                   string // Retired only: ledger commit at retirement.
}

// retiredActor keeps the public keys of an untrusted actor to verify its
// history and retiredAt, the shared ledger commit at its retirement: its
// revisions in that tree count. retiredFileLimit bounds retired/<actor>.json.
// Schema 1 listed revision digests instead and is not read.
const (
	retiredSchema    = 2
	retiredFileLimit = 64 << 10
)

type retiredCacheEntry struct {
	info fs.FileInfo
	keys actorKeys
}

type retiredActor struct {
	SchemaVersion int    `json:"schemaVersion"`
	ActorID       string `json:"actorId"`
	AgeRecipient  string `json:"ageRecipient"`
	SigningPublic string `json:"signingPublic"`
	RetiredAt     string `json:"retiredAt"`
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

// preserveRetiredActor keeps the peer's public keys and the current shared
// ledger commit before its live trust is removed.
func (runtime *Runtime) preserveRetiredActor(ctx context.Context, peer domain.CredentialPeer) error {
	head, err := runtime.gitRun(ctx, runtime.shared, "rev-parse", "--verify", "main^{commit}")
	if err != nil {
		return err
	}
	return runtime.writeRetired(retiredActor{SchemaVersion: retiredSchema, ActorID: peer.ActorID,
		AgeRecipient: peer.AgeRecipient, SigningPublic: peer.SigningPublic, RetiredAt: strings.TrimSpace(string(head))})
}

// validRetired checks a retired entry's fields, not its actor ID derivation.
func validRetired(entry retiredActor) bool {
	return entry.SchemaVersion == retiredSchema && (len(entry.RetiredAt) == 40 || len(entry.RetiredAt) == 64) &&
		strings.Trim(entry.RetiredAt, "0123456789abcdef") == "" &&
		validateIdentity(Identity{SchemaVersion: credentialSchema, ActorID: entry.ActorID, IdentityScope: "host",
			AgeRecipient: entry.AgeRecipient, SigningPublic: entry.SigningPublic}) == nil
}

func (runtime *Runtime) writeRetired(retired retiredActor) error {
	payload, err := json.Marshal(retired)
	if err != nil {
		return err
	}
	runtime.retiredMutex.Lock()
	defer runtime.retiredMutex.Unlock()
	delete(runtime.retiredCache, retired.ActorID)
	return atomicWrite(runtime.retiredPath(retired.ActorID), payload, 0o600)
}

func (runtime *Runtime) retiredPath(actor string) string {
	return filepath.Join(runtime.config.Root, "retired", actor+".json")
}

// resolveActor looks an actor up as this host, then enrolled peers, then
// retired actors when history is set.
func (runtime *Runtime) resolveActor(actor string, history bool) (actorKeys, bool, error) {
	identity, err := runtime.Identity()
	if err != nil {
		return actorKeys{}, false, err
	}
	if actor == identity.ActorID {
		return actorKeys{AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic, live: true}, true, nil
	}
	peer, found, err := runtime.peerByActor(actor)
	if err != nil || found {
		return actorKeys{AgeRecipient: peer.AgeRecipient, SigningPublic: peer.SigningPublic, live: true}, found, err
	}
	if !history || !domain.SafeID(actor) {
		return actorKeys{}, false, nil
	}
	return runtime.retiredKeys(actor)
}

// retiredKeys reads retired/<actor>.json once per file version: a history
// verification pass resolves it for every record the actor signed.
func (runtime *Runtime) retiredKeys(actor string) (actorKeys, bool, error) {
	path := runtime.retiredPath(actor)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return actorKeys{}, false, nil
	}
	if err != nil {
		return actorKeys{}, false, fmt.Errorf("read retired actor %q: %w", actor, err)
	}
	runtime.retiredMutex.Lock()
	defer runtime.retiredMutex.Unlock()
	if cached, found := runtime.retiredCache[actor]; found && os.SameFile(cached.info, info) &&
		cached.info.ModTime().Equal(info.ModTime()) && cached.info.Size() == info.Size() {
		return cached.keys, true, nil
	}
	var retired retiredActor
	if err := readProtectedJSONLimit(path, &retired, retiredFileLimit); err != nil {
		return actorKeys{}, false, fmt.Errorf("read retired actor %q: %w", actor, err)
	}
	if retired.ActorID != actor || !validRetired(retired) {
		return actorKeys{}, false, fmt.Errorf("retired actor %q is invalid", actor)
	}
	keys := actorKeys{retired.AgeRecipient, retired.SigningPublic, false, retired.RetiredAt}
	if runtime.retiredCache == nil {
		runtime.retiredCache = map[string]retiredCacheEntry{}
	}
	runtime.retiredCache[actor] = retiredCacheEntry{info: info, keys: keys}
	return keys, true, nil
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
			evidence := runtime.pqEvidencePath(statement.ActorID)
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
	runtime.clearPQConflicts()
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
			fmt.Fprintf(runtime.config.Stderr, "  [warn] post-quantum statement for %q not served: %v\n", entry.Name(), err)
			continue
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
	if err := runtime.peerUnchanged(peer); err != nil {
		return err
	}
	payload, err := fetchPQBundle(func(arguments []string, stdin io.Reader) ([]byte, error) {
		return runtime.callPeer(ctx, peer, arguments, stdin)
	})
	if err != nil {
		return err
	}
	return runtime.inPeerLedger(ctx, peer, func() error {
		_, err := runtime.importPQBundle(ctx, payload)
		return err
	})
}

// pushPQStatements serves this host's statements to the peer before it pushes
// history, so a passive peer can verify post-quantum records it receives. A
// peer without the action predates statements and verifies classic records only.
func (runtime *Runtime) pushPQStatements(ctx context.Context, peer domain.CredentialPeer) (busy bool, err error) {
	payload, err := runtime.pqBundlePayload()
	if err != nil {
		return false, err
	}
	_, err = runtime.callPeer(ctx, peer, []string{"_keys-exchange", "pq-statements-import"}, bytes.NewReader(payload))
	if peerBusy(err) {
		fmt.Fprintf(runtime.config.Stderr, "  [warn] peer %q is busy; post-quantum statements are sent on a later sync\n", peer.Name)
		return true, nil
	}
	if err != nil && !strings.Contains(err.Error(), `unknown keys exchange action "pq-statements-import"`) {
		return false, fmt.Errorf("send post-quantum statements: %w", err)
	}
	return false, nil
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

// offeredPQ reports whether a trust candidate can receive post-quantum
// records: a PQ-only identity, a stored statement, or a verified statement
// for it in the bundle it offered.
func (runtime *Runtime) offeredPQ(ctx context.Context, identity Identity, bundle []byte) (bool, error) {
	keys := actorKeys{AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic}
	if capable, err := runtime.pqCapable(identity.ActorID, keys); err != nil || capable {
		return capable, err
	}
	entries, err := decodePQBundle(bundle)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		statement, payload, signature, unknown, err := parsePQEntry(entry)
		if !unknown && err == nil && statement.ActorID == identity.ActorID &&
			runtime.verifyPQEntry(ctx, statement, payload, signature, keys) == nil {
			return true, nil
		}
	}
	return false, nil
}

// refuseNonPQPeer refuses trust of an actor without a PQ recipient while
// a shared head is post-quantum: rekeying it would downgrade the record.
func (runtime *Runtime) refuseNonPQPeer(ctx context.Context, identity Identity, bundle []byte) error {
	if capable, err := runtime.offeredPQ(ctx, identity, bundle); err != nil || capable {
		return err
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return err
	}
	var pq []string
	for _, credentialID := range credentialIDs(revisions) {
		for _, head := range credential.Heads(revisions, credentialID) {
			recipients, err := recordRecipients(runtime.recordPath(sharedLedger, credentialID, head.RevisionID))
			if err != nil {
				return err
			}
			if credential.IsPQRecordSet(recipients) {
				pq = append(pq, credentialID)
				break
			}
		}
	}
	if len(pq) != 0 {
		return fmt.Errorf("credential(s) %s are post-quantum and actor %s has no post-quantum age recipient; update that host if needed, then run yard keys sync or yard init there",
			strings.Join(pq, ", "), identity.ActorID)
	}
	return nil
}

// pqConflicts lists actors whose quarantined statement still differs from
// the stored one. Evidence is stale once the stored statement is removed or
// equals it; clearPQConflicts removes stale evidence.
func (runtime *Runtime) pqConflicts() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(runtime.quarantine, "pq"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var actors []string
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || !domain.SafeID(entry.Name()) {
			continue
		}
		stale, err := runtime.pqEvidenceStale(entry.Name())
		if err != nil {
			failures = append(failures, err)
		} else if !stale {
			actors = append(actors, entry.Name())
		}
	}
	return actors, domain.CollectRefusals(failures...)
}

func (runtime *Runtime) pqEvidencePath(actor string) string {
	return filepath.Join(runtime.quarantine, "pq", actor, pqStatementName)
}

func (runtime *Runtime) pqEvidenceStale(actor string) (bool, error) {
	stored, _, found, err := runtime.storedPQStatement(actor)
	if err != nil || !found {
		return !found && err == nil, err
	}
	evidence, err := safefs.ReadRegular(runtime.pqEvidencePath(actor), safefs.ReadOptions{MaxBytes: pqStatementLimit, DenyPerm: 0o077})
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return err == nil && bytes.Equal(stored, evidence), err
}

// clearPQConflicts removes stale evidence files by their known names; the
// caller holds the ledger lock. It only warns, so import and sync never fail.
func (runtime *Runtime) clearPQConflicts() {
	entries, err := os.ReadDir(filepath.Join(runtime.quarantine, "pq"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !domain.SafeID(entry.Name()) {
			continue
		}
		if stale, err := runtime.pqEvidenceStale(entry.Name()); err != nil || !stale {
			continue
		}
		evidence := runtime.pqEvidencePath(entry.Name())
		for _, path := range []string{evidence, evidence + ".sig", filepath.Dir(evidence)} {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintf(runtime.config.Stderr, "  [warn] could not clear resolved post-quantum conflict evidence: %v\n", err)
				break
			}
		}
	}
}

// InspectPQIdentity compares this host's PQ identity with its own statement
// and returns every independent problem; R2 never creates either of them.
func (runtime *Runtime) InspectPQIdentity(ctx context.Context) ([]string, error) {
	identity, err := runtime.rawIdentity()
	if err != nil {
		return nil, err
	}
	payload, _, statementFound, statementErr := runtime.storedPQStatement(identity.ActorID)
	info, keyErr := os.Lstat(runtime.agePQIdentity)
	keyMissing := errors.Is(keyErr, fs.ErrNotExist)
	if keyMissing {
		keyErr = nil
	}
	failures := []error{statementErr, keyErr}
	var problems []string
	if !statementFound {
		return nil, domain.CollectRefusals(failures...)
	}
	statement, parseErr := credential.ParsePQStatement(payload)
	if parseErr != nil {
		problems = append(problems, "own post-quantum statement is invalid: "+parseErr.Error())
	} else if statement.ActorID != identity.ActorID || statement.AgeRecipient != identity.AgeRecipient ||
		statement.SigningPublic != identity.SigningPublic {
		problems = append(problems, "own post-quantum statement does not match identity.json")
	}
	conflicts, conflictErr := runtime.pqConflicts()
	failures = append(failures, conflictErr)
	if slices.Contains(conflicts, identity.ActorID) {
		problems = append(problems, "a peer holds a different post-quantum statement for this host (evidence in "+
			filepath.Dir(runtime.pqEvidencePath(identity.ActorID))+"); restore "+runtime.agePQIdentity+
			" and pq/"+identity.ActorID+"/ from a backup, or enroll this host again with a new identity")
	}
	switch {
	case keyMissing:
		problems = append(problems, "own post-quantum statement exists without "+runtime.agePQIdentity+"; restore the key from a backup")
	case keyErr != nil:
	case !info.Mode().IsRegular():
		problems = append(problems, runtime.agePQIdentity+" is not a regular file")
	case parseErr == nil:
		derived, err := runtime.run(ctx, runtime.ageKeygen, []string{"-y", runtime.agePQIdentity}, nil, nil)
		if err != nil {
			failures = append(failures, fmt.Errorf("derive post-quantum recipient: %w", err))
		} else if strings.TrimSpace(string(derived)) != statement.PQRecipient {
			problems = append(problems, runtime.agePQIdentity+" does not match the own post-quantum statement")
		}
	}
	return problems, domain.CollectRefusals(failures...)
}

// trustImportPQ is the stdin of trust-import-pq: the initiator's identity and
// its statement bundle, so the receiver can verify the initiator's own
// statement before it refuses or rekeys post-quantum heads.
type trustImportPQ struct {
	Identity   Identity        `json:"identity"`
	Statements json.RawMessage `json:"statements"`
}

func decodeTrustImport(action string, payload []byte) (Identity, []byte, error) {
	if action == "trust-import" {
		identity, err := decodeIdentity(payload)
		return identity, nil, err
	}
	var message trustImportPQ
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&message); err != nil {
		return Identity{}, nil, fmt.Errorf("trust message is malformed: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Identity{}, nil, errors.New("trust message has trailing data")
	}
	if err := validateIdentity(message.Identity); err != nil {
		return Identity{}, nil, err
	}
	if _, err := decodePQBundle(message.Statements); err != nil {
		return Identity{}, nil, err
	}
	return message.Identity, message.Statements, nil
}

// sendReciprocalTrust sends this host's identity and statements; a receiver
// without trust-import-pq gets the identity alone.
func (runtime *Runtime) sendReciprocalTrust(ctx context.Context, target Target, local Identity) error {
	statements, err := runtime.pqBundlePayload()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(trustImportPQ{Identity: local, Statements: statements})
	if err != nil {
		return err
	}
	_, err = runtime.callTarget(ctx, target, []string{"_keys-exchange", "trust-import-pq", runtime.config.Context}, bytes.NewReader(payload))
	if err == nil || !strings.Contains(err.Error(), `unknown keys exchange action "trust-import-pq"`) {
		return err
	}
	payload, err = json.Marshal(local)
	if err != nil {
		return err
	}
	_, err = runtime.callTarget(ctx, target, []string{"_keys-exchange", "trust-import", runtime.config.Context}, bytes.NewReader(payload))
	return err
}
