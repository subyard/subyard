package credentialruntime

import (
	"context"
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

// After a rollback from the release that assigns exclusive credentials by
// stable yard ID, moving one to the yard it is assigned to resumes instead of
// stopping its consumer and publishing another epoch, and a call to the
// assigned yard addresses it by name.
func TestMoveTreatsAnAssignmentByThisYardsIDAsThisYard(t *testing.T) {
	const yardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	runtime.config.Context, runtime.config.ContextID = "work", yardID
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Exclusive, head.AuthorityHost = true, identity.ActorID
	head.AssignedYard, head.AssignmentEpoch = identity.ActorID+"/"+yardID, 1
	writeCredentialRecord(t, runtime, sharedLedger, head)
	plan, err := runtime.planMove(context.Background(), head.CredentialID, "work")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.resume || plan.targetAssignment != head.AssignedYard {
		t.Fatalf("a move to the assigned yard is a handoff: %+v", plan)
	}

	log := filepath.Join(testkit.TempDir(t), "calls")
	dispatcher := filepath.Join(runtime.config.RepositoryRoot, "dispatcher")
	writeCredentialFile(t, dispatcher, "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+log+"\n", 0o700)
	runtime.config.Dispatcher = dispatcher
	if err := runtime.stopAssignedConsumer(context.Background(), head.AssignedYard, "fixture-env", "demo"); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || !strings.HasPrefix(string(calls), "-Y work _keys-exchange stop-consumer ") {
		t.Fatalf("calls = %q, %v", calls, err)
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

// A move target reports its stable ID through the exchange; a target whose
// release does not know the action, or that has no ID, is assigned by name.
func TestMoveTargetsReportTheirStableYardID(t *testing.T) {
	const targetID = "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f"
	runtime := credentialFixture(t)
	dispatcher := filepath.Join(runtime.config.RepositoryRoot, "dispatcher")
	writeCredentialFile(t, dispatcher, "#!/bin/sh\ncase \"$*\" in\n'-Y beta _keys-exchange yard-id') echo "+targetID+" ;;\n'-Y plain _keys-exchange yard-id') echo ;;\n'-Y junk _keys-exchange yard-id') echo junk ;;\n*) echo unknown action >&2; exit 2 ;;\nesac\n", 0o700)
	runtime.config.Dispatcher = dispatcher
	for name, want := range map[string]string{"beta": targetID, "plain": "", "junk": "", "older": ""} {
		if got := runtime.targetYardID(context.Background(), Target{Name: name, Transport: "local"}); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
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

// The file of a consumer belongs to the credential that took it over, whatever
// the order of the credential IDs: the deleted one no longer removes it.
func TestDeletedCredentialLeavesTheFileOfItsSuccessor(t *testing.T) {
	ctx := context.Background()
	runtime := credentialFixture(t)
	actor := installCredentialIdentity(t, runtime).ActorID
	deleted := credentialMetadata(actor+"-000000000001-aaaaaaaa", actor, 1)
	deleted.Consumer, deleted.Zone, deleted.State = "fixture-env", "demo", "tombstone"
	writeCredentialRecord(t, runtime, sharedLedger, deleted)
	file, err := runtime.ConsumerPath("fixture-env", "demo")
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, file, "TOKEN=new\n", 0o600)
	successor := deleted
	successor.CredentialID, successor.State = "cred-00000000000000000000000000000001", "active"
	successor.RevisionID, successor.ActorCounter = actor+"-000000000002-bbbbbbbb", 2
	writeCredentialRecord(t, runtime, sharedLedger, successor)
	if err := runtime.materializeCredential(ctx, sharedLedger, deleted.CredentialID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(file); err != nil {
		t.Fatalf("the deleted credential removed its successor's file: %v", err)
	}
}
