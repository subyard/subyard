package credentialruntime

import (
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

func retiredFixture(t *testing.T, runtime *Runtime, actor string, revisions map[string]string) retiredActor {
	t.Helper()
	retired := retiredActor{SchemaVersion: 1, ActorID: actor, AgeRecipient: "age1" + strings.ReplaceAll(actor, "-", ""),
		SigningPublic: credentialFixturePublicKey, Revisions: revisions}
	if err := runtime.writeRetired(retired); err != nil {
		t.Fatal(err)
	}
	return retired
}

func TestRetiredBundleMergesUnknownAndRetiredActorsAndRefusesTrustedOnes(t *testing.T) {
	ctx := context.Background()
	local, self := pqLedgerFixture(t)
	remote, peer := pqLedgerFixture(t)
	if _, err := local.storePeer("remote", peer.identity, "local", "", "", true); err != nil {
		t.Fatal(err)
	}
	trusted := pqPeer(t, local, "host-trusted", true)
	retiredFixture(t, local, "host-both", map[string]string{"rev-local": digestOf("a")})

	retiredFixture(t, remote, "host-unknown", map[string]string{"rev-unknown": digestOf("b")})
	retiredFixture(t, remote, "host-both", map[string]string{"rev-remote": digestOf("c"), "rev-local": digestOf("d")})
	retiredFixture(t, remote, trusted.identity.ActorID, nil)
	retiredFixture(t, remote, self.identity.ActorID, nil)
	payload, err := remote.retiredBundlePayload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = local.importRetiredBundle(ctx, payload, peer.identity.ActorID)
	for _, want := range []string{
		`peer "remote" retired this host`,
		`actor host-trusted is retired on peer "remote" but trusted here as "trusted"; untrust @trusted here`,
		`retired actor host-both: 1 revisions have other digests on peer "remote" (first rev-local)`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("import refusals = %v, want %q", err, want)
		}
	}
	if _, found, _ := local.retiredKeys("host-unknown"); found {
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
	forged, _ := json.Marshal(bundle)
	if err := local.importRetiredBundle(ctx, forged, peer.identity.ActorID); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("forged bundle = %v", err)
	}

	for _, actor := range []string{trusted.identity.ActorID, self.identity.ActorID} {
		if err := os.Remove(remote.retiredPath(actor)); err != nil {
			t.Fatal(err)
		}
	}
	retiredFixture(t, remote, "host-both", map[string]string{"rev-remote": digestOf("c"), "rev-local": digestOf("a")})
	if payload, err = remote.retiredBundlePayload(ctx); err != nil {
		t.Fatal(err)
	}
	if err := local.importRetiredBundle(ctx, payload, peer.identity.ActorID); err != nil {
		t.Fatal(err)
	}
	for actor, revisions := range map[string][]string{"host-unknown": {"rev-unknown"}, "host-both": {"rev-local", "rev-remote"}} {
		keys, found, err := local.retiredKeys(actor)
		if err != nil || !found || !slices.Equal(slices.Sorted(maps.Keys(keys.revisions)), revisions) {
			t.Fatalf("%s after import = %v %v %v", actor, keys.revisions, found, err)
		}
	}

	// A live actor is never served as retired, even with a retired file kept.
	retiredFixture(t, local, trusted.identity.ActorID, nil)
	served, err := local.retiredBundlePayload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _, _, err := decodeRetiredBundle(served)
	if err != nil || slices.ContainsFunc(decoded.Actors, func(retired retiredActor) bool { return retired.ActorID == trusted.identity.ActorID }) {
		t.Fatalf("served retired actors = %v %v", decoded.Actors, err)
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
	if published, err := runtime.rekeyShared(ctx, removed.identity.ActorID, false); err != nil || published != 2 {
		t.Fatalf("rekey of two heads = %d %v", published, err)
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		t.Fatal(err)
	}
	for _, head := range credential.Heads(revisions, root.CredentialID) {
		if slices.Contains(head.RecipientActors, removed.identity.ActorID) {
			t.Fatalf("head %s keeps the removed recipient", head.RevisionID)
		}
	}

	retiredFixture(t, runtime, "host-retired", nil)
	spec.Parents, spec.State, spec.RecipientActors = nil, "revoked", []string{self.identity.ActorID, "host-retired"}
	spec.CredentialID = ""
	metadata, err := runtime.publish(ctx, sharedLedger, spec, nil)
	if err != nil || !slices.Equal(metadata.RecipientActors, []string{self.identity.ActorID}) {
		t.Fatalf("publish to a retired actor = %v %v", metadata.RecipientActors, err)
	}
}

func TestRepairRetiredRebuildsActorFromLocalLedger(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	key := filepath.Join(testkit.TempDir(t), "signing")
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", signingKeyComment, "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, output)
	}
	actor := actorOfSigningKey(strings.TrimSpace(string(mustRead(t, key+".pub"))))
	actors := compactSorted([]string{self.identity.ActorID, actor})
	revision := pqRevision(actor, 1, actors)
	path := writePQRecord(t, runtime, revision, compactSorted([]string{self.identity.AgeRecipient, "age1untrusted"}), key)
	if err := runtime.commitRecord(ctx, sharedLedger, revision); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err == nil || !strings.Contains(err.Error(), "yard keys repair-retired "+actor) {
		t.Fatalf("record of a lost actor = %v", err)
	}
	if _, err := runtime.Prepare(ctx, "", []string{"repair-retired", self.identity.ActorID}); err == nil || !strings.Contains(err.Error(), "nothing to repair") {
		t.Fatalf("repair of this host = %v", err)
	}

	prepared, err := runtime.Prepare(ctx, "", []string{"repair-retired", actor})
	if err != nil {
		t.Fatal(err)
	}
	if !prepared.Changed || !strings.Contains(strings.Join(prepared.Consequences, "\n"), "age=age1untrusted from ciphertext recipients") {
		t.Fatalf("repair plan = %#v", prepared.Consequences)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err != nil {
		t.Fatalf("repaired history = %v", err)
	}
	if again, err := runtime.Prepare(ctx, "", []string{"repair-retired", actor}); err != nil || again.Changed {
		t.Fatalf("repeated repair = %v %v", again.Changed, err)
	}

	// A signature key that does not derive the actor ID is refused.
	forged := pqRevision("host-0000000000000000", 1, []string{self.identity.ActorID, "host-0000000000000000"})
	forged.CredentialID = "cred-33333333333333333333333333333333"
	writePQRecord(t, runtime, forged, compactSorted([]string{self.identity.AgeRecipient, "age1a", "age1b"}), key)
	if _, err := runtime.planRetiredRepair(ctx, "host-0000000000000000"); err == nil || !strings.Contains(err.Error(), "does not belong to actor") {
		t.Fatalf("forged actor repair = %v", err)
	}
	if _, found, _ := runtime.retiredKeys("host-0000000000000000"); found {
		t.Fatal("refused repair wrote a retired file")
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
