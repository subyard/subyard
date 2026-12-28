package credentialruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestExclusiveConsumersAcceptAnAssignmentByStableYardID(t *testing.T) {
	const yardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	runtime.config.ContextID = yardID
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Exclusive, head.AuthorityHost, head.AssignmentEpoch = true, identity.ActorID, 1
	for assignment, reason := range map[string]string{
		identity.ActorID + "/" + yardID:                            "authority-local",
		runtime.currentYardID():                                    "authority-local",
		identity.ActorID + "/1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f": "not-assigned",
		identity.ActorID + "/another":                              "not-assigned",
	} {
		head.AssignedYard = assignment
		decision, err := credential.CheckExclusiveAccess(head, identity.ActorID, runtime.currentAssignment(head), false, 0, time.Now().Unix(), time.Hour)
		if err != nil || decision.Reason != reason {
			t.Errorf("%s: %+v, %v", assignment, decision, err)
		}
	}
}

// A yard with a stable ID gets exclusive credentials by ID, and keys sync
// republishes this host's assignments of the yard by name by ID, so they
// stay the yard's across a rename.
func TestExclusiveAssignmentsNameThisYardByStableID(t *testing.T) {
	const yardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	identity := self.identity
	runtime.config.Context, runtime.config.ContextID = "work", yardID
	path := filepath.Join(testkit.TempDir(t), "value")
	writeCredentialFile(t, path, "TOKEN=fixture\n", 0o600)
	prepared, err := runtime.Prepare(ctx, "", []string{"add", "added", "--file", path, "--consumer", "fixture-env", "--zone", "demo", "--exclusive"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	named, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "named", Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
		RecipientActors: []string{identity.ActorID}, Exclusive: true, Syncable: true, AuthorityHost: identity.ActorID,
		AssignedYard: identity.ActorID + "/work", AssignmentEpoch: 3}, []byte("TOKEN=named\n"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "other", Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
		RecipientActors: []string{identity.ActorID}, Exclusive: true, Syncable: true, AuthorityHost: identity.ActorID,
		AssignedYard: identity.ActorID + "/other", AssignmentEpoch: 1}, []byte("TOKEN=other\n"))
	if err != nil {
		t.Fatal(err)
	}
	sync, err := runtime.Prepare(ctx, "", []string{"sync"})
	if err != nil {
		t.Fatal(err)
	}
	// The operation plan takes its consequences from the steps; without active
	// peers the re-keyed assignment is the only step.
	if steps := domain.OperationStepConsequences(sync.Steps); !sync.Changed || len(sync.Steps) != 1 || sync.Binding == "" ||
		!strings.Contains(strings.Join(sync.Consequences, "\n"), named.CredentialID) || !strings.Contains(strings.Join(steps, "\n"), named.CredentialID) {
		t.Fatalf("sync plan = %+v", sync)
	}
	if err := domain.ValidateOperationSteps(sync.Steps); err != nil {
		t.Fatal(err)
	}
	if err := sync.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	all, err := runtime.allRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{named.CredentialID: identity.ActorID + "/" + yardID + "@4", other.CredentialID: identity.ActorID + "/other@1"}
	for _, id := range credentialIDs(all[sharedLedger]) {
		heads := credential.Heads(all[sharedLedger], id)
		if len(heads) != 1 {
			t.Fatalf("%s heads = %d", id, len(heads))
		}
		got := heads[0].AssignedYard + "@" + strconv.FormatInt(heads[0].AssignmentEpoch, 10)
		if expected, found := want[id]; found && got != expected || !found && got != identity.ActorID+"/"+yardID+"@1" {
			t.Errorf("%s (%s) = %s", id, heads[0].Label, got)
		}
	}
	again, err := runtime.Prepare(ctx, "", []string{"sync"})
	if err != nil || again.Changed {
		t.Fatalf("repeated sync = %+v, %v", again, err)
	}
}

// A yard rename keys this host's exclusive assignments of the yard by name by
// its stable ID before its commit point; a repeated call publishes nothing.
func TestKeyYardByIDAssignsTheYardsCredentialsByItsStableID(t *testing.T) {
	const yardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	actor := self.identity.ActorID
	runtime.config.Context = "work"
	publish := func(label, assignment string) domain.CredentialMetadata {
		t.Helper()
		head, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: label, Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
			RecipientActors: []string{actor}, Exclusive: true, Syncable: true, AuthorityHost: actor,
			AssignedYard: assignment, AssignmentEpoch: 3}, []byte("TOKEN="+label+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		return head
	}
	named, other := publish("named", actor+"/work"), publish("other", actor+"/other")
	want := map[string]string{named.CredentialID: actor + "/" + yardID + "@4", other.CredentialID: actor + "/other@3"}
	for range 2 {
		if err := runtime.KeyYardByID(ctx, "work", yardID); err != nil {
			t.Fatal(err)
		}
		all, err := runtime.allRecords(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for id, expected := range want {
			heads := credential.Heads(all[sharedLedger], id)
			if len(heads) != 1 || heads[0].AssignedYard+"@"+strconv.FormatInt(heads[0].AssignmentEpoch, 10) != expected {
				t.Fatalf("%s heads = %+v, want %s", id, heads, expected)
			}
		}
	}
	if err := runtime.KeyYardByID(ctx, "work", "a/b"); err == nil {
		t.Fatal("an invalid yard ID was accepted")
	}
}

// A controller's SSH credential peers follow an owner yard rename: only the
// peers at that destination that address the old yard move, and a repeated
// move changes nothing.
func TestMoveSSHPeerYardFollowsAnOwnerYardRename(t *testing.T) {
	runtime := credentialFixture(t)
	for _, peer := range []struct{ name, actor, destination, yard string }{
		{"vpn", "actor-vpn", "owner.example", "vpn"},
		{"other", "actor-other", "owner.example", "other"},
		{"elsewhere", "actor-elsewhere", "other.example", "vpn"},
	} {
		if _, err := runtime.storePeer(peer.name, credentialPeerIdentity(peer.actor), "ssh", peer.destination, peer.yard, false); err != nil {
			t.Fatal(err)
		}
	}
	if yards, err := runtime.SSHPeerYards("owner.example"); err != nil || !slices.Equal(yards, []string{"other", "vpn"}) {
		t.Fatalf("peer yards = %v, %v", yards, err)
	}
	for range 2 {
		if err := runtime.MoveSSHPeerYard(context.Background(), "owner.example", "vpn", "work"); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"vpn": "work", "other": "other", "elsewhere": "vpn"} {
			if peer, err := runtime.peer(name); err != nil || peer.OwnerYardName != want {
				t.Fatalf("peer %s yard = %q, want %q: %v", name, peer.OwnerYardName, want, err)
			}
		}
	}
}

// A yard rename publishes the next assignment revision before its commit
// point, so a payload that cannot be decrypted refuses before it.
func TestAssignedToYardPreflightsTheRenameRevision(t *testing.T) {
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Exclusive, head.AuthorityHost = true, identity.ActorID
	head.AssignedYard, head.AssignmentEpoch = runtime.currentYardID(), 1
	writeCredentialRecord(t, runtime, sharedLedger, head)
	_, yard, _ := strings.Cut(head.AssignedYard, "/")
	assigned, err := runtime.AssignedToYard(context.Background(), yard)
	if err != nil || len(assigned) != 1 || !strings.Contains(assigned[0].Refusal, "cannot be decrypted") {
		t.Fatalf("assigned = %+v, %v", assigned, err)
	}
}

// A rename refuses an assignment another host governs and names the way out: a
// deleted credential no longer counts, here or on its authority host.
func TestYardRenameIgnoresDeletedAssignments(t *testing.T) {
	ctx := context.Background()
	for _, authority := range []string{"", "host-other"} {
		runtime := credentialFixture(t)
		actor := installCredentialIdentity(t, runtime).ActorID
		runtime.config.Context = "work"
		head := credentialMetadata(firstNonEmpty(authority, actor)+"-000000000001-aaaaaaaa", firstNonEmpty(authority, actor), 1)
		head.Exclusive, head.AuthorityHost = true, head.ActorID
		head.AssignedYard, head.AssignmentEpoch = actor+"/work", 1
		writeCredentialRecord(t, runtime, sharedLedger, head)
		assigned, err := runtime.AssignedToYard(ctx, "work")
		if err != nil || len(assigned) != 1 || authority != "" && !strings.Contains(assigned[0].Refusal, "yard keys delete") {
			t.Fatalf("assigned = %+v, %v", assigned, err)
		}
		deleted := head
		deleted.RevisionID, deleted.ActorID, deleted.ActorCounter = actor+"-000000000002-bbbbbbbb", actor, 2
		deleted.State, deleted.Parents = "tombstone", []string{head.RevisionID}
		writeCredentialRecord(t, runtime, sharedLedger, deleted)
		if assigned, err := runtime.AssignedToYard(ctx, "work"); err != nil || len(assigned) != 0 {
			t.Fatalf("a deleted credential refuses the rename: %+v, %v", assigned, err)
		}
		if err := runtime.KeyYardByID(ctx, "work", "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"); err != nil {
			t.Fatal(err)
		}
		if _, current, err := runtime.singleHead(ctx, head.CredentialID); err != nil || current.RevisionID != deleted.RevisionID {
			t.Fatalf("the rename revived a deleted credential: %+v, %v", current, err)
		}
	}
}

// A move that an older release published but did not finish is an ordinary
// assignment, and its private record under moves/ is not read: the old yard loses
// the file. The new yard gets one, unless the consumer's profile was removed:
// then the value only stays in the ledger.
func TestUnfinishedMoveOfAnOlderReleaseIsApplied(t *testing.T) {
	for _, retired := range []bool{false, true} {
		t.Run(fmt.Sprintf("retired=%t", retired), func(t *testing.T) {
			ctx := context.Background()
			runtime, self := pqLedgerFixture(t)
			actor := self.identity.ActorID
			runtime.config.Context = "work"
			head, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "moved", Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
				RecipientActors: []string{actor}, Exclusive: true, Syncable: true, AuthorityHost: actor,
				AssignedYard: actor + "/work", AssignmentEpoch: 1}, []byte("TOKEN=moved\n"))
			if err != nil {
				t.Fatal(err)
			}
			runKeys(t, runtime, "materialize", "--all")
			file, err := runtime.ConsumerPath("fixture-env", "demo")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(file); err != nil {
				t.Fatal(err)
			}
			if err := runtime.withLock(ctx, func() error { return runtime.reassign(ctx, sharedLedger, head, actor+"/other") }); err != nil {
				t.Fatal(err)
			}
			writeCredentialFile(t, filepath.Join(runtime.config.Root, "moves", head.CredentialID+".json"), "{", 0o600)
			if retired {
				runtime.retiredConsumers, runtime.consumers = runtime.consumers, nil
				runtime.retiredOwners = map[string]string{"fixture-env": "removed-profile"}
			}

			runKeys(t, runtime, "sync")
			runKeys(t, runtime, "materialize", "--all")
			if _, err := os.Lstat(file); !os.IsNotExist(err) {
				t.Fatalf("the previous yard kept its file: %v", err)
			}
			if err := runtime.checkExclusive(ctx, "demo"); err == nil {
				t.Fatal("the previous yard passes the start guard")
			}
			runtime.config.Context = "other"
			runKeys(t, runtime, "materialize", "--all")
			content, err := os.ReadFile(file)
			if retired && !os.IsNotExist(err) || !retired && (err != nil || string(content) != "TOKEN=moved\n") {
				t.Fatalf("the assigned yard's file: %q %v", content, err)
			}
			_, current, err := runtime.singleHead(ctx, head.CredentialID)
			if err != nil {
				t.Fatal(err)
			}
			expectValue(t, runtime, sharedLedger, current, "TOKEN=moved\n")
		})
	}
}

// A yard that holds a credential of another authority host needs a recent
// exchange with that host, both to write the file and to pass the start guard.
func TestExclusiveCredentialNeedsAFreshAuthority(t *testing.T) {
	ctx := context.Background()
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	if _, err := runtime.storePeer("peer", credentialPeerIdentity("actor-peer"), "local", "", "", false); err != nil {
		t.Fatal(err)
	}
	head := credentialMetadata("actor-peer-000000000001-aaaaaaaa", "actor-peer", 1)
	head.Exclusive, head.AuthorityHost, head.AssignmentEpoch = true, "actor-peer", 1
	head.AssignedYard, head.RecipientActors = runtime.currentYardID(), []string{identity.ActorID, "actor-peer"}
	writeCredentialRecord(t, runtime, sharedLedger, head)
	if err := runtime.checkExclusive(ctx, head.Zone); err == nil || !strings.Contains(err.Error(), "is stale; sync keys") {
		t.Fatalf("guard without an exchange: %v", err)
	}
	if err := runtime.materializeAll(ctx, "", true); err == nil || !strings.Contains(err.Error(), "no fresh authority exchange") {
		t.Fatalf("materialize without an exchange: %v", err)
	}
	if err := runtime.writeState("peer", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := runtime.checkExclusive(ctx, head.Zone); err != nil {
		t.Fatal(err)
	}
}

// A deleted key leaves the file only to a live key that this host writes there;
// otherwise the deleted value would stay on disk.
func TestDeletedCredentialFileGoesUnlessALiveKeyOwnsIt(t *testing.T) {
	for name, item := range map[string]struct {
		change func(*Runtime, *domain.CredentialMetadata)
		kept   bool
	}{
		"live":          {func(*Runtime, *domain.CredentialMetadata) {}, true},
		"not recipient": {func(_ *Runtime, head *domain.CredentialMetadata) { head.RecipientActors = []string{"actor-other"} }, false},
		"removed profile": {func(runtime *Runtime, _ *domain.CredentialMetadata) {
			runtime.retiredConsumers, runtime.consumers = runtime.consumers, nil
			runtime.retiredOwners = map[string]string{"fixture-env": "removed-profile"}
		}, false},
		"same path in another zone": {func(runtime *Runtime, head *domain.CredentialMetadata) {
			runtime.consumers[0].Path, head.Zone = "mapped/all.env", "other"
		}, true},
		"other zone": {func(_ *Runtime, head *domain.CredentialMetadata) { head.Zone = "other" }, false},
		"another yard": {func(_ *Runtime, head *domain.CredentialMetadata) {
			head.Exclusive, head.AuthorityHost, head.AssignedYard, head.AssignmentEpoch = true, head.ActorID, head.ActorID+"/other", 1
		}, false},
		"untrusted authority": {func(runtime *Runtime, head *domain.CredentialMetadata) {
			head.Exclusive, head.AuthorityHost, head.AssignedYard, head.AssignmentEpoch = true, "actor-other", runtime.currentYardID(), 1
			head.ActorID, head.RevisionID = "actor-other", "actor-other-000000000002-bbbbbbbb"
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := credentialFixture(t)
			actor := installCredentialIdentity(t, runtime).ActorID
			deleted := credentialMetadata(actor+"-000000000001-aaaaaaaa", actor, 1)
			deleted.Consumer, deleted.Zone, deleted.State = "fixture-env", "demo", "tombstone"
			deleted.RecipientActors = []string{actor}
			live := deleted
			live.CredentialID, live.State = "cred-00000000000000000000000000000001", "active"
			live.RevisionID, live.ActorCounter = actor+"-000000000002-bbbbbbbb", 2
			item.change(runtime, &live)
			writeCredentialRecord(t, runtime, sharedLedger, deleted)
			writeCredentialRecord(t, runtime, sharedLedger, live)
			file, err := runtime.ConsumerPath("fixture-env", "demo")
			if err != nil {
				t.Fatal(err)
			}
			writeCredentialFile(t, file, "TOKEN=file\n", 0o600)
			if err := runtime.materializeCredential(context.Background(), sharedLedger, deleted.CredentialID, true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(file); (err == nil) != item.kept {
				t.Fatalf("file kept = %t, want %t", err == nil, item.kept)
			}
		})
	}
}

// A key assigned to another yard leaves the file to the live key of this yard.
func TestReassignedCredentialLeavesTheFileOfALiveKey(t *testing.T) {
	runtime := credentialFixture(t)
	actor := installCredentialIdentity(t, runtime).ActorID
	moved := credentialMetadata(actor+"-000000000001-aaaaaaaa", actor, 1)
	moved.Zone, moved.RecipientActors = "demo", []string{actor}
	live := moved
	live.CredentialID = "cred-00000000000000000000000000000001"
	live.RevisionID, live.ActorCounter = actor+"-000000000002-bbbbbbbb", 2
	moved.Exclusive, moved.AuthorityHost, moved.AssignedYard, moved.AssignmentEpoch = true, actor, actor+"/other", 1
	writeCredentialRecord(t, runtime, sharedLedger, moved)
	writeCredentialRecord(t, runtime, sharedLedger, live)
	file, err := runtime.ConsumerPath("fixture-env", "demo")
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, file, "TOKEN=file\n", 0o600)
	if err := runtime.materializeCredential(t.Context(), sharedLedger, moved.CredentialID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(file); err != nil {
		t.Fatal(err)
	}
}

// Deleting one of two keys for the same file leaves the other key's value there
// at once, not the deleted one.
func TestDeleteWritesTheRemainingKeysValue(t *testing.T) {
	ctx := context.Background()
	runtime, self := pqLedgerFixture(t)
	var ids []string
	add := func(value, id string) {
		t.Helper()
		head, err := runtime.publish(ctx, sharedLedger, revisionSpec{CredentialID: id, Label: value, Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
			RecipientActors: []string{self.identity.ActorID}, Syncable: true}, []byte("TOKEN="+value+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, head.CredentialID)
	}
	add("one", "")
	add("two", "")
	if err := runtime.materializeCredential(ctx, sharedLedger, ids[0], true); err != nil {
		t.Fatal(err)
	}
	runKeys(t, runtime, "delete", ids[0])
	file, err := runtime.ConsumerPath("fixture-env", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(file); err != nil || string(content) != "TOKEN=two\n" {
		t.Fatalf("file = %q, %v", content, err)
	}

	// A conflict of the remaining key leaves the file; the error names it.
	add("three", "")
	if err := runtime.materializeCredential(ctx, sharedLedger, ids[2], true); err != nil {
		t.Fatal(err)
	}
	add("other two", ids[1])
	prepared, err := runtime.Prepare(ctx, "", []string{"delete", ids[2]})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err == nil || !strings.Contains(err.Error(), file+" may still hold its value") {
		t.Fatalf("delete beside a conflict: %v", err)
	}
}

// Deleting a key without a file does not create the file of another key.
func TestDeleteCreatesNoFile(t *testing.T) {
	runtime, self := pqLedgerFixture(t)
	var first string
	for _, value := range []string{"one", "two"} {
		head, err := runtime.publish(t.Context(), sharedLedger, revisionSpec{Label: value, Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
			RecipientActors: []string{self.identity.ActorID}, Syncable: true}, []byte("TOKEN="+value+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if first == "" {
			first = head.CredentialID
		}
	}
	runKeys(t, runtime, "delete", first)
	file, err := runtime.ConsumerPath("fixture-env", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("file exists: %v", err)
	}
}

// Releases through 0.43.0 ask a move target for its stable ID and call the
// removed stop action on the old yard.
func TestExchangeAnswersOlderPeers(t *testing.T) {
	runtime := credentialFixture(t)
	var output bytes.Buffer
	runtime.config.ContextID, runtime.config.Stdout = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b", &output
	prepared, err := runtime.Prepare(t.Context(), "_exchange", []string{"yard-id"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(t.Context()); err != nil || output.String() != runtime.config.ContextID+"\n" {
		t.Fatalf("yard-id = %q, %v", output.String(), err)
	}
	if _, err := runtime.Prepare(t.Context(), "_exchange", []string{"stop-consumer", "fixture-env", "demo"}); err == nil || !strings.Contains(err.Error(), `"stop-consumer"`) {
		t.Fatalf("removed action: %v", err)
	}
}

// Yards of one host share the default consumer root. A yard leaves the file of
// a key assigned to another one alone, and only then.
func TestYardLeavesTheFileOfAnotherYardWithItsRoot(t *testing.T) {
	unreadable := errors.New("yard other: settings are unreadable")
	for name, item := range map[string]struct {
		change      func(*Runtime, *domain.CredentialMetadata)
		shares      bool
		sharesError error
		kept        bool
	}{
		"same root":    {shares: true, kept: true},
		"another root": {},
		"unknown":      {sharesError: unreadable, kept: true},
		"another host": {shares: true, change: func(_ *Runtime, head *domain.CredentialMetadata) { head.AssignedYard = "host-other/other" }},
		"removed profile": {shares: true, change: func(runtime *Runtime, _ *domain.CredentialMetadata) {
			runtime.retiredConsumers, runtime.consumers = runtime.consumers, nil
			runtime.retiredOwners = map[string]string{"fixture-env": "removed-profile"}
		}},
		"revoked": {shares: true, change: func(_ *Runtime, head *domain.CredentialMetadata) { head.State = "revoked" }},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := credentialFixture(t)
			actor := installCredentialIdentity(t, runtime).ActorID
			runtime.config.ConsumerRootYard = func(yard string) (string, error) {
				if yard != "other" {
					t.Errorf("asked for yard %q", yard)
				}
				if item.shares {
					return "other", nil
				}
				return "", item.sharesError
			}
			head := credentialMetadata(actor+"-000000000001-aaaaaaaa", actor, 1)
			head.Zone, head.RecipientActors = "demo", []string{actor}
			head.Exclusive, head.AuthorityHost, head.AssignedYard, head.AssignmentEpoch = true, actor, actor+"/other", 1
			if item.change != nil {
				item.change(runtime, &head)
			}
			writeCredentialRecord(t, runtime, sharedLedger, head)
			file, err := runtime.ConsumerPath("fixture-env", "demo")
			if err != nil {
				t.Fatal(err)
			}
			writeCredentialFile(t, file, "TOKEN=file\n", 0o600)
			var output bytes.Buffer
			runtime.config.Stderr = &output
			if err := runtime.materializeAll(t.Context(), "", true); !errors.Is(err, item.sharesError) {
				t.Fatal(err)
			}
			if warned := strings.Contains(output.String(), file) && strings.Contains(output.String(), unreadable.Error()); warned != (item.sharesError != nil) {
				t.Fatalf("a sync says %q", output.String())
			}
			if _, err := os.Lstat(file); (err == nil) != item.kept {
				t.Fatalf("file kept = %t, want %t", err == nil, item.kept)
			}
		})
	}
}

// The value of a key deleted here may stay in the file of another yard's key;
// delete names the yard that replaces it.
func TestDeleteNamesTheYardThatHoldsTheFile(t *testing.T) {
	ctx := t.Context()
	runtime, self := pqLedgerFixture(t)
	actor := self.identity.ActorID
	runtime.config.ConsumerRootYard = func(string) (string, error) { return "holder", nil }
	spec := revisionSpec{Label: "one", Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
		RecipientActors: []string{actor}, Syncable: true}
	deleted, err := runtime.publish(ctx, sharedLedger, spec, []byte("TOKEN=one\n"))
	if err != nil {
		t.Fatal(err)
	}
	runKeys(t, runtime, "materialize", "--all")
	spec.Label, spec.Exclusive, spec.AuthorityHost, spec.AssignedYard, spec.AssignmentEpoch = "two", true, actor, actor+"/0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b", 1
	if _, err := runtime.publish(ctx, sharedLedger, spec, []byte("TOKEN=two\n")); err != nil {
		t.Fatal(err)
	}
	file, err := runtime.ConsumerPath("fixture-env", "demo")
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := runtime.Prepare(ctx, "", []string{"delete", deleted.CredentialID})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); err == nil || !strings.Contains(err.Error(), file+" may still hold its value") ||
		!strings.Contains(err.Error(), "-Y holder keys materialize --all") {
		t.Fatalf("delete beside another yard's key: %v", err)
	}
	// The deleted key does not stop later commands.
	runKeys(t, runtime, "materialize", "--all")
	// A revoked key gave up its file before, so its deletion has nothing to report.
	revoked, err := runtime.publish(ctx, sharedLedger, revisionSpec{Label: "old", Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "revoked",
		RecipientActors: []string{actor}, Syncable: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	runKeys(t, runtime, "delete", revoked.CredentialID)
	if _, err := os.Lstat(file); err != nil {
		t.Fatal(err)
	}
}

// When it is unknown which yard uses one file, the other keys are still written.
func TestUnknownHolderDoesNotStopOtherKeys(t *testing.T) {
	ctx := t.Context()
	runtime, self := pqLedgerFixture(t)
	actor := self.identity.ActorID
	unreadable := errors.New("settings are unreadable")
	runtime.config.ConsumerRootYard = func(string) (string, error) { return "", unreadable }
	for _, spec := range []revisionSpec{
		{Zone: "demo", State: "tombstone"},
		{Zone: "demo", State: "active", Exclusive: true, AuthorityHost: actor, AssignedYard: actor + "/other", AssignmentEpoch: 1},
		{Zone: "unrelated", State: "active"},
	} {
		spec.Label, spec.Kind, spec.Consumer, spec.RecipientActors, spec.Syncable = "key", "token", "fixture-env", []string{actor}, true
		if _, err := runtime.publish(ctx, sharedLedger, spec, []byte("TOKEN=new\n")); err != nil {
			t.Fatal(err)
		}
	}
	kept, err := runtime.ConsumerPath("fixture-env", "demo")
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, kept, "TOKEN=kept\n", 0o600)
	prepared, err := runtime.Prepare(ctx, "", []string{"materialize", "--all"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(ctx); !errors.Is(err, unreadable) || !strings.Contains(err.Error(), kept) {
		t.Fatalf("materialize = %v", err)
	}
	unrelated, err := runtime.ConsumerPath("fixture-env", "unrelated")
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{kept: "TOKEN=kept\n", unrelated: "TOKEN=new\n"} {
		if content, err := os.ReadFile(file); err != nil || string(content) != want {
			t.Fatalf("%s = %q, %v", file, content, err)
		}
	}
}
