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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

type ledgerScope string

const (
	sharedLedger ledgerScope = "shared"
	localLedger  ledgerScope = "local"
)

type revisionSpec struct {
	CredentialID    string
	Label           string
	Kind            string
	Zone            string
	Consumer        string
	State           string
	RecipientActors []string
	Exclusive       bool
	Syncable        bool
	AuthorityHost   string
	AssignedYard    string
	AssignmentEpoch int64
	Parents         []string
	// NewValue marks an operator-written value (add, rotate, rollback,
	// resolve, setup), which may start post-quantum encryption. ValueFrom
	// names the revisions whose value the successor carries (a rollback
	// target, a chosen revision, merged heads). Neither is stored.
	NewValue  bool
	ValueFrom []string
	// Readers are the hosts an approved plan showed; a write for any other
	// set is refused. Nil when the plan showed none. Not stored.
	Readers []string
}

type recordEnvelope struct {
	domain.CredentialMetadata
	Payload string          `json:"payload"`
	SOPS    json.RawMessage `json:"sops,omitempty"`
}

var recordKeys = map[string]struct{}{
	"schemaVersion": {}, "credentialId": {}, "revisionId": {}, "label": {}, "kind": {},
	"zone": {}, "scope": {}, "consumer": {}, "syncable": {}, "exclusive": {},
	"recipientActors": {}, "authorityHost": {}, "assignedYard": {}, "assignmentEpoch": {},
	"actorId": {}, "actorCounter": {}, "parents": {}, "timestamp": {}, "state": {},
	"payload": {}, "sops": {},
}

func (runtime *Runtime) repository(scope ledgerScope) string {
	if scope == localLedger {
		return runtime.local
	}
	return runtime.shared
}

func (runtime *Runtime) recordPath(scope ledgerScope, credentialID, revisionID string) string {
	return filepath.Join(runtime.repository(scope), "records", credentialID, revisionID+".json")
}

// records lists the revisions of scope that count: the shared ledger leaves
// out retired actors' revisions that no other actor built on.
func (runtime *Runtime) records(ctx context.Context, scope ledgerScope) ([]domain.CredentialMetadata, error) {
	result, err := runtime.storedRecords(ctx, scope)
	if err != nil || scope != sharedLedger {
		return result, err
	}
	return runtime.withoutUnmergedRetired(ctx, result)
}

// storedRecords lists the stored revisions of scope that count: those
// committed to the ledger, and the uncommitted ones a counted revision builds
// on, which an older release could leave and recoverCheckout commits. A
// revision an interrupted write left outside the ledger does not count.
func (runtime *Runtime) storedRecords(ctx context.Context, scope ledgerScope) ([]domain.CredentialMetadata, error) {
	stored, err := runtime.checkoutRecords(ctx, scope)
	if err != nil || len(stored) == 0 {
		return stored, err
	}
	committed, err := runtime.committedRevisions(ctx, scope)
	if err != nil {
		return nil, err
	}
	counted := countedRevisions(stored, committed)
	result := make([]domain.CredentialMetadata, 0, len(counted))
	for _, revision := range stored {
		if counted[revision.RevisionID] {
			result = append(result, revision)
		}
	}
	if err := credential.ValidateRevisions(result); err != nil {
		return nil, err
	}
	return result, nil
}

// checkoutRecords lists every revision in the checkout of scope, sorted. An
// unreadable file outside the ledger, which an interrupted write can leave,
// is skipped: it never counts.
func (runtime *Runtime) checkoutRecords(ctx context.Context, scope ledgerScope) ([]domain.CredentialMetadata, error) {
	recordsRoot := filepath.Join(runtime.repository(scope), "records")
	var committed map[string]bool
	result := make([]domain.CredentialMetadata, 0)
	err := filepath.WalkDir(recordsRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) && path == recordsRoot {
				return fs.SkipDir
			}
			return walkErr
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("credential record path is a symlink: %s", path)
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil
		}
		metadata, err := runtime.readRecordMetadata(path)
		if err != nil {
			if committed == nil {
				var commitErr error
				if committed, commitErr = runtime.committedRevisions(ctx, scope); commitErr != nil {
					return commitErr
				}
			}
			if !committed[strings.TrimSuffix(entry.Name(), ".json")] {
				return nil
			}
			return err
		}
		result = append(result, metadata)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	sort.Slice(result, func(left, right int) bool {
		if result[left].CredentialID != result[right].CredentialID {
			return result[left].CredentialID < result[right].CredentialID
		}
		return result[left].RevisionID < result[right].RevisionID
	})
	return result, nil
}

// committedRevisions lists the revision IDs committed to the ledger of scope.
func (runtime *Runtime) committedRevisions(ctx context.Context, scope ledgerScope) (map[string]bool, error) {
	head, err := runtime.gitRun(ctx, runtime.repository(scope), "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("read the %s credential ledger commit: %w", scope, err)
	}
	return runtime.ledgerTree(ctx, runtime.repository(scope), strings.TrimSpace(string(head)), false)
}

// countedRevisions marks the committed revisions of stored and, through
// their parents, the uncommitted revisions they build on.
func countedRevisions(stored []domain.CredentialMetadata, committed map[string]bool) map[string]bool {
	byID := make(map[string]domain.CredentialMetadata, len(stored))
	var pending []string
	for _, revision := range stored {
		byID[revision.RevisionID] = revision
		if committed[revision.RevisionID] {
			pending = append(pending, revision.RevisionID)
		}
	}
	counted := map[string]bool{}
	for len(pending) != 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if revision, found := byID[id]; found && !counted[id] {
			counted[id] = true
			pending = append(pending, revision.Parents...)
		}
	}
	return counted
}

func (runtime *Runtime) allRecords(ctx context.Context) (map[ledgerScope][]domain.CredentialMetadata, error) {
	result := make(map[ledgerScope][]domain.CredentialMetadata, 2)
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		records, err := runtime.records(ctx, scope)
		if err != nil {
			return nil, fmt.Errorf("read %s credential ledger: %w", scope, err)
		}
		result[scope] = records
	}
	return result, nil
}

func (runtime *Runtime) readRecordMetadata(path string) (domain.CredentialMetadata, error) {
	envelope, err := readRecord(path)
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	metadata := envelope.CredentialMetadata
	if err := credential.ValidateMetadata(metadata); err != nil {
		return domain.CredentialMetadata{}, fmt.Errorf("invalid credential record %s: %w", path, err)
	}
	if filepath.Base(filepath.Dir(path)) != metadata.CredentialID ||
		strings.TrimSuffix(filepath.Base(path), ".json") != metadata.RevisionID {
		return domain.CredentialMetadata{}, fmt.Errorf("credential record path does not match identity: %s", path)
	}
	return metadata, nil
}

func readRecord(path string) (recordEnvelope, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return recordEnvelope{}, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > maximumOutput {
		return recordEnvelope{}, errors.New("credential record is not a bounded regular file")
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return recordEnvelope{}, err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(payload, &keys); err != nil {
		return recordEnvelope{}, err
	}
	for key := range keys {
		if _, allowed := recordKeys[key]; !allowed {
			return recordEnvelope{}, fmt.Errorf("credential record contains unknown field %q", key)
		}
	}
	var envelope recordEnvelope
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&envelope); err != nil {
		return recordEnvelope{}, err
	}
	if len(envelope.SOPS) == 0 || bytes.Equal(envelope.SOPS, []byte("null")) ||
		envelope.State == "active" && envelope.Payload == "" {
		return recordEnvelope{}, errors.New("credential record is not encrypted")
	}
	return envelope, nil
}

func (runtime *Runtime) findScope(credentialID string) (ledgerScope, error) {
	if !validCredentialID(credentialID) {
		return "", fmt.Errorf("invalid credential ID %q", credentialID)
	}
	shared := directoryExists(filepath.Join(runtime.shared, "records", credentialID))
	local := directoryExists(filepath.Join(runtime.local, "records", credentialID))
	if shared && local {
		return "", fmt.Errorf("credential ID %q exists in both ledgers", credentialID)
	}
	if shared {
		return sharedLedger, nil
	}
	if local {
		return localLedger, nil
	}
	return "", fmt.Errorf("unknown credential %q", credentialID)
}

func (runtime *Runtime) publish(ctx context.Context, scope ledgerScope, spec revisionSpec, payload []byte) (domain.CredentialMetadata, error) {
	return runtime.writeRevision(ctx, scope, spec, payload, true)
}

func (runtime *Runtime) writeRevision(ctx context.Context, scope ledgerScope, spec revisionSpec, payload []byte, push bool) (domain.CredentialMetadata, error) {
	if _, _, err := runtime.consumerPath(spec.Consumer, spec.Zone); err != nil {
		return domain.CredentialMetadata{}, err
	}
	if spec.State == "active" {
		if err := runtime.validateConsumerPayload(spec.Consumer, payload); err != nil {
			return domain.CredentialMetadata{}, err
		}
	}
	identity, err := runtime.Identity()
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	if spec.RecipientActors, err = runtime.withoutRetired(spec.RecipientActors); err != nil {
		return domain.CredentialMetadata{}, err
	}
	if spec.Readers != nil && !slices.Equal(spec.Readers, spec.RecipientActors) {
		return domain.CredentialMetadata{}, fmt.Errorf("%w: the hosts that can read the value changed", domain.ErrPlanStale)
	}
	if spec.CredentialID == "" {
		random, err := randomHex(16)
		if err != nil {
			return domain.CredentialMetadata{}, err
		}
		spec.CredentialID = "cred-" + random
	}
	if err := runtime.recoverCheckout(ctx, scope); err != nil {
		return domain.CredentialMetadata{}, err
	}
	counter, err := runtime.nextCounter()
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	suffix, err := randomHex(4)
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	metadata := domain.CredentialMetadata{
		SchemaVersion: credentialSchema, CredentialID: spec.CredentialID,
		RevisionID: fmt.Sprintf("%s-%012d-%s", identity.ActorID, counter, suffix),
		Parents:    append([]string(nil), spec.Parents...), Label: spec.Label, Kind: spec.Kind,
		Zone: spec.Zone, Scope: "staging", Consumer: spec.Consumer, State: spec.State,
		RecipientActors: append([]string(nil), spec.RecipientActors...), Exclusive: spec.Exclusive,
		Syncable: spec.Syncable, AuthorityHost: spec.AuthorityHost, AssignedYard: spec.AssignedYard,
		AssignmentEpoch: spec.AssignmentEpoch, ActorID: identity.ActorID, ActorCounter: counter,
		Timestamp: runtime.now(),
	}
	if err := credential.ValidateMetadata(metadata); err != nil {
		return domain.CredentialMetadata{}, err
	}
	existing, err := runtime.records(ctx, scope)
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	if err := credential.ValidateRevisions(append(existing, metadata)); err != nil {
		return domain.CredentialMetadata{}, err
	}
	recipients, err := runtime.successorRecipients(ctx, scope, spec)
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	directory := filepath.Dir(runtime.recordPath(scope, metadata.CredentialID, metadata.RevisionID))
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return domain.CredentialMetadata{}, err
	}
	removeStalePlaintext()
	// The plaintext SOPS input lives in memory only, so a crash leaves none.
	fd, err := unix.MemfdCreate("subyard-credential", unix.MFD_CLOEXEC)
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	plain := os.NewFile(uintptr(fd), "subyard-credential")
	defer plain.Close()
	envelope := recordEnvelope{CredentialMetadata: metadata, Payload: base64.StdEncoding.EncodeToString(payload)}
	encoder := json.NewEncoder(plain)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(envelope); err != nil {
		return domain.CredentialMetadata{}, err
	}
	destination := runtime.recordPath(scope, metadata.CredentialID, metadata.RevisionID)
	_ = os.Remove(destination + ".tmp") // Clean up staging from older versions.
	pending, err := safefs.Create(destination, safefs.Options{Mode: 0o600})
	if err != nil {
		return domain.CredentialMetadata{}, err
	}
	defer pending.Abort()

	command := execCommandContext(ctx, runtime.sops,
		"encrypt", "--age", strings.Join(recipients, ","), "--encrypted-regex", "^(payload)$",
		"--input-type", "json", "--output-type", "json", "/dev/fd/3")
	command.ExtraFiles = []*os.File{plain}
	command.Dir = runtime.config.RepositoryRoot
	command.Env = runtime.config.Environment
	command.Stdout = pending.File()
	stderr := &childwork.BoundedOutput{Limit: maximumOutput}
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return domain.CredentialMetadata{}, errors.New(firstNonEmpty(strings.TrimSpace(stderr.String()), "SOPS could not encrypt credential revision"))
	}
	if err := pending.Commit(); err != nil {
		return domain.CredentialMetadata{}, err
	}
	if err := runtime.interruptWrite("record-written"); err != nil {
		return domain.CredentialMetadata{}, err
	}
	if err := runtime.signRecord(ctx, destination); err != nil {
		return domain.CredentialMetadata{}, err
	}
	if err := runtime.interruptWrite("signed"); err != nil {
		return domain.CredentialMetadata{}, err
	}
	if err := runtime.commitRecord(ctx, scope, metadata, push); err != nil {
		return domain.CredentialMetadata{}, err
	}
	if err := runtime.verifyRecord(ctx, runtime.repository(scope), destination); err != nil {
		return domain.CredentialMetadata{}, fmt.Errorf("verify published credential revision: %w", err)
	}
	actual, err := runtime.readRecordMetadata(destination)
	if err != nil || metadataDigest(actual) != metadataDigest(metadata) {
		return domain.CredentialMetadata{}, errors.New("published credential metadata differs from approved revision")
	}
	return metadata, nil
}

// stalePlaintextAge keeps removeStalePlaintext off the input of a write an
// older release may still be running.
const stalePlaintextAge = 10 * time.Minute

// removeStalePlaintext removes the plaintext SOPS inputs that writes of older
// releases left in the temporary directory when they crashed.
func removeStalePlaintext() {
	paths, _ := filepath.Glob(filepath.Join(os.TempDir(), ".subyard-credential-*"))
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < stalePlaintextAge {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Uid == uint32(os.Geteuid()) {
			_ = os.Remove(path)
		}
	}
}

// execCommandContext is a variable so record construction can stay explicit in tests without a shell.
var execCommandContext = func(ctx context.Context, program string, arguments ...string) *exec.Cmd {
	return exec.CommandContext(ctx, program, arguments...)
}

func (runtime *Runtime) commitRecord(ctx context.Context, scope ledgerScope, metadata domain.CredentialMetadata, push bool) error {
	repository := runtime.repository(scope)
	revision := filepath.Join("records", metadata.CredentialID, metadata.RevisionID+".json")
	signature := revision + ".sig"
	if _, err := runtime.gitRun(ctx, repository, "add", "--", revision, signature); err != nil {
		return err
	}
	if err := runtime.interruptWrite("staged"); err != nil {
		return err
	}
	message := fmt.Sprintf("Record %s revision %s", metadata.CredentialID, metadata.RevisionID)
	if _, err := runtime.gitSigned(ctx, repository, "commit", "-S", "-m", message, "--only", "--", revision, signature); err != nil {
		return err
	}
	if err := runtime.interruptWrite("committed"); err != nil {
		return err
	}
	if push && scope == sharedLedger {
		_, err := runtime.publishShared(ctx, false)
		return err
	}
	return nil
}

// interruptWrite calls the test-only interruption hook at step of a write.
func (runtime *Runtime) interruptWrite(step string) error {
	if runtime.writeFault == nil {
		return nil
	}
	return runtime.writeFault(step)
}

// recoverCheckout returns the checkout of scope to the ledger before a write
// changes it. It aborts an interrupted merge, commits the uncommitted
// revisions a counted one builds on, and removes every other revision an
// interrupted write left outside the ledger: the command that wrote it
// failed, and peers receive only the ledger. Callers hold the ledger lock, so
// no write of another process is in flight.
func (runtime *Runtime) recoverCheckout(ctx context.Context, scope ledgerScope) error {
	repository := runtime.repository(scope)
	if scope == sharedLedger {
		if err := runtime.abortFetchedMerge(ctx); err != nil {
			return fmt.Errorf("abort an interrupted credential ledger merge: %w", err)
		}
	}
	changes, err := runtime.gitRun(ctx, repository, "status", "--porcelain", "--untracked-files=all", "--", "records")
	if err != nil || len(bytes.TrimSpace(changes)) == 0 {
		return err
	}
	stored, err := runtime.checkoutRecords(ctx, scope)
	if err != nil {
		return err
	}
	committed, err := runtime.committedRevisions(ctx, scope)
	if err != nil {
		return err
	}
	counted := countedRevisions(stored, committed)
	identity, err := runtime.Identity()
	if err != nil {
		return err
	}
	for _, revision := range stored {
		if committed[revision.RevisionID] {
			continue
		}
		label := revision.CredentialID + " revision " + revision.RevisionID
		if !counted[revision.RevisionID] {
			fmt.Fprintf(runtime.config.Stderr, "  [warn] rolled back an interrupted credential write: %s\n", label)
			continue
		}
		// A successor in the ledger builds on it, so it is completed instead.
		path := runtime.recordPath(scope, revision.CredentialID, revision.RevisionID)
		if revision.ActorID != identity.ActorID {
			return fmt.Errorf("credential %s is not committed and was not written by this host; it cannot be completed", label)
		}
		if _, err := os.Stat(path + ".sig"); errors.Is(err, os.ErrNotExist) {
			if err := runtime.signRecord(ctx, path); err != nil {
				return err
			}
		}
		if err := runtime.verifyRecord(ctx, repository, path); err != nil {
			return fmt.Errorf("complete the interrupted credential write %s: %w", label, err)
		}
		if err := runtime.commitRecord(ctx, scope, revision, false); err != nil {
			return err
		}
		fmt.Fprintf(runtime.config.Stderr, "  [warn] completed an interrupted credential write that later revisions build on: %s\n", label)
	}
	if _, err := runtime.gitRun(ctx, repository, "reset", "-q", "--hard", "HEAD"); err != nil {
		return err
	}
	_, err = runtime.gitRun(ctx, repository, "clean", "-q", "-f", "-d", "--", "records")
	return err
}

func (runtime *Runtime) signRecord(ctx context.Context, path string) error {
	os.Remove(path + ".sig")
	if _, err := runtime.run(ctx, runtime.sshKeygen,
		[]string{"-Y", "sign", "-q", "-f", runtime.signingKey, "-n", "subyard-keys", path}, nil, nil); err != nil {
		return err
	}
	info, err := os.Stat(path + ".sig")
	if err != nil || info.Size() == 0 {
		return errors.New("could not sign credential revision")
	}
	return nil
}

func (runtime *Runtime) verifyRecord(ctx context.Context, root, path string) error {
	_, err := runtime.verifyRecordRecipients(ctx, root, path)
	return err
}

// verifyRecordRecipients verifies a record against the classic or complete
// post-quantum recipient set of its actors and returns its recipients.
func (runtime *Runtime) verifyRecordRecipients(ctx context.Context, root, path string) ([]string, error) {
	metadata, err := runtime.readRecordMetadata(path)
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || relative != filepath.Join("records", metadata.CredentialID, metadata.RevisionID+".json") {
		return nil, errors.New("credential record path is invalid")
	}
	classic, pq, pqComplete, err := runtime.recipientSets(metadata.RecipientActors, true)
	if err != nil {
		return nil, err
	}
	actual, err := recordRecipients(path)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(actual, classic) && (!pqComplete || !slices.Equal(actual, pq)) {
		return nil, errors.New("encrypted record recipients do not match signed metadata")
	}
	signature := path + ".sig"
	if info, err := os.Stat(signature); err != nil || info.Size() == 0 {
		return nil, errors.New("credential record signature is missing")
	}
	signer, found, err := runtime.resolveActor(metadata.ActorID, true)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("no signing key enrolled for actor %q", metadata.ActorID)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return actual, runtime.verifySignature(ctx, metadata.ActorID, signer, "subyard-keys", signature, file)
}

// successorRecipients picks the revision's recipient set. A value that comes
// from a post-quantum revision stays post-quantum: it is refused rather than
// re-encrypted classic, and refused while this host's own PQ identity is
// blocked unless it only keeps or drops recipients of its parents. A new value goes post-quantum once the ledger is ready for it.
func (runtime *Runtime) successorRecipients(ctx context.Context, scope ledgerScope, spec revisionSpec) ([]string, error) {
	// An updated classic host gets its PQ identity at its first new value,
	// before its own statement decides whether the recipient set is complete.
	if spec.NewValue {
		runtime.ensurePQIdentityBestEffort(ctx)
	}
	classic, pq, pqComplete, err := runtime.recipientSets(spec.RecipientActors, false)
	if err != nil {
		return nil, err
	}
	var parentRecipients []string
	class := func(revisions []string, parents bool) ([]bool, error) {
		result := make([]bool, 0, len(revisions))
		for _, revision := range revisions {
			recipients, err := recordRecipients(runtime.recordPath(scope, spec.CredentialID, revision))
			if err != nil {
				return nil, fmt.Errorf("read revision %s: %w", revision, err)
			}
			if parents {
				parentRecipients = append(parentRecipients, recipients...)
			}
			result = append(result, credential.IsPQRecordSet(recipients))
		}
		return result, nil
	}
	parentsPQ, err := class(spec.Parents, true)
	if err != nil {
		return nil, err
	}
	sourcesPQ, err := class(spec.ValueFrom, false)
	if err != nil {
		return nil, err
	}
	upgrade, conflicts := false, []string(nil)
	if spec.NewValue && pqComplete {
		if upgrade, conflicts, err = runtime.pqWriteReady(ctx, scope, spec.RecipientActors); err != nil {
			return nil, err
		}
	}
	usePQ, err := credential.SuccessorUsesPQ(parentsPQ, sourcesPQ, pqComplete, upgrade)
	if err != nil {
		return nil, err
	}
	if !usePQ {
		if len(conflicts) != 0 {
			fmt.Fprintf(runtime.config.Stderr, "  [warn] post-quantum statement conflict for %s: this value is written classic until it is resolved (yard keys status)\n",
				strings.Join(conflicts, ", "))
		}
		return classic, nil
	}
	// An unchanged value whose successor only keeps or drops recipients a
	// parent already had (untrust, reassignment) changes no key this host
	// holds, so a blocked own identity does not stop removing a peer.
	keepsRecipients := !spec.NewValue && !slices.ContainsFunc(pq, func(recipient string) bool {
		return !slices.Contains(parentRecipients, recipient)
	})
	if !upgrade && spec.State == "active" && !keepsRecipients {
		problems, err := runtime.InspectPQIdentity(ctx)
		if err != nil {
			return nil, err
		}
		if len(problems) != 0 {
			return nil, fmt.Errorf("this post-quantum value is not re-encrypted while this host's post-quantum identity is blocked: %s",
				strings.Join(problems, "; "))
		}
	}
	return pq, nil
}

func (runtime *Runtime) decrypt(ctx context.Context, scope ledgerScope, metadata domain.CredentialMetadata) ([]byte, error) {
	path := runtime.recordPath(scope, metadata.CredentialID, metadata.RevisionID)
	return runtime.decryptPath(ctx, runtime.repository(scope), path)
}

func (runtime *Runtime) decryptPath(ctx context.Context, root, path string) ([]byte, error) {
	recipients, err := runtime.verifyRecordRecipients(ctx, root, path)
	if err != nil {
		return nil, err
	}
	keyFile, err := runtime.decryptionIdentity(recipients)
	if err != nil {
		return nil, err
	}
	output, err := runtime.run(ctx, runtime.sops,
		[]string{"decrypt", "--input-type", "json", "--output-type", "json", path}, nil,
		map[string]string{"SOPS_AGE_KEY_FILE": keyFile})
	if err != nil {
		return nil, err
	}
	defer clear(output)
	var envelope struct {
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal(output, &envelope); err != nil {
		return nil, err
	}
	payload, err := base64.StdEncoding.DecodeString(envelope.Payload)
	if err != nil {
		return nil, err
	}
	if len(payload) > maximumPayload {
		clear(payload)
		return nil, errors.New("credential payload exceeds size limit")
	}
	return payload, nil
}

// decryptionIdentity selects age-pq.txt when the record names this host's
// stated post-quantum recipient, and the classic age.txt otherwise.
func (runtime *Runtime) decryptionIdentity(recipients []string) (string, error) {
	identity, err := runtime.Identity()
	if err != nil {
		return "", err
	}
	own, err := runtime.pqRecipient(identity.ActorID, actorKeys{AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic})
	if err != nil {
		return "", err
	}
	if own != "" && slices.Contains(recipients, own) {
		return runtime.agePQIdentity, nil
	}
	return runtime.ageIdentity, nil
}

func (runtime *Runtime) capturePayload(source string) ([]byte, error) {
	var reader io.Reader = runtime.config.Stdin
	if source != "" {
		real, err := runtime.validateImportPath(source)
		if err != nil {
			return nil, err
		}
		file, err := os.Open(real)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		reader = file
	} else if file, ok := runtime.config.Stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		fmt.Fprint(runtime.config.Stderr, "Secret value (input hidden): ")
		payload, err := term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(runtime.config.Stderr)
		if err != nil {
			return nil, err
		}
		if len(payload) == 0 {
			return nil, errors.New("secret value is empty")
		}
		return payload, nil
	}
	payload, err := io.ReadAll(io.LimitReader(reader, maximumPayload+1))
	if err != nil {
		clear(payload)
		return nil, err
	}
	if len(payload) == 0 {
		return nil, errors.New("secret stdin was empty")
	}
	if len(payload) > maximumPayload {
		clear(payload)
		return nil, errors.New("credential payload exceeds size limit")
	}
	return payload, nil
}

func (runtime *Runtime) rejectProductionPayload(payload []byte) error {
	denylist := runtime.env["SUBYARD_KEYS_PROD_FINGERPRINTS"]
	if denylist == "" {
		denylist = filepath.Join(filepath.Dir(runtime.config.ConsumerRoot),
			"overrides", "host", "prod-fingerprints")
	}
	denied, err := readFingerprints(denylist)
	if err != nil {
		return err
	}
	if len(denied) == 0 {
		return nil
	}
	if fingerprintDenied(payload, denied) {
		return errors.New("credential payload matches a recorded production fingerprint; refusing import")
	}
	for _, line := range strings.Split(string(payload), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		_, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"' ||
			value[0] == '\'' && value[len(value)-1] == '\'') {
			value = value[1 : len(value)-1]
		}
		if fingerprintDenied([]byte(value), denied) {
			return errors.New("credential payload contains a value matching a recorded production fingerprint; refusing import")
		}
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if decoder.Decode(&value) == nil {
		if containsDeniedJSON(value, denied) {
			return errors.New("credential payload contains a value matching a recorded production fingerprint; refusing import")
		}
	}
	return nil
}

func (runtime *Runtime) validateImportPath(path string) (string, error) {
	return runtime.validateImportSource(path, true)
}

func (runtime *Runtime) validateImportSource(path string, protected bool) (string, error) {
	if protected {
		// Narrow the caller's own single-link source before the checks below.
		_ = safefs.RepairPath(path, 0o077)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("credential source is not a regular file: %s", path)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("credential import refuses non-regular files and symlinks: %s", path)
	}
	if protected && info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("credential source must not be accessible by group or others: %s", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return "", fmt.Errorf("credential source must be owned by the current user: %s", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	realInfo, err := os.Lstat(real)
	if err != nil || !realInfo.Mode().IsRegular() || realInfo.Mode()&os.ModeSymlink != 0 ||
		!os.SameFile(info, realInfo) {
		return "", fmt.Errorf("credential source changed during metadata validation: %s", path)
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return "", err
	}
	clean := filepath.ToSlash(real)
	if strings.Contains(clean, "/.codex/") || strings.Contains(clean, "/.claude/") ||
		strings.Contains(clean, "/.pi/") || strings.Contains(clean, "/.config/opencode/") ||
		strings.HasSuffix(clean, "/auth.json") || strings.HasSuffix(clean, "/credentials/oauth.json") ||
		runtime.importExcluded(clean) {
		return "", fmt.Errorf("mutable coding-agent/OAuth stores cannot be imported into the credential ledger: %s", path)
	}
	return real, nil
}

// A shipped profile excludes a path when all literal fragments in any one
// conjunction occur in its canonical path, regardless of their order.
func (runtime *Runtime) importExcluded(path string) bool {
	for _, fragments := range runtime.importExclusions {
		matches := true
		for _, fragment := range fragments {
			matches = matches && strings.Contains(path, fragment)
		}
		if matches {
			return true
		}
	}
	return false
}

func readFingerprints(path string) (map[string]struct{}, error) {
	payload, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := make(map[string]struct{})
	for _, line := range strings.Split(string(payload), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields[0]) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(fields[0]); err == nil {
			result[strings.ToLower(fields[0])] = struct{}{}
		}
	}
	return result, nil
}

func fingerprintDenied(payload []byte, denied map[string]struct{}) bool {
	digest := sha256.Sum256(payload)
	_, found := denied[hex.EncodeToString(digest[:])]
	return found
}

func containsDeniedJSON(value any, denied map[string]struct{}) bool {
	switch typed := value.(type) {
	case string:
		return fingerprintDenied([]byte(typed), denied)
	case []any:
		for _, item := range typed {
			if containsDeniedJSON(item, denied) {
				return true
			}
		}
	case map[string]any:
		for _, item := range typed {
			if containsDeniedJSON(item, denied) {
				return true
			}
		}
	}
	return false
}

func validCredentialID(value string) bool {
	if len(value) != len("cred-")+32 || !strings.HasPrefix(value, "cred-") {
		return false
	}
	_, err := hex.DecodeString(value[len("cred-"):])
	return err == nil && strings.ToLower(value) == value
}

func directoryExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func compactSorted(values []string) []string {
	slices.Sort(values)
	return slices.Compact(values)
}
