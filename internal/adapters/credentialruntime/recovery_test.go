package credentialruntime

import (
	"testing"

	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

// recoveryFixture is a host with one credential and the command that rotates
// it to a new value.
type recoveryFixture struct {
	runtime      *Runtime
	credentialID string
	rotate       []string
}

func newRecoveryFixture(t *testing.T) recoveryFixture {
	t.Helper()
	runtime, self := pqLedgerFixture(t)
	head, err := runtime.publish(t.Context(), sharedLedger, revisionSpec{
		Label: "fixture", Kind: "token", Zone: "qa", Consumer: "fixture-env", State: "active",
		RecipientActors: []string{self.identity.ActorID}, Syncable: true,
	}, []byte("TOKEN=first\n"))
	if err != nil {
		t.Fatal(err)
	}
	return recoveryFixture{runtime: runtime, credentialID: head.CredentialID,
		rotate: []string{"rotate", head.CredentialID, "--file", valueFile(t, "TOKEN=second\n")}}
}

type recoverySignature struct {
	Value     string
	Committed bool
	// Leftovers is what the checkout holds outside the ledger.
	Leftovers string
}

// signature reads the credential's current value as commands see it.
func (fixture recoveryFixture) signature(t *testing.T) recoverySignature {
	t.Helper()
	head, _ := soleHead(t, fixture.runtime, sharedLedger, fixture.credentialID)
	payload, err := fixture.runtime.decrypt(t.Context(), sharedLedger, head)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := fixture.runtime.committedRevisions(t.Context(), sharedLedger)
	if err != nil {
		t.Fatal(err)
	}
	return recoverySignature{Value: string(payload), Committed: committed[head.RevisionID],
		Leftovers: testLedgerGit(t, fixture.runtime, fixture.runtime.shared, "status", "--porcelain", "--untracked-files=all")}
}

// TestInterruptedWriteIsNeverCurrent cuts a rotate at every step of its
// ledger write. Commands see only committed revisions, and the rerun clears
// what the cut left outside the ledger and writes the value.
func TestInterruptedWriteIsNeverCurrent(t *testing.T) {
	want := recoverySignature{Value: "TOKEN=second\n", Committed: true}
	interrupt.Sweep(t, interrupt.Case[recoveryFixture]{
		Setup: newRecoveryFixture,
		Run: func(t *testing.T, fixture recoveryFixture, in *interrupt.Injector) interrupt.Outcome {
			prepared, err := fixture.runtime.Prepare(t.Context(), "", fixture.rotate)
			if err != nil {
				t.Fatal(err)
			}
			fixture.runtime.writeFault = in.Hook("ledger")
			defer func() { fixture.runtime.writeFault = nil }()
			return interrupt.Outcome{Err: prepared.Execute(t.Context())}
		},
		Resume: func(t *testing.T, fixture recoveryFixture) interrupt.Outcome {
			runKeys(t, fixture.runtime, fixture.rotate...)
			return interrupt.Outcome{}
		},
		Signature: func(t *testing.T, fixture recoveryFixture) any { return fixture.signature(t) },
		Completed: func(t *testing.T, fixture recoveryFixture, outcome interrupt.Outcome) {
			if got := fixture.signature(t); outcome.Err != nil || got != want {
				t.Fatalf("rotate = %v with %+v, want %+v", outcome.Err, got, want)
			}
		},
		Interrupted: func(t *testing.T, fixture recoveryFixture, point interrupt.Point, outcome interrupt.Outcome) {
			if outcome.Err == nil {
				t.Fatalf("rotate cut at %s reported success", point)
			}
			if got := fixture.signature(t); !got.Committed {
				t.Fatalf("rotate cut at %s left an uncommitted current revision: %+v", point, got)
			}
		},
		Resumed:   func(*testing.T, recoveryFixture, interrupt.Point, interrupt.Outcome) {},
		Require:   []string{"record-written", "signed", "staged", "committed"},
		MinPoints: 4,
	})
}

// An older release could commit a successor of a revision it left outside
// the ledger. Commands count that revision, and the next write completes it.
func TestWriteCompletesAnUncommittedParent(t *testing.T) {
	fixture := newRecoveryFixture(t)
	runKeys(t, fixture.runtime, fixture.rotate...)
	parent, _ := soleHead(t, fixture.runtime, sharedLedger, fixture.credentialID)
	runKeys(t, fixture.runtime, "rotate", fixture.credentialID, "--file", valueFile(t, "TOKEN=third\n"))
	path := "records/" + fixture.credentialID + "/" + parent.RevisionID + ".json"
	testLedgerGit(t, fixture.runtime, fixture.runtime.shared, "rm", "-q", "--cached", "--", path, path+".sig")
	testLedgerCommit(t, fixture.runtime, fixture.runtime.shared, "older release left the parent out")

	if got := fixture.signature(t); got.Value != "TOKEN=third\n" {
		t.Fatalf("successor of an uncommitted parent = %+v", got)
	}
	runKeys(t, fixture.runtime, "rotate", fixture.credentialID, "--file", valueFile(t, "TOKEN=fourth\n"))
	committed, err := fixture.runtime.committedRevisions(t.Context(), sharedLedger)
	if err != nil || !committed[parent.RevisionID] {
		t.Fatalf("the write did not complete the uncommitted parent: %v", err)
	}
	if got := fixture.signature(t); got != (recoverySignature{Value: "TOKEN=fourth\n", Committed: true}) {
		t.Fatalf("write after completing the parent left %+v", got)
	}
}
