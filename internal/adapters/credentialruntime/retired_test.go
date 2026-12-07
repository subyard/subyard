package credentialruntime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/testkit"
)

func digestOf(seed string) string { return strings.Repeat(seed[:1], 64) }

// derivedHost is an actor whose ID derives from its signing key, as Initialize makes it.
func derivedHost(t *testing.T) pqHost {
	t.Helper()
	key := filepath.Join(testkit.TempDir(t), "signing")
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "subyard-credentials-host", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, output)
	}
	public := strings.TrimSpace(string(mustRead(t, key+".pub")))
	actor := actorOfSigningKey(public)
	return pqHost{identity: Identity{SchemaVersion: 1, ActorID: actor, IdentityScope: "host",
		AgeRecipient: "age1" + strings.TrimPrefix(actor, "host-"), SigningPublic: public}, key: key, pq: testkit.SyntheticPQRecipient(actor)}
}

func retireHost(t *testing.T, runtime *Runtime, host pqHost, revisions map[string]string) {
	t.Helper()
	if err := runtime.writeRetired(retiredActor{SchemaVersion: 1, ActorID: host.identity.ActorID, AgeRecipient: host.identity.AgeRecipient,
		SigningPublic: host.identity.SigningPublic, Revisions: revisions}, nil); err != nil {
		t.Fatal(err)
	}
}

// storeStatement keeps host's own signed statement in runtime's store.
func storeStatement(t *testing.T, runtime *Runtime, host pqHost) {
	t.Helper()
	entry := pqEntry(t, host, host.pq, host.key)
	statement, _ := base64.StdEncoding.DecodeString(entry.Statement)
	signature, _ := base64.StdEncoding.DecodeString(entry.Signature)
	path := runtime.pqStatementPath(host.identity.ActorID)
	writeCredentialFile(t, path, string(statement), 0o600)
	writeCredentialFile(t, path+".sig", string(signature), 0o600)
}

func TestRetiredBundleMergesLateRevisionsAnchorsUnknownActorsAndRefusesTrustedOnes(t *testing.T) {
	ctx := context.Background()
	local, self := pqLedgerFixture(t)
	remote, peer := pqLedgerFixture(t)
	var warnings strings.Builder
	local.config.Stderr = &warnings
	if _, err := local.storePeer("remote", peer.identity, "local", "", "", true); err != nil {
		t.Fatal(err)
	}
	trusted := pqPeer(t, local, "host-trusted", true)
	both, unknown, unanchored, forged := derivedHost(t), derivedHost(t), derivedHost(t), pqPeer(t, remote, "host-forged", false)
	retireHost(t, local, both, map[string]string{"rev-local": digestOf("a")})

	retireHost(t, remote, both, map[string]string{"rev-remote": digestOf("c"), "rev-local": digestOf("d")})
	retireHost(t, remote, unknown, map[string]string{"rev-unknown": digestOf("b")})
	retireHost(t, remote, unanchored, nil)
	retireHost(t, remote, forged, nil)
	retireHost(t, remote, trusted, nil)
	retireHost(t, remote, self, nil)
	storeStatement(t, remote, unknown)
	storeStatement(t, remote, forged)
	payload, err := remote.retiredBundlePayload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = local.importRetiredBundle(ctx, payload, peer.identity.ActorID)
	for _, want := range []string{
		`peer "remote" retired this host`,
		`actor host-trusted is retired on peer "remote" but trusted here as "trusted"; untrust @trusted here`,
		"retired actor " + both.identity.ActorID + `: 1 revisions have other digests on peer "remote" (first rev-local)`,
		`retired actor host-forged of peer "remote": its statement signing key does not derive the actor ID`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("import refusals = %v, want %q", err, want)
		}
	}
	if _, found, _ := local.retiredKeys(unknown.identity.ActorID); found {
		t.Fatal("a refused bundle wrote an accepted entry")
	}

	if err := local.importRetiredBundle(ctx, payload, "host-other"); err == nil || !strings.Contains(err.Error(), "instead of the peer host-other") {
		t.Fatalf("bundle of another signer = %v", err)
	}
	var bundle retiredBundle
	if err := json.Unmarshal(payload, &bundle); err != nil {
		t.Fatal(err)
	}
	statement, _ := base64.StdEncoding.DecodeString(bundle.Statement)
	bundle.Statement = base64.StdEncoding.EncodeToString([]byte(strings.Replace(string(statement), "rev-unknown", "rev-forged0", 1)))
	tampered, _ := json.Marshal(bundle)
	if err := local.importRetiredBundle(ctx, tampered, peer.identity.ActorID); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("tampered bundle = %v", err)
	}
	if _, _, _, err := decodeRetiredBundle(bytes.Repeat([]byte(" "), retiredBundleLimit+1)); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized bundle = %v", err)
	}

	for _, actor := range []string{trusted.identity.ActorID, self.identity.ActorID, forged.identity.ActorID} {
		if err := os.Remove(remote.retiredPath(actor)); err != nil {
			t.Fatal(err)
		}
	}
	retireHost(t, remote, both, map[string]string{"rev-remote": digestOf("c"), "rev-local": digestOf("a")})
	if payload, err = remote.retiredBundlePayload(ctx); err != nil {
		t.Fatal(err)
	}
	if err := local.importRetiredBundle(ctx, payload, peer.identity.ActorID); err != nil {
		t.Fatal(err)
	}
	keys, found, err := local.retiredKeys(both.identity.ActorID)
	if err != nil || !found || !slices.Equal(slices.Sorted(maps.Keys(keys.revisions)), []string{"rev-local", "rev-remote"}) ||
		!slices.Equal(slices.Sorted(maps.Keys(keys.late)), []string{"rev-remote"}) {
		t.Fatalf("retired here after import = %v late %v %v %v", keys.revisions, keys.late, found, err)
	}
	keys, found, err = local.retiredKeys(unknown.identity.ActorID)
	if err != nil || !found || keys.SigningPublic != unknown.identity.SigningPublic || len(keys.late) != 0 {
		t.Fatalf("anchored unknown actor = %#v %v %v", keys, found, err)
	}
	if _, found, _ := local.retiredKeys(unanchored.identity.ActorID); found || !strings.Contains(warnings.String(), "no statement of its own anchors its keys") {
		t.Fatalf("unanchored actor stored=%v warnings=%s", found, warnings.String())
	}

	// A live actor is never served as retired, even with a retired file kept.
	retireHost(t, local, trusted, nil)
	served, err := local.retiredBundlePayload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _, _, err := decodeRetiredBundle(served)
	if err != nil || slices.ContainsFunc(decoded.Actors, func(entry retiredEntry) bool { return entry.ActorID == trusted.identity.ActorID }) {
		t.Fatalf("served retired actors = %v %v", decoded.Actors, err)
	}
}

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
	written := pqRevision(retired.identity.ActorID, 1, actors, root.RevisionID)
	written.CredentialID = root.CredentialID
	path := writePQRecord(t, runtime, written, compactSorted([]string{self.identity.AgeRecipient, retired.identity.AgeRecipient}), retired.key)
	if err := runtime.commitRecord(ctx, sharedLedger, written); err != nil {
		t.Fatal(err)
	}
	digest, err := recordDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	keys, _, _ := runtime.retiredKeys(retired.identity.ActorID)
	if err := runtime.writeRetired(retiredActor{SchemaVersion: 1, ActorID: retired.identity.ActorID, AgeRecipient: keys.AgeRecipient,
		SigningPublic: keys.SigningPublic, Revisions: keys.revisions}, map[string]string{written.RevisionID: digest}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err != nil {
		t.Fatalf("late revision does not verify: %v", err)
	}
	want := root.CredentialID + " carries revisions retired actor host-late wrote after its retirement here"
	if err := runtime.materializeCredential(ctx, sharedLedger, root.CredentialID, false); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("materialize late credential = %v", err)
	}
	if conflicts, err := runtime.reconcileShared(ctx); err != nil || !slices.Equal(conflicts, []string{root.CredentialID}) {
		t.Fatalf("late credential unresolved = %v %v", conflicts, err)
	}
	if published, err := runtime.rekeyShared(ctx, retired.identity.ActorID, false); err != nil || published != 0 {
		t.Fatalf("rekey of a late credential = %d %v", published, err)
	}

	prepared, err := runtime.Prepare(ctx, "", []string{"resolve", root.CredentialID, "--choose", written.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runtime.materializeCredential(ctx, sharedLedger, root.CredentialID, false); err != nil {
		t.Fatalf("materialize after resolve: %v", err)
	}
}

func TestRekeySharedCoversEveryHeadAndPublishDropsRetiredActors(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	removed := pqPeer(t, runtime, "host-removed", true)
	actors := []string{self.identity.ActorID, removed.identity.ActorID}
	spec := revisionSpec{Label: "fixture", Kind: "token", Zone: "qa", Consumer: "fixture-env", State: "active",
		RecipientActors: actors, Syncable: true}
	root, err := runtime.publish(ctx, sharedLedger, spec, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	spec.CredentialID, spec.Parents = root.CredentialID, []string{root.RevisionID}
	for _, value := range []string{"left", "right"} {
		if _, err := runtime.publish(ctx, sharedLedger, spec, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	// An untrust interrupted after removing the peer finishes on the next sync.
	enrolled, err := runtime.peer("removed")
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.preserveRetiredActor(ctx, enrolled); err != nil {
		t.Fatal(err)
	}
	marker := runtime.pendingRekeyPath(removed.identity.ActorID)
	writeCredentialFile(t, marker, "", 0o600)
	if err := runtime.removePeer("removed"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.resumeRekeys(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("finished re-encryption kept its marker: %v", err)
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		t.Fatal(err)
	}
	heads := credential.Heads(revisions, root.CredentialID)
	if len(heads) != 2 {
		t.Fatalf("re-encryption left %d heads", len(heads))
	}
	for _, head := range heads {
		if slices.Contains(head.RecipientActors, removed.identity.ActorID) {
			t.Fatalf("head %s keeps the removed recipient", head.RevisionID)
		}
	}

	gone := derivedHost(t)
	retireHost(t, runtime, gone, nil)
	spec.Parents, spec.State, spec.RecipientActors = nil, "revoked", []string{self.identity.ActorID, gone.identity.ActorID}
	spec.CredentialID = ""
	metadata, err := runtime.publish(ctx, sharedLedger, spec, nil)
	if err != nil || !slices.Equal(metadata.RecipientActors, []string{self.identity.ActorID}) {
		t.Fatalf("publish to a retired actor = %v %v", metadata.RecipientActors, err)
	}
}

func TestRepairRetiredRebuildsActorFromItsStatement(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	lost := derivedHost(t)
	actors := compactSorted([]string{self.identity.ActorID, lost.identity.ActorID})
	revision := pqRevision(lost.identity.ActorID, 1, actors)
	path := writePQRecord(t, runtime, revision, compactSorted([]string{self.identity.AgeRecipient, lost.identity.AgeRecipient}), lost.key)
	if err := runtime.commitRecord(ctx, sharedLedger, revision); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err == nil || !strings.Contains(err.Error(), "yard keys repair-retired "+lost.identity.ActorID) {
		t.Fatalf("record of a lost actor = %v", err)
	}
	if _, err := runtime.Prepare(ctx, "", []string{"repair-retired", self.identity.ActorID}); err == nil || !strings.Contains(err.Error(), "nothing to repair") {
		t.Fatalf("repair of this host = %v", err)
	}
	if _, err := runtime.Prepare(ctx, "", []string{"repair-retired", lost.identity.ActorID}); err == nil || !strings.Contains(err.Error(), "then untrust @<peer>") {
		t.Fatalf("repair without a statement = %v", err)
	}
	forged := pqPeer(t, runtime, "host-forged", false)
	storeStatement(t, runtime, forged)
	if _, err := runtime.Prepare(ctx, "", []string{"repair-retired", forged.identity.ActorID}); err == nil || !strings.Contains(err.Error(), "does not derive the actor ID") {
		t.Fatalf("repair from a statement of another key = %v", err)
	}

	storeStatement(t, runtime, lost)
	prepared, err := runtime.Prepare(ctx, "", []string{"repair-retired", lost.identity.ActorID})
	if err != nil {
		t.Fatal(err)
	}
	if !prepared.Changed || !strings.Contains(strings.Join(prepared.Consequences, "\n"), "age="+lost.identity.AgeRecipient) {
		t.Fatalf("repair plan = %#v", prepared.Consequences)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err != nil {
		t.Fatalf("repaired history = %v", err)
	}
	if again, err := runtime.Prepare(ctx, "", []string{"repair-retired", lost.identity.ActorID}); err != nil || again.Changed {
		t.Fatalf("repeated repair = %v %v", again.Changed, err)
	}

	// A revision of the actor that its stated key did not sign is refused.
	other := pqRevision(lost.identity.ActorID, 2, actors)
	other.CredentialID = "cred-33333333333333333333333333333333"
	writePQRecord(t, runtime, other, compactSorted([]string{self.identity.AgeRecipient, lost.identity.AgeRecipient}), self.key)
	if _, err := runtime.planRetiredRepair(ctx, lost.identity.ActorID); err == nil || !strings.Contains(err.Error(), other.RevisionID+" does not verify") {
		t.Fatalf("repair with a revision of another key = %v", err)
	}
}

func TestUntrustSkipsUntrustImportOnOlderPeers(t *testing.T) {
	ctx := context.Background()
	runtime, _ := pqLedgerFixture(t)
	var warnings strings.Builder
	runtime.config.Stderr = &warnings
	log := filepath.Join(testkit.TempDir(t), "calls")
	runtime.config.Dispatcher = filepath.Join(testkit.TempDir(t), "yard")
	writeCredentialFile(t, runtime.config.Dispatcher, "#!/bin/sh\necho \"$*\" >> '"+log+"'\ncase \"$*\" in *' retired') echo 'unknown keys exchange action \"retired\"' >&2; exit 1 ;; esac\n", 0o700)
	removed := pqPeer(t, runtime, "host-removed", true)
	pqPeer(t, runtime, "host-older", true)
	prepared, err := runtime.Prepare(ctx, "", []string{"untrust", "@removed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.String(), `peer "older" runs an older release; untrust @removed there after it is upgraded`) {
		t.Fatalf("older peer warning missing: %s", warnings.String())
	}
	if calls := string(mustRead(t, log)); strings.Contains(calls, "-Y older _keys-exchange untrust-import "+removed.identity.ActorID) {
		t.Fatalf("untrust-import sent to an older peer: %s", calls)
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
