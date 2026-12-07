package credentialruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestUntrustReSignsHeadsTheRemovedActorWrote(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	runtime.config.Dispatcher = "/bin/true"
	removed := pqPeer(t, runtime, "host-removed", true)
	root, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "fixture", Kind: "token", Zone: "qa",
		Consumer: "fixture-env", State: "active", RecipientActors: []string{self.identity.ActorID}, Syncable: true}, []byte("TOKEN=root\n"))
	if err != nil {
		t.Fatal(err)
	}
	// The removed actor's head already excludes it, so no recipient changes.
	written := root
	written.RevisionID = "host-removed-000000000001-00000001"
	written.ActorID, written.ActorCounter, written.Parents = removed.identity.ActorID, 1, []string{root.RevisionID}
	written.Timestamp = root.Timestamp.Add(time.Second)
	writePQValueAt(t, runtime.recordPath(sharedLedger, written.CredentialID, written.RevisionID), written,
		[]string{self.identity.AgeRecipient}, removed.key, []byte("TOKEN=written\n"))
	if err := runtime.commitRecord(ctx, sharedLedger, written); err != nil {
		t.Fatal(err)
	}
	prepared, err := runtime.Prepare(ctx, "", []string{"untrust", "@removed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	_, head, err := runtime.singleHead(ctx, root.CredentialID)
	if err != nil || head.ActorID != self.identity.ActorID || !slices.Equal(head.Parents, []string{written.RevisionID}) {
		t.Fatalf("head after untrust = %+v %v", head, err)
	}
	value, err := runtime.decrypt(ctx, sharedLedger, head)
	if err != nil || string(value) != "TOKEN=written\n" {
		t.Fatalf("re-signed value = %q %v", value, err)
	}
	if _, found, err := runtime.retiredKeys(removed.identity.ActorID); err != nil || !found {
		t.Fatalf("retired keys = %v %v", found, err)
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

// derivedHost is an actor whose ID derives from its signing key, as Initialize makes it.
func derivedHost(t *testing.T) pqHost {
	t.Helper()
	key := filepath.Join(testkit.TempDir(t), "signing")
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "subyard-credentials-host", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, output)
	}
	public := strings.TrimSpace(string(mustRead(t, key+".pub")))
	digest := sha256.Sum256([]byte(public + "\n"))
	actor := "host-" + hex.EncodeToString(digest[:8])
	return pqHost{identity: Identity{SchemaVersion: 1, ActorID: actor, IdentityScope: "host",
		AgeRecipient: "age1" + strings.TrimPrefix(actor, "host-"), SigningPublic: public}, key: key, pq: testkit.SyntheticPQRecipient(actor)}
}

func TestTrustImportsRetiredActorsOfTheEnrolledPeer(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	retired, other := derivedHost(t), derivedHost(t)
	old := pqRevision(retired.identity.ActorID, 1, []string{self.identity.ActorID, retired.identity.ActorID})
	path := writePQRecord(t, runtime, old, compactSorted([]string{self.identity.AgeRecipient, retired.identity.AgeRecipient}), retired.key)
	entry := func(host pqHost, actor string) retiredActor {
		return retiredActor{1, actor, host.identity.AgeRecipient, host.identity.SigningPublic}
	}
	export := func(entries ...retiredActor) []byte {
		payload, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}

	// A forged entry names an actor with another actor's key.
	forged := entry(other, retired.identity.ActorID)
	if _, _, err := runtime.retiredImports("alpha", export(forged)); err == nil || !strings.Contains(err.Error(), "keys do not match its ID") {
		t.Fatalf("forged retired actor = %v", err)
	}
	duplicate := entry(retired, retired.identity.ActorID)
	if _, _, err := runtime.retiredImports("alpha", export(duplicate, duplicate)); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("duplicate retired actor = %v", err)
	}
	if _, _, err := runtime.retiredImports("alpha", append(export(duplicate), []byte(" []")...)); err == nil || !strings.Contains(err.Error(), "trailing data") {
		t.Fatalf("retired actors with trailing data = %v", err)
	}
	// An actor trusted here keeps its live keys; one retired here with other keys conflicts.
	live := derivedHost(t)
	if _, err := runtime.storePeer("live", live.identity, "local", "", "", false); err != nil {
		t.Fatal(err)
	}
	conflict := entry(retired, retired.identity.ActorID)
	conflict.AgeRecipient = "age1other"
	payload, err := json.Marshal(retiredActor{1, retired.identity.ActorID, retired.identity.AgeRecipient, retired.identity.SigningPublic})
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, runtime.retiredPath(retired.identity.ActorID), string(payload), 0o600)
	liveEntry := retiredActor{1, live.identity.ActorID, live.identity.AgeRecipient, live.identity.SigningPublic}
	if _, _, err = runtime.retiredImports("alpha", export(conflict, liveEntry)); err == nil || !strings.Contains(err.Error(), "retired here with other keys") {
		t.Fatalf("conflicting retired actor = %v", err)
	}
	if imports, kept, err := runtime.retiredImports("alpha", export(liveEntry)); err != nil || len(imports) != 0 || !slices.Equal(kept, []string{live.identity.ActorID}) {
		t.Fatalf("retired actor trusted here = %v %v %v", imports, kept, err)
	}
	if err := os.Remove(runtime.retiredPath(retired.identity.ActorID)); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err == nil {
		t.Fatal("record of an unknown actor verified")
	}

	imports, _, err := runtime.retiredImports("alpha", export(entry(retired, retired.identity.ActorID)))
	if err != nil || len(imports) != 1 {
		t.Fatalf("retired imports = %v %v", imports, err)
	}
	if err := runtime.writeRetiredImports(imports); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err != nil {
		t.Fatalf("imported retired history does not verify: %v", err)
	}
	if again, _, err := runtime.retiredImports("alpha", export(entry(retired, retired.identity.ActorID))); err != nil || len(again) != 0 {
		t.Fatalf("retired actor known here imported again: %v %v", again, err)
	}
}
