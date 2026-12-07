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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

type pqHost struct {
	identity Identity
	key      string
	pq       string
}

// pqLedgerFixture initializes a real signed ledger whose fake age-keygen
// derives recipients from "FAKE:" identity files.
func pqLedgerFixture(t *testing.T) (*Runtime, pqHost) {
	t.Helper()
	runtime := setupLedgerFixture(t)
	writeCredentialFile(t, runtime.ageKeygen, "#!/bin/sh\ncase \"$1\" in\n-o) printf 'FAKE:age1fixture\\n' > \"$2\" ;;\n-y) sed -n 's/^FAKE://p' \"$2\" ;;\n*) exit 2 ;;\nesac\n", 0o700)
	if err := runtime.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	identity, err := runtime.Identity()
	if err != nil {
		t.Fatal(err)
	}
	return runtime, pqHost{identity: identity, key: runtime.signingKey, pq: testkit.SyntheticPQRecipient(identity.ActorID)}
}

// pqPeer creates a signing identity and, when enrolled, trusts it as a peer.
func pqPeer(t *testing.T, runtime *Runtime, actor string, enroll bool) pqHost {
	t.Helper()
	key := filepath.Join(testkit.TempDir(t), "signing")
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", actor, "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, output)
	}
	public, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	host := pqHost{
		identity: Identity{SchemaVersion: 1, ActorID: actor, IdentityScope: "host", AgeRecipient: "age1" + strings.ReplaceAll(actor, "-", ""),
			SigningPublic: strings.TrimSpace(string(public))},
		key: key, pq: testkit.SyntheticPQRecipient(actor),
	}
	if enroll {
		if _, err := runtime.storePeer(strings.TrimPrefix(actor, "host-"), host.identity, "local", "", "", true); err != nil {
			t.Fatal(err)
		}
	}
	return host
}

func pqSign(t *testing.T, key, namespace, path string) {
	t.Helper()
	if output, err := exec.Command("ssh-keygen", "-Y", "sign", "-q", "-f", key, "-n", namespace, path).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen sign: %v %s", err, output)
	}
}

// pqEntry is a bundle entry for host's statement of pq, signed with signer.
func pqEntry(t *testing.T, host pqHost, pq, signer string) pqBundleEntry {
	t.Helper()
	payload, err := credential.CanonicalPQStatement(credential.PQStatement{
		SchemaVersion: 1, Kind: credential.PQStatementKind, ActorID: host.identity.ActorID,
		AgeRecipient: host.identity.AgeRecipient, SigningPublic: host.identity.SigningPublic, PQRecipient: pq,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(testkit.TempDir(t), "statement.json")
	testkit.WriteFile(t, path, payload, 0o600)
	pqSign(t, signer, credential.PQStatementNamespace, path)
	signature, err := os.ReadFile(path + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	return pqBundleEntry{Statement: base64.StdEncoding.EncodeToString(payload), Signature: base64.StdEncoding.EncodeToString(signature)}
}

func pqBundleBytes(t *testing.T, entries ...pqBundleEntry) []byte {
	t.Helper()
	payload, err := json.Marshal(pqBundle{SchemaVersion: 1, Statements: entries})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func importPQ(t *testing.T, runtime *Runtime, payload []byte) pqImportSummary {
	t.Helper()
	summary, err := runtime.importPQBundle(context.Background(), payload)
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func TestPQStatementImportIsSetOnceAndSkipsInvalidEntries(t *testing.T) {
	runtime, self := pqLedgerFixture(t)
	peer := pqPeer(t, runtime, "host-peer", true)
	stranger := pqPeer(t, runtime, "host-zzz", false)
	future := pqBundleEntry{Statement: base64.StdEncoding.EncodeToString([]byte(`{"schemaVersion":2,"kind":"age-pq-recipient","extra":true}` + strings.Repeat(" ", 9000))), Signature: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("s"), 5000))}
	bundle := pqBundleBytes(t, pqEntry(t, self, self.pq, self.key), future, pqEntry(t, peer, peer.pq, peer.key),
		pqEntry(t, stranger, stranger.pq, stranger.key))

	if summary := importPQ(t, runtime, bundle); summary != (pqImportSummary{Imported: 2, Skipped: 1, Unknown: 1}) {
		t.Fatalf("first import = %#v", summary)
	}
	if summary := importPQ(t, runtime, bundle); summary != (pqImportSummary{Unchanged: 2, Skipped: 1, Unknown: 1}) {
		t.Fatalf("repeat import = %#v", summary)
	}
	for _, actor := range []string{self.identity.ActorID, peer.identity.ActorID} {
		for _, suffix := range []string{"", ".sig"} {
			if info, err := os.Lstat(runtime.pqStatementPath(actor) + suffix); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("%s%s: %v %v", actor, suffix, info, err)
			}
		}
	}
	if _, err := os.Lstat(runtime.pqStatementPath(stranger.identity.ActorID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown actor statement stored: %v", err)
	}

	// A forged signature and a statement for another identity are skipped.
	other := pqPeer(t, runtime, "host-other", true)
	mismatched := other
	mismatched.identity.AgeRecipient = "age1different"
	if summary := importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, other, other.pq, self.key))); summary.Skipped != 1 || summary.Imported != 0 {
		t.Fatalf("forged signature = %#v", summary)
	}
	if summary := importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, mismatched, other.pq, other.key))); summary.Skipped != 1 {
		t.Fatalf("mismatched identity = %#v", summary)
	}
	if summary := importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, peer.pq, peer.key), pqEntry(t, other, other.pq, other.key))); summary != (pqImportSummary{Unchanged: 1, Skipped: 1}) {
		t.Fatalf("unsorted bundle = %#v", summary)
	}

	// A different, validly signed statement never replaces the stored one.
	stored, _, _, _ := runtime.storedPQStatement(peer.identity.ActorID)
	for _, seed := range []string{"conflict-1", "conflict-2"} {
		if summary := importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, testkit.SyntheticPQRecipient(seed), peer.key))); summary.Conflicts != 1 {
			t.Fatalf("conflict = %#v", summary)
		}
	}
	if current, _, _, _ := runtime.storedPQStatement(peer.identity.ActorID); !bytes.Equal(current, stored) {
		t.Fatal("conflicting statement replaced the stored one")
	}
	evidence, err := os.ReadFile(filepath.Join(runtime.quarantine, "pq", peer.identity.ActorID, "statement.json"))
	if err != nil || !bytes.Contains(evidence, []byte(testkit.SyntheticPQRecipient("conflict-1"))) {
		t.Fatalf("first conflict evidence = %v", err)
	}
	if conflicts, err := runtime.pqConflicts(); err != nil || !slices.Equal(conflicts, []string{peer.identity.ActorID}) {
		t.Fatalf("conflicts = %v %v", conflicts, err)
	}
	if err := runtime.status(context.Background()); err != nil ||
		!strings.Contains(runtime.config.Stdout.(*strings.Builder).String(), "pq-conflict actor=host-peer") {
		t.Fatalf("status did not show the conflict: %v", err)
	}

	served, err := runtime.pqBundlePayload()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := decodePQBundle(served)
	if err != nil || len(entries) != 2 {
		t.Fatalf("served bundle = %d %v", len(entries), err)
	}
	if first, _, _, _, err := parsePQEntry(entries[0]); err != nil || first.ActorID != self.identity.ActorID {
		t.Fatalf("served order = %#v %v", first, err)
	}

	// The losing host removes its statement; the next import stores the winner and clears the evidence.
	for _, suffix := range []string{".sig", ""} {
		if err := os.Remove(runtime.pqStatementPath(peer.identity.ActorID) + suffix); err != nil {
			t.Fatal(err)
		}
	}
	if conflicts, err := runtime.pqConflicts(); err != nil || len(conflicts) != 0 {
		t.Fatalf("stale evidence reported as a conflict: %v %v", conflicts, err)
	}
	notes := filepath.Join(runtime.quarantine, "pq", peer.identity.ActorID, "operator-notes")
	writeCredentialFile(t, notes, "kept\n", 0o600)
	if summary := importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, testkit.SyntheticPQRecipient("conflict-1"), peer.key))); summary.Imported != 1 {
		t.Fatalf("winning statement = %#v", summary)
	}
	if _, err := os.Lstat(runtime.pqEvidencePath(peer.identity.ActorID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolved conflict evidence kept: %v", err)
	}
	if _, err := os.Lstat(notes); err != nil {
		t.Fatalf("unknown file in the evidence directory was removed: %v", err)
	}
	if conflicts, err := runtime.pqConflicts(); err != nil || len(conflicts) != 0 {
		t.Fatalf("cleared evidence reported: %v %v", conflicts, err)
	}

	// One unreadable statement is skipped, not fatal for every peer's sync.
	if err := os.Chmod(runtime.pqStatementPath(self.identity.ActorID), 0o644); err != nil {
		t.Fatal(err)
	}
	served, err = runtime.pqBundlePayload()
	if entries, decodeErr := decodePQBundle(served); err != nil || decodeErr != nil || len(entries) != 1 {
		t.Fatalf("bundle with an unreadable statement = %d %v %v", len(entries), err, decodeErr)
	}
}

func TestPQBundleEnvelopeViolationsAreFatal(t *testing.T) {
	entry := pqBundleEntry{Statement: "e30K", Signature: "e30K"}
	for name, payload := range map[string][]byte{
		"unknown field": []byte(`{"schemaVersion":1,"statements":[],"next":true}`),
		"version":       []byte(`{"schemaVersion":2,"statements":[]}`),
		"shape":         []byte(`{"schemaVersion":1,"statements":{}}`),
		"trailing":      []byte(`{"schemaVersion":1,"statements":[]} {}`),
		"count":         pqBundleBytes(t, slices.Repeat([]pqBundleEntry{entry}, pqBundleEntries+1)...),
		"size":          bytes.Repeat([]byte(" "), pqBundleLimit+1),
	} {
		if _, err := decodePQBundle(payload); err == nil {
			t.Fatalf("%s envelope accepted", name)
		}
	}
	if entries, err := decodePQBundle(nil); err != nil || entries != nil {
		t.Fatalf("empty bundle = %v %v", entries, err)
	}
}

// writePQRecord writes a signed record encrypted (by the fake SOPS format) to recipients.
func writePQRecord(t *testing.T, runtime *Runtime, metadata domain.CredentialMetadata, recipients []string, signer string) string {
	t.Helper()
	return writePQRecordAt(t, runtime.recordPath(sharedLedger, metadata.CredentialID, metadata.RevisionID), metadata, recipients, signer)
}

func writePQRecordAt(t *testing.T, path string, metadata domain.CredentialMetadata, recipients []string, signer string) string {
	t.Helper()
	return writePQValueAt(t, path, metadata, recipients, signer, []byte("value"))
}

func writePQValueAt(t *testing.T, path string, metadata domain.CredentialMetadata, recipients []string, signer string, value []byte) string {
	t.Helper()
	age := make([]map[string]string, 0, len(recipients))
	for _, recipient := range recipients {
		age = append(age, map[string]string{"recipient": recipient, "enc": "fixture"})
	}
	sops, _ := json.Marshal(map[string]any{"age": age, "mac": "fixture"})
	inner := base64.StdEncoding.EncodeToString(value)
	payload, err := json.Marshal(recordEnvelope{CredentialMetadata: metadata,
		Payload: "ENC[" + base64.StdEncoding.EncodeToString([]byte(inner)) + "]", SOPS: sops})
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, path, string(payload), 0o600)
	pqSign(t, signer, "subyard-keys", path)
	return path
}

func pqRevision(actor string, counter int64, recipients []string, parents ...string) domain.CredentialMetadata {
	metadata := credentialMetadata(fmt.Sprintf("%s-%012d-0000000%d", actor, counter, counter%10), actor, counter)
	metadata.RecipientActors, metadata.Parents = recipients, parents
	metadata.Timestamp = time.Unix(200, 0).UTC()
	return metadata
}

func TestUntrustPreservesSharedHistory(t *testing.T) {
	ctx := context.Background()
	for _, action := range []string{"untrust", "untrust-import"} {
		t.Run(action, func(t *testing.T) {
			runtime, self := pqLedgerFixture(t)
			runtime.config.Dispatcher = "/bin/true"
			removed := pqPeer(t, runtime, "host-removed", true)
			remaining := pqPeer(t, runtime, "host-remaining", true)
			peer, err := runtime.peer("remaining")
			if err != nil {
				t.Fatal(err)
			}
			actors := []string{self.identity.ActorID, removed.identity.ActorID, remaining.identity.ActorID}
			root, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "fixture", Kind: "token", Zone: "qa",
				Consumer: "fixture-env", State: "active", RecipientActors: actors, Syncable: true}, []byte("value"))
			if err != nil {
				t.Fatal(err)
			}
			for _, host := range []pqHost{self, removed, remaining} {
				if summary := importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, host, host.pq, host.key))); summary.Imported != 1 {
					t.Fatalf("import PQ statement for %s: %+v", host.identity.ActorID, summary)
				}
			}
			old := pqRevision(removed.identity.ActorID, 1, actors, root.RevisionID)
			old.CredentialID = root.CredentialID
			writePQRecord(t, runtime, old, compactSorted([]string{self.pq, removed.pq, remaining.pq}), removed.key)
			if err := runtime.commitRecord(ctx, sharedLedger, old); err != nil {
				t.Fatal(err)
			}
			head, err := runtime.gitRun(ctx, runtime.shared, "rev-parse", "main")
			if err != nil {
				t.Fatal(err)
			}
			ref := strings.TrimSpace(string(head))
			if err := runtime.validateFetched(ctx, peer, ref); err != nil {
				t.Fatalf("verify shared history before untrust: %v", err)
			}
			command, arguments := "", []string{"untrust", "@removed"}
			if action == "untrust-import" {
				command, arguments = "_exchange", []string{action, removed.identity.ActorID}
			}
			prepared, err := runtime.Prepare(ctx, command, arguments)
			if err != nil {
				t.Fatal(err)
			}
			if err := prepared.Execute(ctx); err != nil {
				t.Fatal(err)
			}
			if err := runtime.validateFetched(ctx, peer, ref); err != nil {
				t.Fatalf("verify shared history after untrust: %v", err)
			}
			// Only the initiator re-encrypts; a later successor drops the retired recipient.
			_, successor, err := runtime.singleHead(ctx, root.CredentialID)
			if err != nil {
				t.Fatal(err)
			}
			if action == "untrust-import" {
				if successor.RevisionID != old.RevisionID {
					t.Fatalf("untrust-import re-encrypted the head: %v", successor.RecipientActors)
				}
				spec := specFromMetadata(successor)
				spec.Parents, spec.State = []string{successor.RevisionID}, "revoked"
				if successor, err = runtime.publish(ctx, sharedLedger, spec, nil); err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Equal(successor.Parents, []string{old.RevisionID}) ||
				!slices.Equal(successor.RecipientActors, compactSorted([]string{self.identity.ActorID, remaining.identity.ActorID})) {
				t.Fatalf("successor has parents %v and recipients %v", successor.Parents, successor.RecipientActors)
			}
			if _, _, _, err := runtime.recipientSets(actors, false); err == nil {
				t.Fatal("retired actor accepted as a new recipient")
			}
			if err := runtime.status(ctx); err != nil {
				t.Fatal(err)
			}
			status := runtime.config.Stdout.(*strings.Builder).String()
			if !strings.Contains(status, "peers=1") || !strings.Contains(status, "peer remaining") || strings.Contains(status, "peer removed") {
				t.Fatalf("status includes the wrong peers: %s", status)
			}
			if signers := string(mustRead(t, runtime.allowedSigners)); strings.Contains(signers, removed.identity.ActorID+" ") {
				t.Fatal("retired actor kept live signing trust")
			}
		})
	}
}

func TestPQRecordsVerifyEitherSetKeepClassAndUseRetiredHistory(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	peer := pqPeer(t, runtime, "host-peer", true)
	importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, self, self.pq, self.key), pqEntry(t, peer, peer.pq, peer.key)))
	actors := []string{self.identity.ActorID, peer.identity.ActorID}
	classic := compactSorted([]string{self.identity.AgeRecipient, peer.identity.AgeRecipient})
	pq := compactSorted([]string{self.pq, peer.pq})

	root, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "fixture", Kind: "token", Zone: "qa",
		Consumer: "fixture-env", State: "active", RecipientActors: actors, Syncable: true}, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if recipients, _ := recordRecipients(runtime.recordPath(sharedLedger, root.CredentialID, root.RevisionID)); !slices.Equal(recipients, classic) {
		t.Fatalf("root revision is not classic: %v", recipients)
	}

	pqRecord := pqRevision(self.identity.ActorID, 100, actors, root.RevisionID)
	pqRecord.CredentialID = root.CredentialID
	path := writePQRecord(t, runtime, pqRecord, pq, self.key)
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err != nil {
		t.Fatalf("PQ record rejected: %v", err)
	}
	if key, err := runtime.decryptionIdentity(pq); err != nil || key != runtime.agePQIdentity {
		t.Fatalf("PQ record key = %q %v", key, err)
	}
	if key, err := runtime.decryptionIdentity(classic); err != nil || key != runtime.ageIdentity {
		t.Fatalf("classic record key = %q %v", key, err)
	}
	if payload, err := runtime.decrypt(ctx, sharedLedger, pqRecord); err != nil || string(payload) != "value" {
		t.Fatalf("PQ record decrypt = %q %v", payload, err)
	}
	mixed := pqRevision(self.identity.ActorID, 101, actors)
	mixed.CredentialID = "cred-11111111111111111111111111111111"
	mixedPath := writePQRecord(t, runtime, mixed, []string{self.pq, peer.identity.AgeRecipient}, self.key)
	if err := runtime.verifyRecord(ctx, runtime.shared, mixedPath); err == nil {
		t.Fatal("mixed recipient set accepted")
	}
	if err := os.Remove(mixedPath); err != nil {
		t.Fatal(err)
	}

	successor, err := runtime.publish(ctx, sharedLedger, revisionSpec{CredentialID: root.CredentialID, Label: "fixture", Kind: "token", Zone: "qa",
		Consumer: "fixture-env", State: "active", RecipientActors: actors, Syncable: true, Parents: []string{pqRecord.RevisionID}}, []byte("next"))
	if err != nil {
		t.Fatal(err)
	}
	if recipients, _ := recordRecipients(runtime.recordPath(sharedLedger, root.CredentialID, successor.RevisionID)); !slices.Equal(recipients, pq) {
		t.Fatalf("successor of a PQ head downgraded: %v", recipients)
	}
	legacy := pqPeer(t, runtime, "host-legacy", true)
	if _, err := runtime.publish(ctx, sharedLedger, revisionSpec{CredentialID: root.CredentialID, Label: "fixture", Kind: "token", Zone: "qa",
		Consumer: "fixture-env", State: "active", RecipientActors: append(slices.Clone(actors), legacy.identity.ActorID), Syncable: true,
		Parents: []string{successor.RevisionID}}, []byte("next")); err == nil || !strings.Contains(err.Error(), "update that peer") {
		t.Fatalf("PQ successor for a classic-only peer = %v", err)
	}

	// A fetched PQ revision of a peer verifies and decrypts through the tree check.
	tree := testkit.TempDir(t)
	writeCredentialFile(t, filepath.Join(tree, ".ledger"), "", 0o600)
	fetched := pqRevision(peer.identity.ActorID, 1, actors)
	fetched.CredentialID = "cred-33333333333333333333333333333333"
	writePQRecordAt(t, filepath.Join(tree, "records", fetched.CredentialID, fetched.RevisionID+".json"), fetched, pq, peer.key)
	if err := runtime.verifyTree(ctx, tree); err != nil {
		t.Fatalf("fetched PQ revision rejected: %v", err)
	}
	writePQRecordAt(t, filepath.Join(tree, "records", fetched.CredentialID, fetched.RevisionID+".json"), fetched, classic[:1], peer.key)
	if err := runtime.verifyTree(ctx, tree); err == nil {
		t.Fatal("fetched revision with a partial recipient set accepted")
	}

	// The receiving side learns an upgraded initiator's own statement in the trust exchange.
	delta := pqPeer(t, runtime, "host-delta", false)
	identityJSON, _ := json.Marshal(delta.identity)
	runtime.config.Stdin = bytes.NewReader(identityJSON)
	prepared, err := runtime.Prepare(ctx, "_exchange", []string{"trust-import", "delta"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err == nil || !strings.Contains(err.Error(), "post-quantum") {
		t.Fatalf("classic trust-import onto PQ heads = %v", err)
	}
	if _, found, _ := runtime.peerByActor(delta.identity.ActorID); found {
		t.Fatal("refused trust enrolled the peer")
	}
	message, _ := json.Marshal(trustImportPQ{Identity: delta.identity,
		Statements: pqBundleBytes(t, pqEntry(t, delta, delta.pq, delta.key))})
	runtime.config.Stdin = bytes.NewReader(message)
	prepared, err = runtime.Prepare(ctx, "_exchange", []string{"trust-import-pq", "delta"})
	if err != nil || prepared.Action != "keys.exchange.trust-import-pq" {
		t.Fatalf("trust-import-pq prepared = %#v %v", prepared, err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatalf("trust-import-pq = %v", err)
	}
	if _, _, found, err := runtime.storedPQStatement(delta.identity.ActorID); err != nil || !found {
		t.Fatalf("initiator statement not stored: %v", err)
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		t.Fatal(err)
	}
	heads := credential.Heads(revisions, root.CredentialID)
	rekeyed, _ := recordRecipients(runtime.recordPath(sharedLedger, root.CredentialID, heads[0].RevisionID))
	if len(heads) != 1 || !slices.Equal(rekeyed, compactSorted([]string{self.pq, peer.pq, delta.pq})) {
		t.Fatalf("rekeyed PQ head recipients = %v (%d heads)", rekeyed, len(heads))
	}

	// Trust of a classic-only actor is refused while a shared head is PQ, unless its bundle states a PQ recipient.
	candidate := pqPeer(t, runtime, "host-candidate", false)
	if err := runtime.refuseNonPQPeer(ctx, candidate.identity, nil); err == nil || !strings.Contains(err.Error(), "post-quantum") {
		t.Fatalf("classic-only trust = %v", err)
	}
	if err := runtime.refuseNonPQPeer(ctx, candidate.identity, pqBundleBytes(t, pqEntry(t, candidate, candidate.pq, candidate.key))); err != nil {
		t.Fatalf("stated PQ peer refused: %v", err)
	}

	// A retired actor verifies history only.
	retired := pqPeer(t, runtime, "host-retired", false)
	old := pqRevision(retired.identity.ActorID, 1, []string{self.identity.ActorID, retired.identity.ActorID})
	old.CredentialID = "cred-22222222222222222222222222222222"
	oldPath := writePQRecord(t, runtime, old, compactSorted([]string{self.identity.AgeRecipient, retired.identity.AgeRecipient}), retired.key)
	if err := runtime.verifyRecord(ctx, runtime.shared, oldPath); err == nil {
		t.Fatal("record of an unknown actor verified")
	}
	digest := sha256.Sum256(mustRead(t, oldPath))
	payload, _ := json.Marshal(retiredActor{SchemaVersion: 1, ActorID: retired.identity.ActorID,
		AgeRecipient: retired.identity.AgeRecipient, SigningPublic: retired.identity.SigningPublic,
		Revisions: map[string]string{old.RevisionID: hex.EncodeToString(digest[:])}})
	writeCredentialFile(t, filepath.Join(runtime.config.Root, "retired", retired.identity.ActorID+".json"), string(payload), 0o600)
	if err := runtime.verifyRecord(ctx, runtime.shared, oldPath); err != nil {
		t.Fatalf("listed retired history rejected: %v", err)
	}
	fetchedTree := testkit.TempDir(t)
	fetchedPath := filepath.Join(fetchedTree, "records", old.CredentialID, old.RevisionID+".json")
	writeCredentialFile(t, fetchedPath, string(mustRead(t, oldPath)), 0o600)
	writeCredentialFile(t, fetchedPath+".sig", string(mustRead(t, oldPath+".sig")), 0o600)
	if err := runtime.verifyRecord(ctx, fetchedTree, fetchedPath); err != nil {
		t.Fatalf("fetched copy of listed retired history rejected: %v", err)
	}

	// A peer that still trusts the retired actor pushes its new revision. It
	// verifies by key and lands, but holds the credential unresolved until a
	// revision this host signs supersedes it.
	pushed := pqRevision(retired.identity.ActorID, 2, []string{self.identity.ActorID, retired.identity.ActorID}, old.RevisionID)
	pushed.CredentialID = old.CredentialID
	clone := filepath.Join(testkit.TempDir(t), "clone")
	git := func(arguments ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-c", "user.name=peer", "-c", "user.email=peer@subyard.invalid"}, arguments...)...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", arguments, err, output)
		}
	}
	git("clone", "-q", runtime.sharedBare, clone)
	relative := filepath.Join("records", pushed.CredentialID, pushed.RevisionID+".json")
	writePQRecordAt(t, filepath.Join(clone, relative), pushed, compactSorted([]string{self.identity.AgeRecipient, retired.identity.AgeRecipient}), retired.key)
	git("-C", clone, "add", "--", relative, relative+".sig")
	git("-C", clone, "-c", "gpg.format=ssh", "-c", "user.signingkey="+retired.key, "commit", "-q", "-S", "-m", "pushed by a peer")
	git("-C", clone, "push", "-q", "origin", "main")
	if err := runtime.refreshShared(ctx); err != nil {
		t.Fatalf("pushed revision of a retired actor refused the sync: %v", err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, runtime.recordPath(sharedLedger, pushed.CredentialID, pushed.RevisionID)); err != nil {
		t.Fatalf("unlisted revision of a retired actor did not verify by key: %v", err)
	}
	revisions, err = runtime.records(ctx, sharedLedger)
	if err != nil {
		t.Fatal(err)
	}
	if late, err := runtime.lateCredentials(revisions); err != nil || late[pushed.CredentialID] != retired.identity.ActorID {
		t.Fatalf("late credentials = %v %v", late, err)
	}
	if err := runtime.materializeCredential(ctx, sharedLedger, pushed.CredentialID, false); err == nil || !strings.Contains(err.Error(), "retired actor") {
		t.Fatalf("materialize of a held credential = %v", err)
	}
	if err := runtime.rekeyShared(ctx, retired.identity.ActorID, false); err != nil {
		t.Fatal(err)
	}
	if _, head, base, err := runtime.heldHead(ctx, pushed.CredentialID); err != nil || head.RevisionID != pushed.RevisionID ||
		base == nil || base.RevisionID != old.RevisionID {
		t.Fatalf("rekey touched a held credential: %v %v %v", head.RevisionID, base, err)
	}
	if _, _, err := runtime.singleHead(ctx, pushed.CredentialID); err == nil || !strings.Contains(err.Error(), "retired actor") {
		t.Fatalf("single head of a held credential = %v", err)
	}
	spec := specFromMetadata(pushed)
	spec.Parents, spec.State, spec.RecipientActors = []string{pushed.RevisionID}, "revoked", []string{self.identity.ActorID}
	if _, err := runtime.publish(ctx, sharedLedger, spec, nil); err != nil {
		t.Fatal(err)
	}
	if revisions, err = runtime.records(ctx, sharedLedger); err != nil {
		t.Fatal(err)
	}
	if late, err := runtime.lateCredentials(revisions); err != nil || len(late) != 0 {
		t.Fatalf("own successor did not release the hold: %v %v", late, err)
	}
	writeCredentialFile(t, oldPath, strings.Replace(string(mustRead(t, oldPath)), "fixture", "fixturf", 1), 0o600)
	if err := runtime.verifyRecord(ctx, runtime.shared, oldPath); err == nil {
		t.Fatal("altered listed revision of a retired actor verified")
	}
	if _, _, _, err := runtime.recipientSets(old.RecipientActors, false); err == nil {
		t.Fatal("retired actor became a recipient of new revisions")
	}
}

func TestPQIdentityInspectionAndOrphanKey(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) != 0 {
		t.Fatalf("classic host = %v %v", problems, err)
	}
	importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, self, self.pq, self.key)))
	if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) != 1 || !strings.Contains(problems[0], "without") {
		t.Fatalf("statement without key = %v %v", problems, err)
	}
	writeCredentialFile(t, runtime.agePQIdentity, "FAKE:"+self.pq+"\n", 0o600)
	if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) != 0 {
		t.Fatalf("matching key = %v %v", problems, err)
	}
	writeCredentialFile(t, runtime.agePQIdentity, "FAKE:"+testkit.SyntheticPQRecipient("other")+"\n", 0o600)
	if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) != 1 || !strings.Contains(problems[0], "does not match") {
		t.Fatalf("mismatched key = %v %v", problems, err)
	}

	// Independent findings are all reported.
	wrong, _ := credential.CanonicalPQStatement(credential.PQStatement{SchemaVersion: 1, Kind: credential.PQStatementKind,
		ActorID: self.identity.ActorID, AgeRecipient: "age1other", SigningPublic: self.identity.SigningPublic, PQRecipient: self.pq})
	writeCredentialFile(t, runtime.pqStatementPath(self.identity.ActorID), string(wrong), 0o600)
	if err := os.Remove(runtime.agePQIdentity); err != nil {
		t.Fatal(err)
	}
	if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) != 2 {
		t.Fatalf("independent findings = %v %v", problems, err)
	}

	orphan := credentialFixture(t)
	writeCredentialFile(t, orphan.agePQIdentity, "AGE-SECRET-KEY-PQ-fixture\n", 0o600)
	if partial, err := orphan.PartialIdentity(); err != nil || partial != orphan.agePQIdentity {
		t.Fatalf("orphan PQ key partial = %q %v", partial, err)
	}
	if err := orphan.Initialize(ctx); err == nil || !strings.Contains(err.Error(), "incomplete key identity") {
		t.Fatalf("Initialize accepted an orphan PQ key: %v", err)
	}
}

func TestPQStatementExchangeActionsAndOlderPeer(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	runtime.config.Stdin = bytes.NewReader(pqBundleBytes(t, pqEntry(t, self, self.pq, self.key)))
	prepared, err := runtime.Prepare(ctx, "_exchange", []string{"pq-statements-import"})
	if err != nil || prepared.Action != "keys.exchange.pq-statements-import" || !prepared.Changed {
		t.Fatalf("import prepared = %#v %v", prepared, err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	prepared, err = runtime.Prepare(ctx, "_exchange", []string{"pq-statements"})
	if err != nil || prepared.Action != "keys.exchange.pq-statements" || prepared.Changed {
		t.Fatalf("read prepared = %#v %v", prepared, err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := decodePQBundle([]byte(runtime.config.Stdout.(*strings.Builder).String()))
	if err != nil || len(entries) != 1 {
		t.Fatalf("served = %d %v", len(entries), err)
	}
	if _, err := runtime.Prepare(ctx, "_exchange", []string{"pq-statements", "extra"}); err == nil {
		t.Fatal("pq-statements accepted arguments")
	}

	older := func([]string, io.Reader) ([]byte, error) {
		return nil, errors.New(`yard: unknown keys exchange action "pq-statements"`)
	}
	if payload, err := fetchPQBundle(older); err != nil || payload != nil {
		t.Fatalf("older peer = %q %v", payload, err)
	}
	broken := func([]string, io.Reader) ([]byte, error) { return nil, errors.New("connection refused") }
	if _, err := fetchPQBundle(broken); err == nil {
		t.Fatal("unreachable peer treated as older")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestReciprocalTrustFallsBackForAnOlderReceiver(t *testing.T) {
	runtime, self := pqLedgerFixture(t)
	log := filepath.Join(testkit.TempDir(t), "calls")
	dispatcher := filepath.Join(testkit.TempDir(t), "yard")
	writeCredentialFile(t, dispatcher, `#!/bin/sh
printf '%s\n' "$*" >> "`+log+`"
case "$*" in
*trust-import-pq*) echo 'yard: unknown keys exchange action "trust-import-pq"' >&2; exit 2 ;;
esac
cat >> "`+log+`"
`, 0o700)
	runtime.config.Dispatcher = dispatcher
	if err := runtime.sendReciprocalTrust(context.Background(), Target{Name: "default", Transport: "local"}, self.identity); err != nil {
		t.Fatalf("fallback to trust-import failed: %v", err)
	}
	identity, _ := json.Marshal(self.identity)
	expected := "_keys-exchange trust-import-pq default\n_keys-exchange trust-import default\n" + string(identity)
	if calls := string(mustRead(t, log)); calls != expected {
		t.Fatalf("receiver calls = %q, want %q", calls, expected)
	}

	writeCredentialFile(t, dispatcher, "#!/bin/sh\necho 'connection refused' >&2\nexit 255\n", 0o700)
	if err := runtime.sendReciprocalTrust(context.Background(), Target{Name: "default", Transport: "local"}, self.identity); err == nil {
		t.Fatal("an unreachable receiver was treated as an older one")
	}
}

func TestRetiredActorFileNearItsSizeLimit(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	retired := pqPeer(t, runtime, "host-retired", false)
	path := filepath.Join(runtime.config.Root, "retired", retired.identity.ActorID+".json")
	write := func(size int) {
		t.Helper()
		revisions := map[string]string{}
		digest := strings.Repeat("a", 64)
		document := retiredActor{SchemaVersion: 1, ActorID: retired.identity.ActorID,
			AgeRecipient: retired.identity.AgeRecipient, SigningPublic: retired.identity.SigningPublic, Revisions: revisions}
		base, _ := json.Marshal(document)
		entry := len(fmt.Sprintf(`"%s-%012d-00000000":"%s",`, retired.identity.ActorID, 0, digest))
		for index := 0; len(base)+len(revisions)*entry < size-entry; index++ {
			revisions[fmt.Sprintf("%s-%012d-00000000", retired.identity.ActorID, index)] = digest
		}
		payload, _ := json.Marshal(document)
		payload = append(payload, bytes.Repeat([]byte(" "), size-len(payload))...)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		writeCredentialFile(t, path, string(payload), 0o600)
	}
	write(retiredFileLimit)
	keys, found, err := runtime.resolveActor(retired.identity.ActorID, true)
	if err != nil || !found || len(keys.revisions) < 100000 {
		t.Fatalf("retired file at the limit = %d revisions, %v %v", len(keys.revisions), found, err)
	}
	write(retiredFileLimit + 1)
	if _, _, err := runtime.resolveActor(retired.identity.ActorID, true); err == nil {
		t.Fatal("retired file over the limit accepted")
	}
}
