package credentialruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestLateRetiredRevisionsVerifyButStayUnresolvedUntilResolved(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	retired := pqPeer(t, runtime, "host-late", true)
	actors := compactSorted([]string{self.identity.ActorID, retired.identity.ActorID})
	root, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "fixture", Kind: "token", Zone: "qa",
		Consumer: "fixture-env", State: "active", RecipientActors: actors, Syncable: true}, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := runtime.peer("late")
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.preserveRetiredActor(ctx, enrolled); err != nil {
		t.Fatal(err)
	}
	if err := runtime.removePeer("late"); err != nil {
		t.Fatal(err)
	}
	// A host that has not untrusted the actor yet relays its new revision.
	written := pqRevision(retired.identity.ActorID, 1, actors, root.RevisionID)
	written.CredentialID = root.CredentialID
	path := writePQRecord(t, runtime, written, compactSorted([]string{self.identity.AgeRecipient, retired.identity.AgeRecipient}), retired.key)
	if err := runtime.commitRecord(ctx, sharedLedger, written); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err != nil {
		t.Fatalf("late revision does not verify by key: %v", err)
	}
	want := root.CredentialID + " carries a revision that retired actor host-late wrote"
	if err := runtime.materializeCredential(ctx, sharedLedger, root.CredentialID, false); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("materialize late credential = %v", err)
	}
	if conflicts, err := runtime.reconcileShared(ctx); err != nil || !slices.Equal(conflicts, []string{root.CredentialID}) {
		t.Fatalf("late credential unresolved = %v %v", conflicts, err)
	}
	if _, head, err := runtime.singleHead(ctx, root.CredentialID); err != nil || head.RevisionID != written.RevisionID {
		t.Fatalf("reconcile moved a late credential: %v %v", head.RevisionID, err)
	}

	prepared, err := runtime.Prepare(ctx, "", []string{"resolve", root.CredentialID, "--choose", written.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	_, resolved, err := runtime.singleHead(ctx, root.CredentialID)
	if err != nil || resolved.ActorID != self.identity.ActorID || slices.Contains(resolved.RecipientActors, retired.identity.ActorID) {
		t.Fatalf("resolved head = %+v %v", resolved, err)
	}
	if err := runtime.materializeCredential(ctx, sharedLedger, root.CredentialID, false); err != nil {
		t.Fatalf("materialize after resolve: %v", err)
	}
}

func TestRefreshVerifiesPushedHistoryBeforeFastForward(t *testing.T) {
	ctx := context.Background()
	runtime, _ := pqLedgerFixture(t)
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
	writeCredentialFile(t, filepath.Join(clone, "unsigned.txt"), "pushed\n", 0o600)
	git("-C", clone, "add", "unsigned.txt")
	git("-C", clone, "commit", "-q", "-m", "unsigned push")
	git("-C", clone, "push", "-q", "origin", "main")
	if err := runtime.refreshShared(ctx); err == nil || !strings.Contains(err.Error(), "without an allowed SSH signature") {
		t.Fatalf("refresh of an unsigned push = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(runtime.shared, "unsigned.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified push reached the checkout: %v", err)
	}
}
