package credentialruntime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

// moveFixture is an authority host with an exclusive credential assigned to
// a yard of peer beta (its default yard "beta" or a second yard "second") or
// to its own yard, and an enrolled peer gamma to move it to. The yards answer
// through a dispatcher that serves each peer's bare ledger, reports gamma's
// stable ID while the file gamma.id exists, and records every call and the
// ledger head each yard refreshed with.
type moveFixture struct {
	runtime      *Runtime
	credentialID string
	root         string
	bare         map[string]string
}

func newMoveFixture(t *testing.T, holder string) moveFixture {
	t.Helper()
	runtime, self := pqLedgerFixture(t)
	beta := pqPeer(t, runtime, "host-beta", true)
	gamma := pqPeer(t, runtime, "host-gamma", true)
	assigned := beta.identity.ActorID + "/" + holder
	if holder == "own" {
		assigned = runtime.ownKey()
	}
	head, err := runtime.publish(t.Context(), sharedLedger, revisionSpec{
		Label: "fixture", Kind: "token", Zone: "qa", Consumer: "fixture-env", State: "active",
		RecipientActors: []string{self.identity.ActorID, beta.identity.ActorID, gamma.identity.ActorID},
		Exclusive:       true, Syncable: true, AuthorityHost: self.identity.ActorID,
		AssignedYard: assigned, AssignmentEpoch: 1,
	}, []byte("TOKEN=synthetic\n"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := moveFixture{runtime: runtime, credentialID: head.CredentialID, root: testkit.TempDir(t), bare: map[string]string{}}
	cases := ""
	for _, peer := range []string{"beta", "gamma"} {
		fixture.bare[peer] = filepath.Join(fixture.root, peer+".git")
		testLedgerGit(t, runtime, "", "clone", "-q", "--bare", runtime.sharedBare, fixture.bare[peer])
		cases += "    '" + peer + " bare-path') printf '%s\\n' " + shellquote.Word(fixture.bare[peer]) + " ;;\n" +
			"    '" + peer + " refresh') git -C " + shellquote.Word(fixture.bare[peer]) + " rev-parse main >" +
			shellquote.Word(filepath.Join(fixture.root, peer+".refreshed")) + " ;;\n"
	}
	fixture.bare["second"] = fixture.bare["beta"]
	cases += "    'second refresh') git -C " + shellquote.Word(fixture.bare["beta"]) + " rev-parse main >" +
		shellquote.Word(filepath.Join(fixture.root, "second.refreshed")) + " ;;\n" +
		"    'gamma yard-id') cat " + shellquote.Word(filepath.Join(fixture.root, "gamma.id")) + " ;;\n" +
		"    'work yard-id') cat " + shellquote.Word(filepath.Join(fixture.root, "work.id")) + " ;;\n" +
		"    'work refresh') git -C " + shellquote.Word(runtime.sharedBare) + " rev-parse main >" +
		shellquote.Word(filepath.Join(fixture.root, "work.refreshed")) + " ;;\n" +
		"    'renamed yard-id') cat " + shellquote.Word(filepath.Join(fixture.root, "work.id")) + " ;;\n" +
		"    'renamed refresh') ;;\n"
	// work is a sibling yard on the authority's host; renamed is work after a
	// rename.
	runtime.config.Resolve = func(_ context.Context, name string) (Target, error) {
		if name != "work" && name != "renamed" {
			return Target{}, errors.New("unknown fixture target")
		}
		return Target{Name: name, Transport: "local"}, nil
	}
	runtime.config.Dispatcher = filepath.Join(fixture.root, "yard")
	testkit.WriteFile(t, runtime.config.Dispatcher, []byte(`#!/bin/sh
set -eu
name=default
if [ "$1" = -Y ]; then name=$2; shift 2; fi
call="$name $2"
printf '%s\n' "$call" >> `+shellquote.Word(filepath.Join(fixture.root, "calls"))+`
case "$call" in
`+cases+`    *' pq-statements') printf '%s\n' '{"schemaVersion":1,"statements":[]}' ;;
    *' pq-statements-import'|*' stop-consumer') ;;
    *) exit 2 ;;
esac
`), 0o700)
	return fixture
}

// move prepares a move to gamma and executes it with fault on every call to
// another yard; it first clears the call log.
func (fixture moveFixture) move(t *testing.T, fault func(string) error) error {
	t.Helper()
	return fixture.moveTo(t, "gamma", fault)
}

func (fixture moveFixture) moveTo(t *testing.T, target string, fault func(string) error) error {
	t.Helper()
	if err := os.Remove(filepath.Join(fixture.root, "calls")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	prepared, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@" + target})
	if err != nil {
		t.Fatal(err)
	}
	fixture.runtime.fault = fault
	defer func() { fixture.runtime.fault = nil }()
	return prepared.Execute(t.Context())
}

type moveSignature struct {
	Assignment string
	Epoch      int64
	// Refreshed names the peers whose last refresh saw the current head.
	Refreshed []string
}

func (fixture moveFixture) signature(t *testing.T) moveSignature {
	t.Helper()
	_, head, err := fixture.runtime.singleHead(t.Context(), fixture.credentialID)
	if err != nil {
		t.Fatal(err)
	}
	signature := moveSignature{Assignment: head.AssignedYard, Epoch: head.AssignmentEpoch}
	record := "records/" + fixture.credentialID + "/" + head.RevisionID + ".json"
	for _, peer := range []string{"beta", "second", "gamma"} {
		refreshed, err := os.ReadFile(filepath.Join(fixture.root, peer+".refreshed"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err == nil {
			if _, err := fixture.runtime.gitRun(t.Context(), fixture.bare[peer], "cat-file", "-e",
				strings.TrimSpace(string(refreshed))+":"+record); err == nil {
				signature.Refreshed = append(signature.Refreshed, peer)
			}
		}
	}
	return signature
}

// TestMoveRetryRevokesOldAssignment cuts a move from beta to gamma at every
// call to another yard and every step of the ledger write. A cut call fails
// like an unreachable yard: the authority records the failed sync attempt and
// returns, which is the error path a lost connection takes too. A write cut
// before its commit leaves its record outside the ledger, as a crash does.
// Every retry must sync and refresh beta with the new assignment before it
// reports success.
func TestMoveRetryRevokesOldAssignment(t *testing.T) {
	interrupt.Sweep(t, interrupt.Case[moveFixture]{
		Setup: func(t *testing.T) moveFixture { return newMoveFixture(t, "beta") },
		Run: func(t *testing.T, fixture moveFixture, in *interrupt.Injector) interrupt.Outcome {
			fixture.runtime.writeFault = in.Hook("ledger")
			defer func() { fixture.runtime.writeFault = nil }()
			return interrupt.Outcome{Err: fixture.move(t, in.Hook("peer"))}
		},
		Resume: func(t *testing.T, fixture moveFixture) interrupt.Outcome {
			return interrupt.Outcome{Err: fixture.move(t, nil)}
		},
		Signature: func(t *testing.T, fixture moveFixture) any { return fixture.signature(t) },
		Completed: func(t *testing.T, fixture moveFixture, outcome interrupt.Outcome) {
			want := moveSignature{Assignment: "host-gamma/gamma", Epoch: 2, Refreshed: []string{"beta", "gamma"}}
			if got := fixture.signature(t); outcome.Err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("move = %v with %+v, want success with %+v", outcome.Err, got, want)
			}
		},
		Interrupted: func(t *testing.T, _ moveFixture, point interrupt.Point, outcome interrupt.Outcome) {
			if outcome.Err == nil {
				t.Fatalf("move cut at %s reported success", point)
			}
			if message := outcome.Err.Error(); strings.Contains(message, "handoff was published") &&
				!strings.Contains(message, "rerun keys move") {
				t.Errorf("move cut at %s gave no retry guidance: %v", point, outcome.Err)
			}
		},
		Resumed: func(t *testing.T, _ moveFixture, point interrupt.Point, outcome interrupt.Outcome) {
			if outcome.Err != nil {
				t.Fatalf("move retried after a cut at %s: %v", point, outcome.Err)
			}
		},
		Repeated: func(t *testing.T, _ moveFixture, point interrupt.Point, outcome interrupt.Outcome) {
			if outcome.Err != nil {
				t.Fatalf("repeated move after %s: %v", point, outcome.Err)
			}
		},
		Require: []string{"beta stop-consumer", "signed", "staged", "beta bare-path", "beta refresh", "gamma bare-path", "gamma refresh"},
	})
}

func TestMoveRetryFailsWhileOldHostIsUnreachable(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	unreachable := func(call string) error {
		if strings.HasPrefix(call, "beta ") && call != "beta stop-consumer" {
			return errors.New("connection refused")
		}
		return nil
	}
	for attempt := range 3 {
		if err := fixture.move(t, unreachable); err == nil || !strings.Contains(err.Error(), "rerun keys move") {
			t.Fatalf("move attempt %d with the old host unreachable = %v, want a failure to rerun", attempt+1, err)
		}
	}
	if err := fixture.move(t, nil); err != nil {
		t.Fatalf("move after the old host returned: %v", err)
	}
	if got := fixture.signature(t); !slices.Equal(got.Refreshed, []string{"beta", "gamma"}) {
		t.Fatalf("move after the old host returned left %+v", got)
	}
}

// A publish whose commit failed leaves the new assignment only in the
// checkout. Peers receive the ledger, so the rerun rolls it back and moves
// again instead of resuming a handoff no holder received.
func TestMoveRerunAfterUncommittedAssignmentMovesAgain(t *testing.T) {
	for _, holder := range []string{"beta", "own"} {
		t.Run(holder, func(t *testing.T) {
			fixture := newMoveFixture(t, holder)
			git := fixture.runtime.git
			fixture.runtime.git = filepath.Join(fixture.root, "git")
			testkit.WriteFile(t, fixture.runtime.git, []byte(`#!/bin/sh
case "$*" in
    *" commit -S -m Record "*) echo 'fixture commit cut' >&2; exit 1 ;;
esac
exec git "$@"
`), 0o700)
			if err := fixture.move(t, nil); err == nil || strings.Contains(err.Error(), "handoff was published") {
				t.Fatalf("move with a failed commit = %v, want a failure before the handoff", err)
			}
			fixture.runtime.git = git
			if err := fixture.move(t, nil); err != nil {
				t.Fatalf("rerun after an uncommitted assignment: %v", err)
			}
			if got := fixture.signature(t); got.Assignment != "host-gamma/gamma" || got.Epoch != 2 {
				t.Fatalf("rerun after an uncommitted assignment left %+v", got)
			}
			if changes := testLedgerGit(t, fixture.runtime, fixture.runtime.shared, "status", "--porcelain", "--untracked-files=all"); changes != "" {
				t.Fatalf("rerun kept the uncommitted assignment: %s", changes)
			}
		})
	}
}

// A hung old yard blocks only the move: other writes go on while it stops
// the consumer, and a change they make refuses the publish.
func TestMoveDoesNotHoldTheLedgerWhileTheOldConsumerStops(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	started, release := filepath.Join(fixture.root, "stop-started"), filepath.Join(fixture.root, "stop-release")
	dispatcher := fixture.runtime.config.Dispatcher
	fixture.runtime.config.Dispatcher = filepath.Join(fixture.root, "hanging-yard")
	testkit.WriteFile(t, fixture.runtime.config.Dispatcher, []byte(`#!/bin/sh
case "$*" in
    *stop-consumer*)
        : > `+shellquote.Word(started)+`
        i=0
        while [ ! -e `+shellquote.Word(release)+` ] && [ "$i" -lt 1200 ]; do sleep 0.05; i=$((i + 1)); done ;;
esac
exec `+shellquote.Word(dispatcher)+` "$@"
`), 0o700)
	moved := make(chan error, 1)
	go func() { moved <- fixture.move(t, nil) }()
	for i := 0; ; i++ {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if i == 1200 {
			t.Fatal("the move never stopped the old consumer")
		}
		time.Sleep(50 * time.Millisecond)
	}
	runKeys(t, fixture.runtime, "rotate", fixture.credentialID, "--file", valueFile(t, "TOKEN=rotated\n"))
	testkit.WriteFile(t, release, nil, 0o600)
	if err := <-moved; !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("move after a concurrent rotate = %v, want a stale plan", err)
	}
	if got := fixture.signature(t); got.Assignment != "host-beta/beta" || got.Epoch != 1 {
		t.Fatalf("refused move published %+v", got)
	}
}

func TestMoveRetryRefusesUntrustedPreviousHost(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	if err := fixture.move(t, func(call string) error {
		if call == "beta bare-path" {
			return errors.New("connection refused")
		}
		return nil
	}); err == nil {
		t.Fatal("interrupted move reported success")
	}
	if err := fixture.runtime.removePeer("beta"); err != nil {
		t.Fatal(err)
	}
	_, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@gamma"})
	if err == nil || !strings.Contains(err.Error(), "host-beta/beta") ||
		!strings.Contains(err.Error(), "remove "+fixture.runtime.pendingMovePath(fixture.credentialID)) {
		t.Fatalf("rerun with the previous host untrusted = %v, want a plan refusal naming it and the record", err)
	}
}

const (
	ownYardID   = "00000000-0000-4000-8000-000000000001"
	gammaYardID = "00000000-0000-4000-8000-000000000002"
	otherYardID = "00000000-0000-4000-8000-000000000003"
)

func TestCompareYard(t *testing.T) {
	runtime := credentialFixture(t)
	installCredentialIdentity(t, runtime)
	runtime.config.ContextID = ownYardID
	self := runtime.actorID()
	known := yardRef{actor: "host-g", name: "gamma", id: gammaYardID, idKnown: true}
	unknown := yardRef{actor: "host-g", name: "gamma"}
	sibling := yardRef{actor: self, name: "work"}
	this := yardRef{actor: self, name: "default", id: ownYardID, idKnown: true}
	for _, tt := range []struct {
		assignment string
		yard       yardRef
		want       yardMatch
	}{
		{"host-g/gamma", known, sameYard},
		{"host-g/" + gammaYardID, known, sameYard},
		{"host-g/" + otherYardID, known, otherYard},
		{"host-g/delta", known, otherYard},
		{"host-b/gamma", known, otherYard},
		{"host-g/gamma", unknown, sameYard},
		{"host-g/" + gammaYardID, unknown, unknownYard},
		{"host-g/delta", unknown, otherYard},
		{self + "/" + ownYardID, sibling, otherYard},
		{self + "/default", sibling, otherYard},
		{self + "/" + otherYardID, sibling, unknownYard},
		{self + "/" + ownYardID, this, sameYard},
		{self + "/default", this, sameYard},
		{self + "/" + otherYardID, this, otherYard},
	} {
		if got := runtime.compareYard(tt.assignment, tt.yard); got != tt.want {
			t.Errorf("compareYard(%s, %+v) = %d, want %d", tt.assignment, tt.yard, got, tt.want)
		}
	}
}

// interruptAfterPublish runs a move that publishes and then cannot reach
// beta's host.
func (fixture moveFixture) interruptAfterPublish(t *testing.T) {
	t.Helper()
	if err := fixture.move(t, func(call string) error {
		if call == "beta bare-path" {
			return errors.New("connection refused")
		}
		return nil
	}); err == nil || !strings.Contains(err.Error(), "rerun keys move") {
		t.Fatalf("move interrupted after publishing = %v, want a failure to rerun", err)
	}
}

// The yard that held the credential is not the yard a host sync refreshes:
// the move fails until that yard itself refreshed.
func TestMoveRefreshesThePreviousYard(t *testing.T) {
	fixture := newMoveFixture(t, "second")
	secondDown := func(call string) error {
		if call == "second refresh" {
			return errors.New("connection refused")
		}
		return nil
	}
	for attempt := range 2 {
		if err := fixture.move(t, secondDown); err == nil || !strings.Contains(err.Error(), "rerun keys move") {
			t.Fatalf("move attempt %d while the previous yard cannot refresh = %v, want a failure to rerun", attempt+1, err)
		}
		if got := fixture.signature(t); !slices.Contains(got.Refreshed, "beta") || slices.Contains(got.Refreshed, "second") {
			t.Fatalf("move attempt %d left %+v, want beta's host synced and the second yard not refreshed", attempt+1, got)
		}
	}
	if err := fixture.move(t, nil); err != nil {
		t.Fatalf("move after the previous yard returned: %v", err)
	}
	if got := fixture.signature(t); !slices.Equal(got.Refreshed, []string{"beta", "second", "gamma"}) {
		t.Fatalf("move after the previous yard returned left %+v", got)
	}
}

// The target may report its stable ID on one attempt and not on another.
func TestMoveRetryWhenTargetIDLookupChanges(t *testing.T) {
	const id = "0123abcd-0123-4abc-8def-0123456789ab"
	t.Run("name then ID", func(t *testing.T) {
		fixture := newMoveFixture(t, "beta")
		fixture.interruptAfterPublish(t)
		testkit.WriteFile(t, filepath.Join(fixture.root, "gamma.id"), []byte(id+"\n"), 0o600)
		if err := fixture.move(t, nil); err != nil {
			t.Fatalf("rerun once the target reports its ID: %v", err)
		}
		want := moveSignature{Assignment: "host-gamma/gamma", Epoch: 2, Refreshed: []string{"beta", "gamma"}}
		if got := fixture.signature(t); !reflect.DeepEqual(got, want) {
			t.Fatalf("rerun once the target reports its ID left %+v, want %+v", got, want)
		}
	})
	t.Run("ID then none", func(t *testing.T) {
		fixture := newMoveFixture(t, "beta")
		testkit.WriteFile(t, filepath.Join(fixture.root, "gamma.id"), []byte(id+"\n"), 0o600)
		fixture.interruptAfterPublish(t)
		if err := os.Remove(filepath.Join(fixture.root, "gamma.id")); err != nil {
			t.Fatal(err)
		}
		_, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@gamma"})
		if err == nil || !strings.Contains(err.Error(), "did not report its ID") {
			t.Fatalf("rerun while the target hides its ID = %v, want a refusal before publishing", err)
		}
		if got := fixture.signature(t); got.Assignment != "host-gamma/"+id || got.Epoch != 2 {
			t.Fatalf("refused rerun changed the assignment to %+v", got)
		}
	})
}

// A failure to update this host's own consumer after publishing still says
// how to finish.
func TestMoveLocalMaterializationFailureGuidesRerun(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	destination, _, err := fixture.runtime.consumerPath("fixture-env", "qa")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(destination, "blocker"), []byte("x"), 0o600)
	for _, attempt := range []string{"first run", "rerun"} {
		if err := fixture.move(t, nil); err == nil || !strings.Contains(err.Error(), "handoff was published") ||
			!strings.Contains(err.Error(), "rerun keys move") {
			t.Fatalf("%s with a blocked local consumer = %v, want published-handoff guidance", attempt, err)
		}
	}
	if err := os.RemoveAll(destination); err != nil {
		t.Fatal(err)
	}
	if err := fixture.move(t, nil); err != nil {
		t.Fatalf("rerun after the local consumer was cleared: %v", err)
	}
}

func TestMovePreflightReportsEveryRefusal(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	fixture.interruptAfterPublish(t)
	if err := fixture.runtime.removePeer("beta"); err != nil {
		t.Fatal(err)
	}
	fixture.runtime.consumers = nil
	_, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@gamma"})
	if err == nil || !strings.Contains(err.Error(), "host-beta/beta") || !strings.Contains(err.Error(), "consumer") {
		t.Fatalf("preflight = %v, want both the consumer and the previous host refusals", err)
	}
}

// After keys sync re-keyed the target to its stable ID, a rerun refuses
// while the target does not report that ID.
func TestMoveRetryRefusesWhileRekeyedTargetHidesItsID(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	fixture.interruptMoveToWork(t)
	_, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@work"})
	if err == nil || !strings.Contains(err.Error(), "did not report its ID") {
		t.Fatalf("rerun while work hides its ID = %v, want a refusal", err)
	}
}

// A target that cannot receive the move does not hide the previous host's refusal.
func TestMovePreflightReportsTargetAndPreviousHostRefusals(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	_, head, err := fixture.runtime.singleHead(t.Context(), fixture.credentialID)
	if err != nil {
		t.Fatal(err)
	}
	spec := specFromMetadata(head)
	spec.Parents = []string{head.RevisionID}
	spec.RecipientActors = slices.DeleteFunc(slices.Clone(head.RecipientActors), func(actor string) bool { return actor == "host-gamma" })
	spec.AssignedYard, spec.AssignmentEpoch = "host-gamma/gamma", 2
	if err := fixture.runtime.writePendingMove(pendingMove{CredentialID: fixture.credentialID, Epoch: 2, Previous: "host-beta/beta"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.runtime.publish(t.Context(), sharedLedger, spec, []byte("TOKEN=synthetic\n")); err != nil {
		t.Fatal(err)
	}
	if err := fixture.runtime.removePeer("beta"); err != nil {
		t.Fatal(err)
	}
	_, err = fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@gamma"})
	if err == nil || !strings.Contains(err.Error(), "not an encrypted recipient") || !strings.Contains(err.Error(), "host-beta/beta") {
		t.Fatalf("preflight = %v, want the target and previous host refusals", err)
	}
}

// A rerun of a move to this yard, which the move assigned by its stable ID,
// refuses while this yard cannot read its ID instead of starting a new move.
func TestMoveRetryRefusesWhileOwnYardIDIsUnreadable(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	fixture.runtime.config.ContextID = ownYardID
	betaDown := func(call string) error {
		if call == "beta bare-path" {
			return errors.New("connection refused")
		}
		return nil
	}
	if err := fixture.moveTo(t, "default", betaDown); err == nil || !strings.Contains(err.Error(), "rerun keys move") {
		t.Fatalf("move interrupted after publishing = %v, want a failure to rerun", err)
	}
	fixture.runtime.config.ContextID, fixture.runtime.config.ContextIDError = "", errors.New("yard identity record is unreadable")
	_, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@default"})
	if err == nil || !strings.Contains(err.Error(), "this yard's stable ID could not be read") {
		t.Fatalf("rerun while this yard's ID is unreadable = %v, want a refusal", err)
	}
	// A move to another yard cannot tell either whether this yard holds it.
	testkit.WriteFile(t, filepath.Join(fixture.root, "work.id"), []byte(otherYardID+"\n"), 0o600)
	_, err = fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@work"})
	if err == nil || !strings.Contains(err.Error(), "this yard's stable ID could not be read") {
		t.Fatalf("move to a sibling while this yard's ID is unreadable = %v, want a refusal", err)
	}
}

// An untrusted target still reports whether it is an encrypted recipient.
func TestMoveTargetRefusalsReportTrustAndRecipients(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	_, head, err := fixture.runtime.singleHead(t.Context(), fixture.credentialID)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := fixture.runtime.Identity()
	if err != nil {
		t.Fatal(err)
	}
	plan := movePlan{targetName: "delta", targetActor: "host-delta"}
	refusals := fixture.runtime.moveTargetRefusals(&plan, head, identity)
	got := errors.Join(refusals...)
	if len(refusals) != 2 || !strings.Contains(got.Error(), "not trusted") || !strings.Contains(got.Error(), "not an encrypted recipient") {
		t.Fatalf("target refusals = %v, want the trust and recipient refusals", got)
	}
}

// interruptMoveToWork publishes a move from beta to the sibling yard work by
// name, cut before beta's host synchronized, and re-keys it to work's stable
// ID as keys sync and yard rename do.
func (fixture moveFixture) interruptMoveToWork(t *testing.T) {
	t.Helper()
	if err := fixture.moveTo(t, "work", func(call string) error {
		if call == "beta bare-path" {
			return errors.New("connection refused")
		}
		return nil
	}); err == nil || !strings.Contains(err.Error(), "rerun keys move") {
		t.Fatalf("move interrupted after publishing = %v, want a failure to rerun", err)
	}
	_, head, err := fixture.runtime.singleHead(t.Context(), fixture.credentialID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.runtime.reassign(t.Context(), sharedLedger, head, fixture.runtime.actorID()+"/"+otherYardID); err != nil {
		t.Fatal(err)
	}
}

// The pending move record names the replaced holder: a rerun under the
// target's new name reaches it, the record stays private to the authority
// and goes once that holder applied the assignment.
func TestMoveRetryReachesTheHolderAfterTheTargetIsRenamed(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	fixture.interruptMoveToWork(t)
	testkit.WriteFile(t, filepath.Join(fixture.root, "work.id"), []byte(otherYardID+"\n"), 0o600)
	record := fixture.runtime.pendingMovePath(fixture.credentialID)
	if info, err := os.Lstat(record); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("pending move record = %v, %v; want a 0600 file", info, err)
	}
	if output, err := fixture.runtime.gitRun(t.Context(), fixture.runtime.shared, "ls-files"); err != nil ||
		strings.Contains(string(output), "moves/") {
		t.Fatalf("ledger tree lists %q (error: %v); want no pending move record", output, err)
	}
	if err := fixture.moveTo(t, "renamed", nil); err != nil {
		t.Fatalf("rerun under the new name: %v", err)
	}
	if got := fixture.signature(t); !slices.Contains(got.Refreshed, "beta") || got.Epoch != 3 {
		t.Fatalf("rerun under the new name left %+v, want beta refreshed at epoch 3", got)
	}
	if _, err := os.Lstat(record); !os.IsNotExist(err) {
		t.Fatalf("pending move record after the holder applied the move: %v, want it removed", err)
	}
}

// A re-key after a finished move is no move: its rerun has no holder to
// reach and does not take the last different yard in history for one.
func TestMoveRerunAfterReissueDoesNotGuessAHolder(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	if err := fixture.moveTo(t, "work", nil); err != nil {
		t.Fatal(err)
	}
	_, head, err := fixture.runtime.singleHead(t.Context(), fixture.credentialID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.runtime.reassign(t.Context(), sharedLedger, head, fixture.runtime.actorID()+"/"+otherYardID); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(fixture.root, "work.id"), []byte(otherYardID+"\n"), 0o600)
	stderr := &bytes.Buffer{}
	fixture.runtime.config.Stderr = stderr
	if err := fixture.moveTo(t, "work", nil); err != nil {
		t.Fatalf("rerun after the re-key: %v", err)
	}
	calls, err := os.ReadFile(filepath.Join(fixture.root, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "beta") {
		t.Fatalf("rerun after a finished move called beta:\n%s", calls)
	}
	if !strings.Contains(stderr.String(), "no record of the yard this assignment replaced") {
		t.Fatalf("rerun without a pending move record gave no hint: %s", stderr)
	}
}

// Without the record, from an older release or lost, a rerun keeps the
// target-only behavior and says so instead of guessing a holder.
func TestMoveRetryWithoutPendingRecordHints(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	fixture.interruptAfterPublish(t)
	if err := os.Remove(fixture.runtime.pendingMovePath(fixture.credentialID)); err != nil {
		t.Fatal(err)
	}
	prepared, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@gamma"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(prepared.Consequences, "\n"), "yard keys sync --now") {
		t.Fatalf("plan without a pending move record = %q, want the sync hint", prepared.Consequences)
	}
	if err := fixture.move(t, nil); err != nil {
		t.Fatalf("rerun without a pending move record: %v", err)
	}
	if got := fixture.signature(t); slices.Contains(got.Refreshed, "beta") || !slices.Contains(got.Refreshed, "gamma") {
		t.Fatalf("rerun without a pending move record left %+v, want only gamma refreshed", got)
	}
}

// A damaged record is refused, not read as a holder or ignored.
func TestMoveRetryRefusesDamagedPendingRecord(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	fixture.interruptAfterPublish(t)
	record := fixture.runtime.pendingMovePath(fixture.credentialID)
	testkit.WriteFile(t, record, []byte("{not json\n"), 0o600)
	_, err := fixture.runtime.Prepare(t.Context(), "", []string{"move", fixture.credentialID, "@gamma"})
	if err == nil || !strings.Contains(err.Error(), record) {
		t.Fatalf("rerun over a damaged record = %v, want a refusal naming it", err)
	}
}

// A publish that fails after committing the assignment, pushing it to the
// bare ledger here, already handed off: it says to rerun, and the rerun
// finishes the move.
func TestMovePublishFailureAfterCommitGuidesRerun(t *testing.T) {
	fixture := newMoveFixture(t, "beta")
	git := fixture.runtime.git
	fixture.runtime.git = filepath.Join(fixture.root, "git")
	testkit.WriteFile(t, fixture.runtime.git, []byte(`#!/bin/sh
case "$*" in
    *" push -q origin main") echo 'fixture push cut' >&2; exit 1 ;;
esac
exec git "$@"
`), 0o700)
	err := fixture.move(t, nil)
	if err == nil || !strings.Contains(err.Error(), "handoff was published") || !strings.Contains(err.Error(), "rerun keys move") {
		t.Fatalf("move whose push failed after the commit = %v, want published-handoff guidance", err)
	}
	fixture.runtime.git = git
	if err := fixture.move(t, nil); err != nil {
		t.Fatalf("rerun after the push returned: %v", err)
	}
	want := moveSignature{Assignment: "host-gamma/gamma", Epoch: 2, Refreshed: []string{"beta", "gamma"}}
	if got := fixture.signature(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("rerun after the push returned left %+v, want %+v", got, want)
	}
}
