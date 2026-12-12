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

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestRetiredActorCountsUntilItsRetirement(t *testing.T) {
	for _, action := range []string{"untrust", "untrust-import"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			runtime, self := pqLedgerFixture(t)
			runtime.config.Dispatcher = "/bin/true"
			removed := pqPeer(t, runtime, "host-removed", true)
			root, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "fixture", Kind: "token", Zone: "qa",
				Consumer: "fixture-env", State: "active", RecipientActors: []string{self.identity.ActorID}, Syncable: true}, []byte("TOKEN=root\n"))
			if err != nil {
				t.Fatal(err)
			}
			write := func(metadata domain.CredentialMetadata, recipients []string, value string) {
				t.Helper()
				writePQValueAt(t, runtime.recordPath(sharedLedger, metadata.CredentialID, metadata.RevisionID), metadata,
					recipients, removed.key, []byte(value))
				if err := runtime.commitRecord(ctx, sharedLedger, metadata, true); err != nil {
					t.Fatal(err)
				}
			}
			// The removed actor's successor already excludes it, so no recipient changes.
			written := root
			written.RevisionID = "host-removed-000000000001-00000001"
			written.ActorID, written.ActorCounter, written.Parents = removed.identity.ActorID, 1, []string{root.RevisionID}
			written.Timestamp = root.Timestamp.Add(time.Second)
			write(written, []string{self.identity.AgeRecipient}, "TOKEN=written\n")
			// A credential only the removed actor created.
			only := pqRevision(removed.identity.ActorID, 2, compactSorted([]string{self.identity.ActorID, removed.identity.ActorID}))
			only.CredentialID = "cred-44444444444444444444444444444444"
			write(only, compactSorted([]string{self.identity.AgeRecipient, removed.identity.AgeRecipient}), "TOKEN=only\n")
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
			// Revisions in the ledger at retirement keep counting without a re-sign;
			// only the initiator re-encrypts the head that still names the actor.
			_, head, err := runtime.singleHead(ctx, root.CredentialID)
			if err != nil || head.RevisionID != written.RevisionID {
				t.Fatalf("head after %s = %+v %v", action, head, err)
			}
			if value, err := runtime.decrypt(ctx, sharedLedger, head); err != nil || string(value) != "TOKEN=written\n" {
				t.Fatalf("value after %s = %q %v", action, value, err)
			}
			_, head, err = runtime.singleHead(ctx, only.CredentialID)
			rekeyed := action == "untrust"
			if err != nil || rekeyed != (head.RevisionID != only.RevisionID) ||
				rekeyed && (!slices.Equal(head.Parents, []string{only.RevisionID}) || slices.Contains(head.RecipientActors, removed.identity.ActorID)) {
				t.Fatalf("credential only the removed actor created after %s = %+v %v", action, head, err)
			}
			if value, err := runtime.decrypt(ctx, sharedLedger, head); err != nil || string(value) != "TOKEN=only\n" {
				t.Fatalf("value after %s = %q %v", action, value, err)
			}
			if keys, found, err := runtime.retiredKeys(removed.identity.ActorID); err != nil || !found || keys.retiredAt == "" {
				t.Fatalf("retired keys = %+v %v %v", keys, found, err)
			}
			// A revision the removed actor writes afterwards is ignored, also as a rollback target.
			late := written
			late.RevisionID, late.ActorCounter, late.Parents = "host-removed-000000000003-00000003", 3, []string{written.RevisionID}
			write(late, []string{self.identity.AgeRecipient}, "TOKEN=late\n")
			if _, err := runtime.Prepare(ctx, "", []string{"rollback", root.CredentialID, late.RevisionID}); err == nil ||
				!strings.Contains(err.Error(), "is ignored here") {
				t.Fatalf("rollback to an ignored revision = %v", err)
			}
		})
	}
}

func TestUntrustKeepsAConflictWithTheRemovedActorVisible(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	runtime.config.Dispatcher = "/bin/true"
	removed := pqPeer(t, runtime, "host-removed", true)
	root, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "fixture", Kind: "token", Zone: "qa",
		Consumer: "fixture-env", State: "active", RecipientActors: []string{self.identity.ActorID}, Syncable: true}, []byte("TOKEN=root\n"))
	if err != nil {
		t.Fatal(err)
	}
	spec := specFromMetadata(root)
	spec.Parents = []string{root.RevisionID}
	own, err := runtime.publish(ctx, sharedLedger, spec, []byte("TOKEN=own\n"))
	if err != nil {
		t.Fatal(err)
	}
	theirs := root
	theirs.RevisionID = "host-removed-000000000001-00000001"
	theirs.ActorID, theirs.ActorCounter, theirs.Parents = removed.identity.ActorID, 1, []string{root.RevisionID}
	writePQValueAt(t, runtime.recordPath(sharedLedger, theirs.CredentialID, theirs.RevisionID), theirs,
		[]string{self.identity.AgeRecipient}, removed.key, []byte("TOKEN=theirs\n"))
	if err := runtime.commitRecord(ctx, sharedLedger, theirs, true); err != nil {
		t.Fatal(err)
	}
	prepared, err := runtime.Prepare(ctx, "", []string{"untrust", "@removed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, heads, err := runtime.credentialHeads(ctx, root.CredentialID)
	if err != nil || !slices.Equal(headIDs(heads), compactSorted([]string{own.RevisionID, theirs.RevisionID})) {
		t.Fatalf("heads after untrust = %+v %v", heads, err)
	}
	late := theirs
	late.RevisionID, late.ActorCounter, late.Parents = "host-removed-000000000002-00000002", 2, []string{theirs.RevisionID}
	writePQValueAt(t, runtime.recordPath(sharedLedger, late.CredentialID, late.RevisionID), late,
		[]string{self.identity.AgeRecipient}, removed.key, []byte("TOKEN=late\n"))
	if err := runtime.commitRecord(ctx, sharedLedger, late, true); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Prepare(ctx, "", []string{"resolve", root.CredentialID, "--choose", late.RevisionID}); err == nil ||
		!strings.Contains(err.Error(), "is ignored here") {
		t.Fatalf("resolve to an ignored revision = %v", err)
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
	if err := runtime.commitRecord(ctx, sharedLedger, old, true); err != nil {
		t.Fatal(err)
	}
	at := ledgerHead(t, runtime)
	entry := func(host pqHost, actor string) retiredActor {
		return retiredActor{retiredSchema, actor, host.identity.AgeRecipient, host.identity.SigningPublic, at}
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
	for name, change := range map[string]func(*retiredActor){
		"schema":    func(entry *retiredActor) { entry.SchemaVersion = 1 },
		"missing":   func(entry *retiredActor) { entry.RetiredAt = "" },
		"malformed": func(entry *retiredActor) { entry.RetiredAt = "not-a-commit" },
	} {
		malformed := entry(retired, retired.identity.ActorID)
		change(&malformed)
		if _, _, err := runtime.retiredImports("alpha", export(malformed)); err == nil || !strings.Contains(err.Error(), "malformed retired entry") {
			t.Fatalf("%s retired entry = %v", name, err)
		}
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
	payload, err := json.Marshal(entry(retired, retired.identity.ActorID))
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, runtime.retiredPath(retired.identity.ActorID), string(payload), 0o600)
	liveEntry := entry(live, live.identity.ActorID)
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

	// The exporter's retirement commit is not in this history yet: the actor's
	// revisions verify by key but count only once that commit arrives.
	unknown := entry(retired, retired.identity.ActorID)
	unknown.RetiredAt = strings.Repeat("f", 40)
	imports, _, err := runtime.retiredImports("alpha", export(unknown))
	if err != nil || len(imports) != 1 {
		t.Fatalf("retired imports = %v %v", imports, err)
	}
	if err := runtime.writeRetiredImports(imports); err != nil {
		t.Fatal(err)
	}
	if err := runtime.verifyRecord(ctx, runtime.shared, path); err != nil {
		t.Fatalf("imported retired history does not verify: %v", err)
	}
	counted := func() bool {
		t.Helper()
		revisions, err := runtime.records(ctx, sharedLedger)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(revisions, func(revision domain.CredentialMetadata) bool { return revision.RevisionID == old.RevisionID })
	}
	if counted() {
		t.Fatal("revision counted before the retirement commit is known")
	}
	if err := runtime.writeRetired(entry(retired, retired.identity.ActorID)); err != nil {
		t.Fatal(err)
	}
	if !counted() {
		t.Fatal("revision in the retirement commit not counted")
	}
	if again, _, err := runtime.retiredImports("alpha", export(entry(retired, retired.identity.ActorID))); err != nil || len(again) != 0 {
		t.Fatalf("retired actor known here imported again: %v %v", again, err)
	}
}

func ledgerHead(t *testing.T, runtime *Runtime) string {
	t.Helper()
	head, err := runtime.gitRun(context.Background(), runtime.shared, "rev-parse", "main")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(head))
}
