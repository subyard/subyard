package credentialruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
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
	if _, head, base, err := runtime.heldHead(ctx, root.CredentialID); err != nil || head.RevisionID != written.RevisionID ||
		base == nil || base.RevisionID != root.RevisionID {
		t.Fatalf("reconcile moved a late credential: %v %v %v", head.RevisionID, base, err)
	}

	rollback, err := runtime.Prepare(ctx, "", []string{"rollback", root.CredentialID, written.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	want = fmt.Sprintf("target %s was written by retired actor host-late after its retirement; rolling back makes it trusted", written.RevisionID)
	if !slices.Contains(rollback.Consequences, want) {
		t.Fatalf("rollback to a held revision = %v", rollback.Consequences)
	}
	if rollback, err = runtime.Prepare(ctx, "", []string{"rollback", root.CredentialID, root.RevisionID}); err != nil ||
		strings.Contains(strings.Join(rollback.Consequences, "\n"), "rolling back makes it trusted") {
		t.Fatalf("rollback to a trusted revision = %v %v", rollback.Consequences, err)
	}
	if count, credentials, err := runtime.heldRevisions(ctx, retired.identity.ActorID); err != nil || count != 1 ||
		!slices.Equal(credentials, []string{root.CredentialID}) {
		t.Fatalf("held revisions named by a new trust = %d %v %v", count, credentials, err)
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

// heldCredential publishes spec with value and lands a successor with
// lateValue that a retired peer wrote after its retirement, as a host still
// trusting it relays. With fromRoot false the retired peer wrote the root too.
func heldCredential(t *testing.T, runtime *Runtime, self pqHost, spec revisionSpec, value, lateValue []byte, fromRoot bool) (domain.CredentialMetadata, domain.CredentialMetadata) {
	t.Helper()
	ctx := context.Background()
	retired := pqPeer(t, runtime, "host-late", true)
	spec.RecipientActors = compactSorted([]string{self.identity.ActorID, retired.identity.ActorID})
	ages := compactSorted([]string{self.identity.AgeRecipient, retired.identity.AgeRecipient})
	var root domain.CredentialMetadata
	if fromRoot {
		published, err := runtime.publish(ctx, sharedLedger, spec, value)
		if err != nil {
			t.Fatal(err)
		}
		root = published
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
	if !fromRoot {
		root = pqRevision(retired.identity.ActorID, 1, spec.RecipientActors)
		root.CredentialID, root.Label, root.Kind, root.Zone, root.Consumer = "cred-33333333333333333333333333333333", spec.Label, spec.Kind, spec.Zone, spec.Consumer
		writePQValueAt(t, runtime.recordPath(sharedLedger, root.CredentialID, root.RevisionID), root, ages, retired.key, value)
		if err := runtime.commitRecord(ctx, sharedLedger, root); err != nil {
			t.Fatal(err)
		}
	}
	late := root
	late.RevisionID = fmt.Sprintf("%s-%012d-00000002", retired.identity.ActorID, 2)
	late.ActorID, late.ActorCounter, late.Parents = retired.identity.ActorID, 2, []string{root.RevisionID}
	late.Timestamp = root.Timestamp.Add(time.Second)
	writePQValueAt(t, runtime.recordPath(sharedLedger, late.CredentialID, late.RevisionID), late, ages, retired.key, lateValue)
	if err := runtime.commitRecord(ctx, sharedLedger, late); err != nil {
		t.Fatal(err)
	}
	return root, late
}

func TestHeldCredentialRefusesMoveReassignAndSetup(t *testing.T) {
	ctx := context.Background()
	const yardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	runtime, self := pqLedgerFixture(t)
	runtime.config.Context, runtime.config.ContextID = "work", yardID
	pqPeer(t, runtime, "host-target", true)
	root, late := heldCredential(t, runtime, self, revisionSpec{Label: "held", Kind: "token", Zone: "demo", Consumer: "fixture-env",
		State: "active", Exclusive: true, Syncable: true, AuthorityHost: self.identity.ActorID,
		AssignedYard: self.identity.ActorID + "/work", AssignmentEpoch: 1}, []byte("TOKEN=held\n"), []byte("TOKEN=late\n"), true)
	want := "carries a revision that retired actor host-late wrote"
	if _, err := runtime.Prepare(ctx, "", []string{"move", root.CredentialID, "@target"}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("move of a held credential = %v", err)
	}
	if named, err := runtime.nameAssignments(ctx); err != nil || len(named) != 0 {
		t.Fatalf("held credential captured for reassignment: %v %v", named, err)
	}
	if err := runtime.keyAssignmentsByID(ctx, []domain.CredentialMetadata{late}); err == nil {
		t.Fatal("held credential reassigned")
	}
	if err := runtime.checkExclusive(ctx, "demo"); err == nil || !strings.Contains(err.Error(), "unresolved heads") {
		t.Fatalf("exclusive check of a held credential = %v", err)
	}

	settings, self := pqLedgerFixture(t)
	settings.consumers[0].Format = "rsa-private-key-with-settings"
	settings.consumers[0].Path = "fixture/connection.json"
	settings.consumerOwners["fixture-key"] = profile.Definition{Setup: &profile.Setup{SyncFields: true, Consumer: "fixture-key", Zone: "global",
		Fields: []profile.Field{{Name: "account_id", Kind: "numeric-string"}, {Name: "installation_id", Kind: "positive-integer"}}}}
	heldCredential(t, settings, self, revisionSpec{Label: "fixture", Kind: "file", Zone: "global", Consumer: "fixture-key",
		State: "active", Syncable: true}, settingsPEM(t), settingsPEM(t), true)
	options := setupOptions("")
	options.Settings = map[string]any{"account_id": "42", "installation_id": int64(987)}
	if _, err := settings.PrepareSetupCredential(ctx, options); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("setup of a held credential = %v", err)
	}
}

func TestRotateOfHeldCredentialKeepsOnlyTrustedSettings(t *testing.T) {
	ctx := context.Background()
	for _, trustedBase := range []bool{true, false} {
		t.Run(fmt.Sprintf("trusted-base=%t", trustedBase), func(t *testing.T) {
			runtime, self := pqLedgerFixture(t)
			runtime.consumers[0].Format = "rsa-private-key-with-settings"
			runtime.consumers[0].Path = "fixture/connection.json"
			setup := &profile.Setup{SyncFields: true, Consumer: "fixture-key", Zone: "global",
				Fields: []profile.Field{{Name: "account_id", Kind: "numeric-string"}, {Name: "installation_id", Kind: "positive-integer"}}}
			runtime.consumerOwners["fixture-key"] = profile.Definition{Setup: setup}
			trusted, err := setup.EncodeCredentialSettings(map[string]any{"account_id": "42", "installation_id": int64(987)}, settingsPEM(t))
			if err != nil {
				t.Fatal(err)
			}
			// The retired peer's revision carries connection fields of its own.
			forged, err := setup.EncodeCredentialSettings(map[string]any{"account_id": "666", "installation_id": int64(1)}, settingsPEM(t))
			if err != nil {
				t.Fatal(err)
			}
			_, late := heldCredential(t, runtime, self, revisionSpec{Label: "fixture", Kind: "file", Zone: "global", Consumer: "fixture-key",
				State: "active", Syncable: true}, trusted, forged, trustedBase)
			replacement := filepath.Join(testkit.TempDir(t), "replacement.pem")
			testkit.WriteFile(t, replacement, settingsPEM(t), 0o600)
			rotation, err := runtime.prepareRotate(ctx, []string{late.CredentialID, "--file", replacement})
			if err != nil {
				t.Fatal(err)
			}
			err = rotation.Execute(ctx)
			if !trustedBase {
				if err == nil || !strings.Contains(err.Error(), "supply a complete bundle") {
					t.Fatalf("rotate without trusted fields = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, head, err := runtime.singleHead(ctx, late.CredentialID)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := runtime.decrypt(ctx, sharedLedger, head)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := setup.DecodeCredentialSettings(payload)
			if err != nil || bundle.Settings["account_id"] != "42" {
				t.Fatalf("rotated settings = %#v %v", bundle.Settings, err)
			}
		})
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
	digest, err := recordDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := func(host pqHost, actor string) retiredActor {
		return retiredActor{1, actor, host.identity.AgeRecipient, host.identity.SigningPublic, map[string]string{old.RevisionID: digest}}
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
	malformed := entry(retired, retired.identity.ActorID)
	malformed.Revisions = map[string]string{old.RevisionID: "not-a-digest"}
	if _, _, err := runtime.retiredImports("alpha", export(forged)); err == nil || !strings.Contains(err.Error(), "keys do not match its ID") {
		t.Fatalf("forged retired actor = %v", err)
	}
	if _, _, err := runtime.retiredImports("alpha", export(malformed)); err == nil || !strings.Contains(err.Error(), "malformed revision list") {
		t.Fatalf("malformed revision list = %v", err)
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
	payload, err := json.Marshal(retiredActor{1, retired.identity.ActorID, retired.identity.AgeRecipient, retired.identity.SigningPublic, nil})
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, runtime.retiredPath(retired.identity.ActorID), string(payload), 0o600)
	liveEntry := retiredActor{1, live.identity.ActorID, live.identity.AgeRecipient, live.identity.SigningPublic, nil}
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
