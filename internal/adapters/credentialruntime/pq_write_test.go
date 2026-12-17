package credentialruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

func runKeys(t *testing.T, runtime *Runtime, arguments ...string) {
	t.Helper()
	prepared, err := runtime.Prepare(context.Background(), "", arguments)
	if err != nil {
		t.Fatalf("%v: %v", arguments, err)
	}
	if err := prepared.Execute(context.Background()); err != nil {
		t.Fatalf("%v: %v", arguments, err)
	}
}

func valueFile(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(testkit.TempDir(t), "value")
	writeCredentialFile(t, path, value, 0o600)
	return path
}

// soleHead returns the single head of a credential and its recipient class.
func soleHead(t *testing.T, runtime *Runtime, scope ledgerScope, credentialID string) (domain.CredentialMetadata, []string) {
	t.Helper()
	revisions, err := runtime.records(context.Background(), scope)
	if err != nil {
		t.Fatal(err)
	}
	heads := credential.Heads(revisions, credentialID)
	if len(heads) != 1 {
		t.Fatalf("credential %s has %d heads", credentialID, len(heads))
	}
	recipients, err := recordRecipients(runtime.recordPath(scope, credentialID, heads[0].RevisionID))
	if err != nil {
		t.Fatal(err)
	}
	return heads[0], recipients
}

// credentialByLabel finds the ID of the newest credential with label.
func credentialByLabel(t *testing.T, runtime *Runtime, scope ledgerScope, label string) string {
	t.Helper()
	revisions, err := runtime.records(context.Background(), scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, revision := range revisions {
		if revision.Label == label {
			return revision.CredentialID
		}
	}
	t.Fatalf("no credential labelled %q", label)
	return ""
}

func expectValue(t *testing.T, runtime *Runtime, scope ledgerScope, head domain.CredentialMetadata, want string) {
	t.Helper()
	payload, err := runtime.decrypt(context.Background(), scope, head)
	if err != nil || string(payload) != want {
		t.Fatalf("decrypt %s = %q, %v; want %q", head.RevisionID, payload, err, want)
	}
}

// A classic store updated in place: its first write adds its PQ identity, old
// records stay readable, new values go post-quantum only once every trusted
// peer can receive it, and successors never downgrade a PQ history.
func TestPostQuantumWritesFollowTheLedgerReadiness(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	runtime.config.Dispatcher = "/bin/true"
	peer := pqPeer(t, runtime, "host-peer", true)
	actors := compactSorted([]string{self.identity.ActorID, peer.identity.ActorID})
	classic := compactSorted([]string{self.identity.AgeRecipient, peer.identity.AgeRecipient})

	if pending, err := runtime.PQIdentityPending(); err != nil || !pending {
		t.Fatalf("classic store pending = %v %v", pending, err)
	}
	// The first write after the update adds the PQ identity; the peer has no
	// statement yet, so the value stays classic.
	runKeys(t, runtime, "add", "before", "--file", valueFile(t, "TOKEN=before\n"), "--consumer", "fixture-env", "--zone", "before")
	before := credentialByLabel(t, runtime, sharedLedger, "before")
	if head, recipients := soleHead(t, runtime, sharedLedger, before); !slices.Equal(recipients, classic) || !slices.Equal(head.RecipientActors, actors) {
		t.Fatalf("pre-update record = %v %v", recipients, head.RecipientActors)
	}

	if pending, err := runtime.PQIdentityPending(); err != nil || pending {
		t.Fatalf("pending after the first write = %v %v", pending, err)
	}
	if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) != 0 {
		t.Fatalf("own PQ identity = %v %v", problems, err)
	}
	ownPQ, err := runtime.pqRecipient(self.identity.ActorID, actorKeys{AgeRecipient: self.identity.AgeRecipient, SigningPublic: self.identity.SigningPublic})
	if err != nil || !credential.IsPQRecipient(ownPQ) {
		t.Fatalf("own PQ recipient = %q %v", ownPQ, err)
	}
	head, _ := soleHead(t, runtime, sharedLedger, before)
	expectValue(t, runtime, sharedLedger, head, "TOKEN=before\n")

	// The peer has no statement yet (an unupdated release): writes stay classic.
	runKeys(t, runtime, "rotate", before, "--file", valueFile(t, "TOKEN=rotated-classic\n"))
	if _, recipients := soleHead(t, runtime, sharedLedger, before); !slices.Equal(recipients, classic) {
		t.Fatalf("rotation with a classic peer = %v", recipients)
	}
	// Every trusted peer verifies the shared history: a peer without PQ keeps
	// shared values classic even when it is not a recipient.
	for scope, want := range map[ledgerScope]bool{sharedLedger: false, localLedger: true} {
		if ready, _, err := runtime.pqWriteReady(ctx, scope, []string{self.identity.ActorID}); err != nil || ready != want {
			t.Fatalf("%s readiness with a classic peer = %v %v", scope, ready, err)
		}
	}
	// Local-only values depend on this host only.
	runKeys(t, runtime, "add", "local", "--file", valueFile(t, "TOKEN=local\n"), "--consumer", "fixture-env", "--zone", "local", "--local-only")
	local := credentialByLabel(t, runtime, localLedger, "local")
	if head, recipients := soleHead(t, runtime, localLedger, local); !slices.Equal(recipients, []string{ownPQ}) {
		t.Fatalf("local record = %v", recipients)
	} else {
		expectValue(t, runtime, localLedger, head, "TOKEN=local\n")
	}

	// The peer updates: its statement arrives and the next value is PQ.
	importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, peer.pq, peer.key)))
	pq := compactSorted([]string{ownPQ, peer.pq})
	head, _ = soleHead(t, runtime, sharedLedger, before)
	classicHead := head.RevisionID
	runKeys(t, runtime, "rotate", before, "--file", valueFile(t, "TOKEN=rotated-pq\n"))
	head, recipients := soleHead(t, runtime, sharedLedger, before)
	if !slices.Equal(recipients, pq) {
		t.Fatalf("rotation with a PQ ledger = %v", recipients)
	}
	expectValue(t, runtime, sharedLedger, head, "TOKEN=rotated-pq\n")
	runKeys(t, runtime, "rollback", before, classicHead)
	head, recipients = soleHead(t, runtime, sharedLedger, before)
	if !slices.Equal(recipients, pq) {
		t.Fatalf("rollback = %v", recipients)
	}
	expectValue(t, runtime, sharedLedger, head, "TOKEN=rotated-classic\n")
	runKeys(t, runtime, "add", "fresh", "--file", valueFile(t, "TOKEN=fresh\n"), "--consumer", "fixture-env", "--zone", "fresh")
	fresh := credentialByLabel(t, runtime, sharedLedger, "fresh")
	if _, recipients := soleHead(t, runtime, sharedLedger, fresh); !slices.Equal(recipients, pq) {
		t.Fatalf("new credential = %v", recipients)
	}

	// An unchanged value keeps its class: revoke of a classic head stays classic.
	runKeys(t, runtime, "add", "kept", "--file", valueFile(t, "TOKEN=kept\n"), "--consumer", "fixture-env", "--zone", "kept")
	kept := credentialByLabel(t, runtime, sharedLedger, "kept")
	head, _ = soleHead(t, runtime, sharedLedger, kept)
	old := pqRevision(peer.identity.ActorID, 50, actors, head.RevisionID)
	old.CredentialID, old.Label, old.Zone, old.Consumer, old.Kind = kept, "kept", "kept", "fixture-env", head.Kind
	writePQRecord(t, runtime, old, classic, peer.key)
	if err := runtime.commitRecord(ctx, sharedLedger, old, true); err != nil {
		t.Fatal(err)
	}
	runKeys(t, runtime, "revoke", kept)
	if head, recipients := soleHead(t, runtime, sharedLedger, kept); head.State != "revoked" || !slices.Equal(recipients, classic) {
		t.Fatalf("revoke of a classic head = %s %v", head.State, recipients)
	}

	// A trust candidate without PQ is refused while PQ heads exist; every PQ
	// credential is named.
	late := pqPeer(t, runtime, "host-late", false)
	err = runtime.refuseNonPQPeer(ctx, late.identity, nil)
	if err == nil || !strings.Contains(err.Error(), before) || !strings.Contains(err.Error(), fresh) || !strings.Contains(err.Error(), "yard keys sync or yard init there") {
		t.Fatalf("trust of a classic host = %v", err)
	}
	offered := pqBundleBytes(t, pqEntry(t, late, late.pq, late.key))
	if err := runtime.refuseNonPQPeer(ctx, late.identity, offered); err != nil {
		t.Fatalf("trust of a PQ host = %v", err)
	}
	forged := pqBundleBytes(t, pqEntry(t, late, late.pq, peer.key))
	if err := runtime.refuseNonPQPeer(ctx, late.identity, forged); err == nil {
		t.Fatal("a statement signed by another actor made the candidate post-quantum")
	}

	// Trust rekeys: PQ heads add the new PQ recipient, classic ones stay classic.
	if _, err := runtime.storePeer("late", late.identity, "local", "", "", true); err != nil {
		t.Fatal(err)
	}
	importPQ(t, runtime, offered)
	if err := runtime.rekeyShared(ctx, late.identity.ActorID, true); err != nil {
		t.Fatal(err)
	}
	pqWithLate := compactSorted([]string{ownPQ, peer.pq, late.pq})
	if head, recipients := soleHead(t, runtime, sharedLedger, fresh); !slices.Equal(recipients, pqWithLate) || !slices.Contains(head.RecipientActors, late.identity.ActorID) {
		t.Fatalf("rekeyed PQ head = %v %v", recipients, head.RecipientActors)
	}

	// Untrust keeps the class and the retired actor's history verifiable.
	runKeys(t, runtime, "untrust", "@late")
	if head, recipients := soleHead(t, runtime, sharedLedger, fresh); !slices.Equal(recipients, pq) || slices.Contains(head.RecipientActors, late.identity.ActorID) {
		t.Fatalf("PQ head after untrust = %v %v", recipients, head.RecipientActors)
	}
	if _, _, found, err := runtime.storedPQStatement(late.identity.ActorID); err != nil || !found {
		t.Fatalf("untrust dropped the retired actor's statement: %v %v", found, err)
	}
	stored, err := runtime.storedRecords(ctx, sharedLedger)
	if err != nil {
		t.Fatal(err)
	}
	for _, revision := range stored {
		if err := runtime.verifyRecord(ctx, runtime.shared, runtime.recordPath(sharedLedger, revision.CredentialID, revision.RevisionID)); err != nil {
			t.Fatalf("history after untrust: %s: %v", revision.RevisionID, err)
		}
	}

	// Concurrent classic heads with different values: resolve writes a new PQ head.
	runKeys(t, runtime, "add", "split", "--file", valueFile(t, "TOKEN=a\n"), "--consumer", "fixture-env", "--zone", "split")
	split := credentialByLabel(t, runtime, sharedLedger, "split")
	base, _ := soleHead(t, runtime, sharedLedger, split)
	var concurrent []string
	for index, value := range []string{"TOKEN=b\n", "TOKEN=c\n"} {
		revision := pqRevision(peer.identity.ActorID, int64(60+index), actors, base.RevisionID)
		revision.CredentialID, revision.Label, revision.Zone, revision.Consumer, revision.Kind = split, "split", "split", "fixture-env", base.Kind
		writePQValueAt(t, runtime.recordPath(sharedLedger, split, revision.RevisionID), revision, classic, peer.key, []byte(value))
		if err := runtime.commitRecord(ctx, sharedLedger, revision, true); err != nil {
			t.Fatal(err)
		}
		concurrent = append(concurrent, revision.RevisionID)
	}
	runKeys(t, runtime, "resolve", split, "--choose", concurrent[1])
	head, recipients = soleHead(t, runtime, sharedLedger, split)
	if !slices.Equal(recipients, pq) {
		t.Fatalf("resolve = %v", recipients)
	}
	expectValue(t, runtime, sharedLedger, head, "TOKEN=c\n")

	// A conflicting statement of a recipient keeps new values classic.
	importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, testkit.SyntheticPQRecipient("other"), peer.key)))
	runKeys(t, runtime, "add", "conflicted", "--file", valueFile(t, "TOKEN=x\n"), "--consumer", "fixture-env", "--zone", "conflicted")
	stderr := &strings.Builder{}
	runtime.config.Stderr = stderr
	runKeys(t, runtime, "add", "conflicted-notice", "--file", valueFile(t, "TOKEN=y\n"), "--consumer", "fixture-env", "--zone", "conflicted-notice")
	if strings.Count(stderr.String(), "post-quantum statement conflict for "+peer.identity.ActorID+": this value is written classic") != 1 {
		t.Fatalf("classic fallback notice = %q", stderr.String())
	}
	if _, recipients := soleHead(t, runtime, sharedLedger, credentialByLabel(t, runtime, sharedLedger, "conflicted")); !slices.Equal(recipients, classic) {
		t.Fatalf("add with a statement conflict = %v", recipients)
	}
	// ...but a PQ history is never downgraded by it.
	runKeys(t, runtime, "rotate", fresh, "--file", valueFile(t, "TOKEN=fresh2\n"))
	if _, recipients := soleHead(t, runtime, sharedLedger, fresh); !slices.Equal(recipients, pq) {
		t.Fatalf("rotation of a PQ head during a conflict = %v", recipients)
	}
}

// New values stay classic while this host's own PQ identity is unusable.
func TestPostQuantumWritesNeedAUsableOwnIdentity(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name   string
		damage func(t *testing.T, runtime *Runtime, self pqHost)
	}{
		{"key missing", func(t *testing.T, runtime *Runtime, _ pqHost) {
			if err := os.Remove(runtime.agePQIdentity); err != nil {
				t.Fatal(err)
			}
		}},
		{"foreign key", func(t *testing.T, runtime *Runtime, _ pqHost) {
			testkit.WriteFile(t, runtime.agePQIdentity, []byte("FAKE:"+testkit.SyntheticPQRecipient("foreign")+"\n"), 0o600)
		}},
		{"peer holds another own statement", func(t *testing.T, runtime *Runtime, self pqHost) {
			importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, self, testkit.SyntheticPQRecipient("lost"), self.key)))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, self := pqLedgerFixture(t)
			peer := pqPeer(t, runtime, "host-peer", true)
			importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, peer.pq, peer.key)))
			if err := runtime.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			test.damage(t, runtime, self)
			problems, err := runtime.InspectPQIdentity(ctx)
			if err != nil || len(problems) == 0 {
				t.Fatalf("unusable own identity not blocked: %v %v", problems, err)
			}
			runKeys(t, runtime, "add", "value", "--file", valueFile(t, "TOKEN=v\n"), "--consumer", "fixture-env", "--zone", "value")
			_, recipients := soleHead(t, runtime, sharedLedger, credentialByLabel(t, runtime, sharedLedger, "value"))
			if !slices.Equal(recipients, compactSorted([]string{self.identity.AgeRecipient, peer.identity.AgeRecipient})) {
				t.Fatalf("add with an unusable own identity = %v", recipients)
			}
			before := mustRead(t, runtime.pqStatementPath(self.identity.ActorID))
			if err := runtime.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, mustRead(t, runtime.pqStatementPath(self.identity.ActorID))) {
				t.Fatal("init replaced the stored own statement")
			}
			stdout := runtime.config.Stdout.(*strings.Builder)
			stdout.Reset()
			if err := runtime.status(ctx); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout.String(), " pq=blocked\n") || !strings.Contains(stdout.String(), "pq-identity blocked:") {
				t.Fatalf("status = %s", stdout.String())
			}
		})
	}
}

// A new store is post-quantum only; a classic store gets one set-once PQ
// identity whose statement verifies with the unchanged signing key, and an
// interrupted creation resumes with the same key.
func TestPostQuantumIdentityCreation(t *testing.T) {
	ctx := context.Background()
	t.Run("new store", func(t *testing.T) {
		runtime := setupLedgerFixture(t)
		if err := runtime.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
		identity, err := runtime.Identity()
		if err != nil || credential.ValidatePQRecipient(identity.AgeRecipient) != nil {
			t.Fatalf("new identity = %q %v", identity.AgeRecipient, err)
		}
		if pending, err := runtime.PQIdentityPending(); err != nil || pending {
			t.Fatalf("PQ-only store pending = %v %v", pending, err)
		}
		if err := runtime.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{runtime.agePQIdentity, runtime.pqStatementPath(identity.ActorID)} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("PQ-only store wrote %s: %v", path, err)
			}
		}
		runKeys(t, runtime, "add", "value", "--file", valueFile(t, "TOKEN=v\n"), "--consumer", "fixture-env", "--zone", "value")
		head, recipients := soleHead(t, runtime, sharedLedger, credentialByLabel(t, runtime, sharedLedger, "value"))
		if !slices.Equal(recipients, []string{identity.AgeRecipient}) {
			t.Fatalf("PQ-only record = %v", recipients)
		}
		expectValue(t, runtime, sharedLedger, head, "TOKEN=v\n")
	})
	t.Run("classic store", func(t *testing.T) {
		runtime, self := pqLedgerFixture(t)
		prepared, err := runtime.Prepare(ctx, "_init-store", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := prepared.Execute(ctx); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(runtime.agePQIdentity)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("age-pq.txt = %v %v", info, err)
		}
		statement := mustRead(t, runtime.pqStatementPath(self.identity.ActorID))
		// Another host verifies and stores it as the actor's statement.
		other, _ := pqLedgerFixture(t)
		if _, err := other.storePeer("self", self.identity, "local", "", "", true); err != nil {
			t.Fatal(err)
		}
		bundle, err := runtime.pqBundlePayload()
		if err != nil {
			t.Fatal(err)
		}
		if summary := importPQ(t, other, bundle); summary.Imported != 1 || summary.Skipped != 0 {
			t.Fatalf("own statement import on a peer = %+v", summary)
		}
		// Interrupted after the key: the statement is derived again from it.
		key := mustRead(t, runtime.agePQIdentity)
		for _, path := range []string{runtime.pqStatementPath(self.identity.ActorID), runtime.pqStatementPath(self.identity.ActorID) + ".sig"} {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		if err := runtime.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(key, mustRead(t, runtime.agePQIdentity)) || !bytes.Equal(statement, mustRead(t, runtime.pqStatementPath(self.identity.ActorID))) {
			t.Fatal("resumed creation changed the key or statement")
		}
		// A key that is not post-quantum is refused and nothing is stated.
		for _, path := range []string{runtime.pqStatementPath(self.identity.ActorID), runtime.pqStatementPath(self.identity.ActorID) + ".sig"} {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		testkit.WriteFile(t, runtime.agePQIdentity, []byte("FAKE:age1fixture\n"), 0o600)
		if err := runtime.Initialize(ctx); err == nil || !strings.Contains(err.Error(), "does not hold a post-quantum age identity") ||
			strings.Contains(err.Error(), "FAKE:") {
			t.Fatalf("classic age-pq.txt = %v", err)
		}
		if _, _, found, _ := runtime.storedPQStatement(self.identity.ActorID); found {
			t.Fatal("a statement was written for a classic key")
		}
		// An unsafe key file is refused before it is read or signed.
		outside := filepath.Join(testkit.TempDir(t), "age-pq.txt")
		testkit.WriteFile(t, outside, key, 0o600)
		for name, damage := range map[string]func(){
			"symlink": func() {
				if err := os.Remove(runtime.agePQIdentity); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, runtime.agePQIdentity); err != nil {
					t.Fatal(err)
				}
			},
			"group readable": func() {
				if err := os.Remove(runtime.agePQIdentity); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, runtime.agePQIdentity, key, 0o640)
			},
		} {
			damage()
			if err := runtime.Initialize(ctx); err == nil || !strings.Contains(err.Error(), "post-quantum age identity must") {
				t.Fatalf("%s age-pq.txt = %v", name, err)
			}
			if _, _, found, _ := runtime.storedPQStatement(self.identity.ActorID); found {
				t.Fatalf("a statement was written for a %s key", name)
			}
		}
	})
}

func TestStatusShowsPostQuantumStates(t *testing.T) {
	ctx := context.Background()
	runtime, _ := pqLedgerFixture(t)
	peer := pqPeer(t, runtime, "host-peer", true)
	stdout := runtime.config.Stdout.(*strings.Builder)
	status := func() string {
		t.Helper()
		stdout.Reset()
		if err := runtime.status(ctx); err != nil {
			t.Fatal(err)
		}
		return stdout.String()
	}
	if output := status(); !strings.Contains(output, " pq=pending\n") || !strings.Contains(output, "pq=no") || strings.Contains(output, "pq-classic") {
		t.Fatalf("classic status = %s", output)
	}
	runKeys(t, runtime, "add", "value", "--file", valueFile(t, "TOKEN=v\n"), "--consumer", "fixture-env", "--zone", "value")
	if output := status(); !strings.Contains(output, " pq=yes\n") || !strings.Contains(output, "pq=no") || strings.Contains(output, "pq-classic") {
		t.Fatalf("updated host status = %s", output)
	}
	importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, peer.pq, peer.key)))
	if output := status(); strings.Contains(output, "pq=no") || strings.Count(output, "pq-classic credentials=1 ") != 1 {
		t.Fatalf("all-PQ status = %s", output)
	}
	importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, testkit.SyntheticPQRecipient("other"), peer.key)))
	if output := status(); !strings.Contains(output, "pq-conflict actor="+peer.identity.ActorID) || strings.Contains(output, "pq-classic") {
		t.Fatalf("status with a peer PQ conflict = %s", output)
	}
	if hint, err := runtime.PQRotationHint(ctx); err != nil || hint != "" {
		t.Fatalf("yard status hint with a peer PQ conflict = %q, %v", hint, err)
	}
	// Read failures are collected; the remaining PQ lines still print.
	credentialID := credentialByLabel(t, runtime, sharedLedger, "value")
	head, _ := soleHead(t, runtime, sharedLedger, credentialID)
	record := runtime.recordPath(sharedLedger, credentialID, head.RevisionID)
	original := mustRead(t, record)
	var envelope map[string]any
	if err := json.Unmarshal(original, &envelope); err != nil {
		t.Fatal(err)
	}
	envelope["sops"] = map[string]any{"age": "damaged"}
	damaged, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, record, damaged, 0o600)
	failing := func() (string, error) {
		t.Helper()
		stdout.Reset()
		err := runtime.status(ctx)
		return stdout.String(), err
	}
	if output, err := failing(); err == nil || !strings.Contains(output, "pq-conflict actor="+peer.identity.ActorID) || strings.Contains(output, "pq-classic") {
		t.Fatalf("status with an unreadable record = %v %s", err, output)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, record, original, 0o600)
	// A peer whose PQ state cannot be read is unknown, not classic.
	statement := runtime.pqStatementPath(peer.identity.ActorID)
	if err := os.Remove(statement); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(statement, 0o700); err != nil {
		t.Fatal(err)
	}
	if output, err := failing(); err == nil || !strings.Contains(output, "policy=manual       last-success=never last-attempt=never next-retry=due pq=unknown") ||
		strings.Contains(output, "pq=no") {
		t.Fatalf("status with an unreadable peer statement = %v %s", err, output)
	}
}

// A value taken from a post-quantum revision stays post-quantum even while the
// ledger is not ready for new PQ values (here a trusted non-recipient peer is
// classic); a value taken from a classic revision follows the readiness rule.
func TestValuesFromPostQuantumRevisionsStayPostQuantum(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	runtime.config.Dispatcher = "/bin/true"
	peer := pqPeer(t, runtime, "host-peer", true)
	pqPeer(t, runtime, "host-legacy", true)
	importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, self, self.pq, self.key), pqEntry(t, peer, peer.pq, peer.key)))
	writeOwnPQKey(t, runtime, self)
	actors := compactSorted([]string{self.identity.ActorID, peer.identity.ActorID})
	classic := compactSorted([]string{self.identity.AgeRecipient, peer.identity.AgeRecipient})
	pq := compactSorted([]string{self.pq, peer.pq})
	if ready, _, err := runtime.pqWriteReady(ctx, sharedLedger, actors); err != nil || ready {
		t.Fatalf("shared readiness with a classic peer = %v %v", ready, err)
	}
	// fork returns a credential with a PQ head and a classic head of one value.
	fork := func(zone string, counter int64) (string, string, string) {
		t.Helper()
		root, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: zone, Kind: "token", Zone: zone,
			Consumer: "fixture-env", State: "active", RecipientActors: actors, Syncable: true}, []byte("value"))
		if err != nil {
			t.Fatal(err)
		}
		pqHead := pqRevision(self.identity.ActorID, counter, actors, root.RevisionID)
		pqHead.CredentialID, pqHead.Label, pqHead.Zone = root.CredentialID, zone, zone
		writePQRecord(t, runtime, pqHead, pq, self.key)
		if err := runtime.commitRecord(ctx, sharedLedger, pqHead, false); err != nil {
			t.Fatal(err)
		}
		classicHead, err := runtime.publish(ctx, sharedLedger, revisionSpec{CredentialID: root.CredentialID, Label: zone, Kind: "token", Zone: zone,
			Consumer: "fixture-env", State: "active", RecipientActors: actors, Syncable: true, Parents: []string{root.RevisionID}}, []byte("value"))
		if err != nil {
			t.Fatal(err)
		}
		return root.CredentialID, pqHead.RevisionID, classicHead.RevisionID
	}

	chosenPQ, chosenPQHead, _ := fork("choose-pq", 100)
	runKeys(t, runtime, "resolve", chosenPQ, "--choose", chosenPQHead)
	if head, recipients := soleHead(t, runtime, sharedLedger, chosenPQ); !slices.Equal(recipients, pq) {
		t.Fatalf("resolve --choose of a PQ revision = %v", recipients)
	} else {
		expectValue(t, runtime, sharedLedger, head, "value")
	}

	chosenClassic, pqHead, classicHead := fork("choose-classic", 101)
	runKeys(t, runtime, "resolve", chosenClassic, "--choose", classicHead)
	if _, recipients := soleHead(t, runtime, sharedLedger, chosenClassic); !slices.Equal(recipients, classic) {
		t.Fatalf("resolve --choose of a classic revision with a classic peer = %v", recipients)
	}
	runKeys(t, runtime, "rollback", chosenClassic, pqHead)
	if _, recipients := soleHead(t, runtime, sharedLedger, chosenClassic); !slices.Equal(recipients, pq) {
		t.Fatalf("rollback to a PQ revision = %v", recipients)
	}

	// Not every recipient has a PQ recipient: such a value is refused, not
	// re-encrypted classic.
	legacy, err := runtime.peer("legacy")
	if err != nil {
		t.Fatal(err)
	}
	spec := revisionSpec{CredentialID: chosenPQ, Label: "choose-pq", Kind: "token", Zone: "choose-pq", Consumer: "fixture-env", State: "active",
		RecipientActors: append(slices.Clone(actors), legacy.ActorID), Syncable: true, NewValue: true}
	head, _ := soleHead(t, runtime, sharedLedger, chosenPQ)
	spec.Parents, spec.ValueFrom = []string{head.RevisionID}, []string{chosenPQHead}
	if _, err := runtime.publish(ctx, sharedLedger, spec, []byte("value")); err == nil || !strings.Contains(err.Error(), "update that peer") {
		t.Fatalf("PQ value for a classic recipient = %v", err)
	}
}

// Successors of a post-quantum head need this host's PQ identity to be
// usable; otherwise they are refused with the blocked reason instead of being
// encrypted to a key this host no longer holds.
func TestPostQuantumSuccessorsNeedAUsableOwnIdentity(t *testing.T) {
	ctx := context.Background()
	conflict := func(t *testing.T, runtime *Runtime, self pqHost) {
		t.Helper()
		importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, self, testkit.SyntheticPQRecipient("lost"), self.key)))
		if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) == 0 {
			t.Fatalf("own identity not blocked: %v %v", problems, err)
		}
	}
	t.Run("rotate and rollback", func(t *testing.T) {
		runtime, self := pqLedgerFixture(t)
		peer := pqPeer(t, runtime, "host-peer", true)
		importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, peer.pq, peer.key)))
		if err := runtime.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
		runKeys(t, runtime, "add", "value", "--file", valueFile(t, "TOKEN=one\n"), "--consumer", "fixture-env", "--zone", "value")
		credentialID := credentialByLabel(t, runtime, sharedLedger, "value")
		first, recipients := soleHead(t, runtime, sharedLedger, credentialID)
		if !credential.IsPQRecordSet(recipients) {
			t.Fatalf("ready add = %v", recipients)
		}
		runKeys(t, runtime, "rotate", credentialID, "--file", valueFile(t, "TOKEN=two\n"))
		current, _ := soleHead(t, runtime, sharedLedger, credentialID)
		conflict(t, runtime, self)
		for _, arguments := range [][]string{
			{"rotate", credentialID, "--file", valueFile(t, "TOKEN=three\n")},
			{"rollback", credentialID, first.RevisionID},
		} {
			prepared, err := runtime.Prepare(ctx, "", arguments)
			if err == nil {
				err = prepared.Execute(ctx)
			}
			if err == nil || !strings.Contains(err.Error(), "post-quantum identity is blocked") {
				t.Fatalf("%s with a blocked identity = %v", arguments[0], err)
			}
			if head, _ := soleHead(t, runtime, sharedLedger, credentialID); head.RevisionID != current.RevisionID {
				t.Fatalf("%s published %s", arguments[0], head.RevisionID)
			}
		} // Removing a compromised peer only drops a recipient and still works.
		runtime.config.Dispatcher = "/bin/true"
		runKeys(t, runtime, "untrust", "@peer")
		head, recipients := soleHead(t, runtime, sharedLedger, credentialID)
		if head.RevisionID == current.RevisionID || slices.Contains(head.RecipientActors, peer.identity.ActorID) || !credential.IsPQRecordSet(recipients) {
			t.Fatalf("untrust with a blocked identity = %v %v", head.RecipientActors, recipients)
		}
		prepared, err := runtime.Prepare(ctx, "", []string{"rotate", credentialID, "--file", valueFile(t, "TOKEN=four\n")})
		if err == nil {
			err = prepared.Execute(ctx)
		}
		if err == nil || !strings.Contains(err.Error(), "post-quantum identity is blocked") {
			t.Fatalf("rotate after untrust with a blocked identity = %v", err)
		}
	})
	t.Run("untrust without the own key names the values it cannot re-encrypt", func(t *testing.T) {
		runtime, _ := pqLedgerFixture(t)
		peer := pqPeer(t, runtime, "host-peer", true)
		importPQ(t, runtime, pqBundleBytes(t, pqEntry(t, peer, peer.pq, peer.key)))
		if err := runtime.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
		runKeys(t, runtime, "add", "value", "--file", valueFile(t, "TOKEN=one\n"), "--consumer", "fixture-env", "--zone", "value")
		credentialID := credentialByLabel(t, runtime, sharedLedger, "value")
		current, recipients := soleHead(t, runtime, sharedLedger, credentialID)
		if !credential.IsPQRecordSet(recipients) {
			t.Fatalf("ready add = %v", recipients)
		}
		if err := os.Remove(runtime.agePQIdentity); err != nil {
			t.Fatal(err)
		}
		stderr := &strings.Builder{}
		runtime.config.Stderr = stderr
		runtime.config.Dispatcher = "/bin/true"
		runKeys(t, runtime, "untrust", "@peer")
		if !strings.Contains(stderr.String(), "[warn] this host cannot decrypt 1 credential(s), so each still lists "+peer.identity.ActorID+" as a recipient: "+credentialID) {
			t.Fatalf("untrust warning = %q", stderr.String())
		}
		if head, _ := soleHead(t, runtime, sharedLedger, credentialID); head.RevisionID != current.RevisionID {
			t.Fatalf("untrust without the key published %s", head.RevisionID)
		}
	})
	t.Run("setup", func(t *testing.T) {
		runtime, self := pqLedgerFixture(t)
		runtime.consumers[0].Format = "rsa-private-key-with-settings"
		runtime.consumers[0].Path = "fixture/connection.json"
		runtime.consumers[0].LegacyPath = "fixture/key.pem"
		runtime.consumerOwners["fixture-key"] = profile.Definition{Setup: &profile.Setup{SyncFields: true, Consumer: "fixture-key", Zone: "global",
			Fields: []profile.Field{{Name: "account_id", Kind: "numeric-string"}}}}
		if err := runtime.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
		id, err := runtime.add(ctx, addOptions{label: "fixture", kind: "file", zone: "global", consumer: "fixture-key", localOnly: true}, settingsPEM(t))
		if err != nil {
			t.Fatal(err)
		}
		head, recipients := soleHead(t, runtime, localLedger, id)
		if !credential.IsPQRecordSet(recipients) {
			t.Fatalf("local add = %v", recipients)
		}
		conflict(t, runtime, self)
		prepared, err := runtime.PrepareSetupCredential(ctx, SetupCredentialOptions{Consumer: "fixture-key", Zone: "global", Label: "fixture",
			Settings: map[string]any{"account_id": "42"}})
		if err == nil {
			err = prepared.Execute(ctx)
		}
		if err == nil || !strings.Contains(err.Error(), "post-quantum identity is blocked") {
			t.Fatalf("setup with a blocked identity = %v", err)
		}
		if after, _ := soleHead(t, runtime, localLedger, id); after.RevisionID != head.RevisionID {
			t.Fatalf("setup published %s", after.RevisionID)
		}
	})
}

// An updated classic host gets its PQ identity at its first write. A failed
// creation warns and the value is written classic; the next write retries.
func TestFirstWriteAfterUpdateCreatesThePostQuantumIdentity(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	real := runtime.ageKeygen + ".real"
	if err := os.Rename(runtime.ageKeygen, real); err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, runtime.ageKeygen, "#!/bin/sh\n[ \"$1\" = -pq ] && { echo 'no entropy' >&2; exit 1; }\nexec '"+real+"' \"$@\"\n", 0o700)
	stderr := &strings.Builder{}
	runtime.config.Stderr = stderr
	runKeys(t, runtime, "add", "value", "--file", valueFile(t, "TOKEN=one\n"), "--consumer", "fixture-env", "--zone", "value", "--local-only")
	credentialID := credentialByLabel(t, runtime, localLedger, "value")
	if _, recipients := soleHead(t, runtime, localLedger, credentialID); credential.IsPQRecordSet(recipients) {
		t.Fatalf("write without a PQ identity = %v", recipients)
	}
	if !strings.Contains(stderr.String(), "[warn] the post-quantum age identity was not created: generate post-quantum age identity") {
		t.Fatalf("creation failure warning = %q", stderr.String())
	}
	if pending, err := runtime.PQIdentityPending(); err != nil || !pending {
		t.Fatalf("pending after a failed creation = %v %v", pending, err)
	}
	if err := os.Rename(real, runtime.ageKeygen); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	runKeys(t, runtime, "rotate", credentialID, "--file", valueFile(t, "TOKEN=two\n"))
	if !strings.Contains(stderr.String(), "created the post-quantum age identity") {
		t.Fatalf("retry output = %q", stderr.String())
	}
	if pending, err := runtime.PQIdentityPending(); err != nil || pending {
		t.Fatalf("pending after the retry = %v %v", pending, err)
	}
	head, recipients := soleHead(t, runtime, localLedger, credentialID)
	if !credential.IsPQRecordSet(recipients) {
		t.Fatalf("write after the identity was created = %v", recipients)
	}
	expectValue(t, runtime, localLedger, head, "TOKEN=two\n")
}

// A passive host runs no sync of its own: the refresh a peer's sync calls
// gives it its PQ identity.
func TestPeerRefreshCreatesThePassiveHostsPostQuantumIdentity(t *testing.T) {
	ctx := context.Background()
	runtime, _ := pqLedgerFixture(t)
	if pending, err := runtime.PQIdentityPending(); err != nil || !pending {
		t.Fatalf("classic store pending = %v %v", pending, err)
	}
	prepared, err := runtime.Prepare(ctx, "_exchange", []string{"refresh"})
	if err == nil {
		err = prepared.Execute(ctx)
	}
	if err != nil {
		t.Fatalf("refresh = %v", err)
	}
	if pending, err := runtime.PQIdentityPending(); err != nil || pending {
		t.Fatalf("pending after a peer refresh = %v %v", pending, err)
	}
	if problems, err := runtime.InspectPQIdentity(ctx); err != nil || len(problems) != 0 {
		t.Fatalf("identity after a peer refresh = %v %v", problems, err)
	}
}
