package credentialruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

const pinnedTestDestination = "operator@build.example"

// pinnedFixture is a ledger whose connected host build.example answers the
// trust calls as an older peer; answer replaces its reply to the rest.
type pinnedFixture struct {
	runtime *Runtime
	beta    pqHost
	log     string
	answer  string
	// pins counts the pinned option sets; registered false drops the host.
	pins       int
	registered bool
}

func newPinnedFixture(t *testing.T) *pinnedFixture {
	t.Helper()
	runtime, _ := pqLedgerFixture(t)
	directory := testkit.TempDir(t)
	fixture := &pinnedFixture{
		runtime: runtime, beta: pqPeer(t, runtime, "host-beta", false), registered: true,
		log: filepath.Join(directory, "log"), answer: filepath.Join(directory, "answer"),
	}
	identity, err := json.Marshal(fixture.beta.identity)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(directory, "ssh"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> `+shellquote.Word(fixture.log)+`
[ ! -e `+shellquote.Word(fixture.answer)+` ] || . `+shellquote.Word(fixture.answer)+`
case "$*" in
    *identity*) printf '%s\n' `+shellquote.Word(string(identity))+` ;;
    *trust-import-pq*) echo 'unknown keys exchange action "trust-import-pq"' >&2; exit 2 ;;
    *trust-import*) exit 0 ;;
    *pq-statements*) echo 'unknown keys exchange action "pq-statements"' >&2; exit 2 ;;
    *retired-actors*) echo 'unknown keys exchange action "retired-actors"' >&2; exit 2 ;;
    *) echo 'no ledger here' >&2; exit 1 ;;
esac
`), 0o700)
	t.Setenv("PATH", directory+":"+os.Getenv("PATH"))
	runtime.config.TargetEnvironment = os.Environ()
	// The operator's Git configuration sends the host's repositories elsewhere.
	gitConfig := filepath.Join(directory, "gitconfig")
	testkit.WriteFile(t, gitConfig, []byte("[url \"operator@rewritten.example:\"]\n\tinsteadOf = "+pinnedTestDestination+":\n"), 0o600)
	runtime.config.Environment = append(runtime.config.Environment, "PATH="+os.Getenv("PATH"), "GIT_CONFIG_GLOBAL="+gitConfig)
	runtime.config.ResolveTrust = func(context.Context, string) (Target, error) {
		if !fixture.registered {
			return Target{}, errors.New("host is not connected")
		}
		return Target{Name: "build", Transport: "ssh", Destination: pinnedTestDestination,
			HostID: "Build.One", Fingerprint: "SHA256:fixture", Pinned: true}, nil
	}
	runtime.config.PinnedSSH = func(_ context.Context, destination string) ([]string, func(), error) {
		if !fixture.registered || destination != pinnedTestDestination {
			return nil, nil, errors.New("no connected host is registered there")
		}
		fixture.pins++
		return []string{"-o", "PinnedFixture=yes"}, func() {}, nil
	}
	return fixture
}

func (fixture *pinnedFixture) enroll(t *testing.T) domain.CredentialPeer {
	t.Helper()
	target, err := fixture.runtime.resolveTrustTarget(t.Context(), "Build.One")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := fixture.runtime.storeTrustedPeer(target, fixture.beta.identity, true)
	if err != nil {
		t.Fatal(err)
	}
	return peer
}

// calls returns the ssh command lines so far and fails on one without the pin.
func (fixture *pinnedFixture) calls(t *testing.T) string {
	t.Helper()
	payload, err := os.ReadFile(fixture.log)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(payload)), "\n") {
		if strings.Contains(line, pinnedTestDestination) && !strings.HasPrefix(line, "-o PinnedFixture=yes ") {
			t.Errorf("a call left the pinned route: %s", line)
		}
		if strings.Contains(line, "rewritten.example") {
			t.Errorf("the operator's Git configuration moved a call: %s", line)
		}
	}
	return string(payload)
}

func TestTrustByHostIDUsesOnlyThePinnedRoute(t *testing.T) {
	fixture := newPinnedFixture(t)
	runtime := fixture.runtime
	prepared, err := runtime.Prepare(t.Context(), "", []string{"trust", "@Build.One", "--manual-only"})
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(prepared.Consequences, "\n")
	fingerprint, _ := credential.SigningFingerprint(fixture.beta.identity.SigningPublic)
	for _, want := range []string{`trust credential peer "build"`, "host Build.One at " + pinnedTestDestination, "SHA256:fixture",
		fingerprint, credential.AgeFingerprint(fixture.beta.identity.AgeRecipient)} {
		if !strings.Contains(plan, want) {
			t.Errorf("the trust plan lacks %q:\n%s", want, plan)
		}
	}
	// The fixture host has no ledger to synchronize, so the first sync fails.
	err = prepared.Execute(t.Context())
	if err == nil || !strings.Contains(err.Error(), "enrollment kept") {
		t.Fatalf("trust =%v", err)
	}
	peer, err := runtime.peer("build")
	if err != nil || peer.Dest != pinnedTestDestination {
		t.Fatalf("peer = %+v, %v", peer, err)
	}
	if state, err := runtime.readState("build"); err != nil || state.Error == "" {
		t.Fatalf("sync state = %+v, %v", state, err)
	}
	calls := fixture.calls(t)
	for _, action := range []string{"identity", "trust-import-pq", "trust-import", "bare-path"} {
		if !strings.Contains(calls, action) {
			t.Errorf("no %s call over the pinned route:\n%s", action, calls)
		}
	}

	// A rerun after the interrupted sync plans and enrolls the same peer.
	prepared, err = runtime.Prepare(t.Context(), "", []string{"trust", "@Build.One", "--manual-only"})
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(t.Context()); err == nil || !strings.Contains(err.Error(), "enrollment kept") {
		t.Fatalf("repeated trust = %v", err)
	}
	if peers, err := runtime.peers(); err != nil || len(peers) != 1 || peers[0] != peer {
		t.Fatalf("peers after a rerun = %+v, %v", peers, err)
	}
}

func TestTrustByHostIDRefusesAChangeAfterThePlan(t *testing.T) {
	for name, change := range map[string]func(*pinnedFixture){
		"removed host": func(fixture *pinnedFixture) { fixture.registered = false },
		"another pinned key": func(fixture *pinnedFixture) {
			fixture.runtime.config.ResolveTrust = func(context.Context, string) (Target, error) {
				return Target{Name: "build", Transport: "ssh", Destination: pinnedTestDestination,
					HostID: "Build.One", Fingerprint: "SHA256:other", Pinned: true}, nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPinnedFixture(t)
			prepared, err := fixture.runtime.Prepare(t.Context(), "", []string{"trust", "@Build.One"})
			if err != nil {
				t.Fatal(err)
			}
			change(fixture)
			// An exact plan is prepared again before execution and compared by its binding.
			if again, err := fixture.runtime.Prepare(t.Context(), "", []string{"trust", "@Build.One"}); err == nil && again.Binding == prepared.Binding {
				t.Error("the plan binding ignores the changed host")
			}
			if err := prepared.Execute(t.Context()); err == nil {
				t.Fatal("the changed host was trusted")
			}
			if peers, err := fixture.runtime.peers(); err != nil || len(peers) != 0 {
				t.Fatalf("a refused trust enrolled %+v, %v", peers, err)
			}
		})
	}
}

func TestTrustRefusesAPeerNameWithOtherKeysAtPlan(t *testing.T) {
	fixture := newPinnedFixture(t)
	other := pqPeer(t, fixture.runtime, "host-other", false)
	if _, err := fixture.runtime.storePeer("build", other.identity, "local", "", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.runtime.Prepare(t.Context(), "", []string{"trust", "@Build.One"}); err == nil ||
		!strings.Contains(err.Error(), "yard keys untrust @build") {
		t.Fatalf("trust over another host's name = %v", err)
	}
}

// Nothing sends a peer trusted by HostID back to the operator's known_hosts:
// not a removed registration, an unreadable record, a rename of the peer by an
// inbound refresh, or the untrust itself.
func TestPinnedPeerNeverFallsBack(t *testing.T) {
	fixture := newPinnedFixture(t)
	runtime := fixture.runtime
	peer := fixture.enroll(t)

	if refreshed, err := runtime.storePeer("default", fixture.beta.identity, "inbound", "", "", true); err != nil || refreshed != peer {
		t.Fatalf("inbound refresh = %+v, %v", refreshed, err)
	}
	if _, err := runtime.callPeer(t.Context(), peer, []string{"_keys-exchange", "identity"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.gitWithPeerEnvironment(t.Context(), peer, "fetch", "-q", pinnedTestDestination+":/srv/shared.git"); err == nil {
		t.Fatal("the fixture host has no repository")
	}
	if _, err := runtime.callPeerContext(t.Context(), peer, "second", []string{"_keys-exchange", "identity"}); err != nil {
		t.Fatal(err)
	}
	head, err := runtime.publish(t.Context(), sharedLedger, revisionSpec{
		Label: "fixture", Kind: "token", Zone: "qa", Consumer: "fixture-env", State: "active",
		RecipientActors: []string{runtime.actorID(), peer.ActorID}, Exclusive: true, Syncable: true,
		AuthorityHost: runtime.actorID(), AssignedYard: runtime.ownKey(), AssignmentEpoch: 1,
	}, []byte("TOKEN=synthetic\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Prepare(t.Context(), "", []string{"move", head.CredentialID, "@build"}); err != nil {
		t.Fatal(err)
	}
	calls := fixture.calls(t)
	for _, call := range []string{"git-upload-pack", "second", "yard-id"} {
		if !strings.Contains(calls, call) {
			t.Errorf("no %s call over the pinned route:\n%s", call, calls)
		}
	}

	fixture.registered = false
	if _, err := runtime.callPeer(t.Context(), peer, []string{"_keys-exchange", "identity"}, nil); err == nil {
		t.Fatal("a peer without its connected host was called")
	}
	fixture.registered = true
	record := runtime.pinnedRoutePath(peer.ActorID)
	saved := mustRead(t, record)
	testkit.WriteFile(t, record, []byte("{"), 0o600)
	if _, err := runtime.callPeer(t.Context(), peer, []string{"_keys-exchange", "identity"}, nil); err == nil {
		t.Fatal("a peer with an unreadable route record was called")
	}
	testkit.WriteFile(t, record, saved, 0o600)

	before := fixture.pins
	runKeys(t, runtime, "untrust", "@build")
	if fixture.pins == before || !strings.Contains(fixture.calls(t), "untrust-import") {
		t.Fatal("untrust did not tell the peer over the pinned route")
	}
	if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untrust kept the route record: %v", err)
	}
	// An operation that read the peer before the untrust finds no record.
	if _, err := runtime.callPeer(t.Context(), peer, []string{"_keys-exchange", "identity"}, nil); err == nil {
		t.Fatal("an untrusted peer was called")
	}
	fixture.calls(t)
}

func TestTrustEnrollsNothingWithoutTheRouteRecord(t *testing.T) {
	fixture := newPinnedFixture(t)
	routes := filepath.Join(fixture.runtime.config.Root, "routes")
	testkit.WriteFile(t, routes, nil, 0o600)
	target, err := fixture.runtime.resolveTrustTarget(t.Context(), "Build.One")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.runtime.storeTrustedPeer(target, fixture.beta.identity, true); err == nil {
		t.Fatal("the peer was stored without its route record")
	}
	if peers, err := fixture.runtime.peers(); err != nil || len(peers) != 0 {
		t.Fatalf("peers after a failed route record = %+v, %v", peers, err)
	}
}

func TestUntrustOfALeftoverNameKeepsThePin(t *testing.T) {
	fixture := newPinnedFixture(t)
	runtime := fixture.runtime
	peer := fixture.enroll(t)
	leftover := peer // an interrupted rename keeps the old name of the actor
	leftover.Name, leftover.Dest = "old", "agent@old.example"
	payload, err := json.Marshal(leftover)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(runtime.peersDirectory, "old.json"), payload, 0o600)
	if err := runtime.removePeer("old"); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.callPeer(t.Context(), peer, []string{"_keys-exchange", "identity"}, nil); err != nil {
		t.Fatal(err)
	}
	fixture.calls(t)
}

func TestTrustOverAYardRouteDropsThePin(t *testing.T) {
	fixture := newPinnedFixture(t)
	peer := fixture.enroll(t)
	target := Target{Name: "build", Transport: "ssh", Destination: pinnedTestDestination, HostID: "build"}
	fixture.runtime.config.ResolveTrust = func(context.Context, string) (Target, error) { return target, nil }
	prepared, err := fixture.runtime.Prepare(t.Context(), "", []string{"trust", "@build", "--manual-only"})
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(prepared.Consequences, "\n")
	for _, want := range []string{"use the route of the yard, without the pinned SSH key", "drop the pinned SSH key"} {
		if !strings.Contains(plan, want) {
			t.Errorf("the trust plan lacks %q:\n%s", want, plan)
		}
	}
	if _, err := fixture.runtime.storeTrustedPeer(target, fixture.beta.identity, true); err != nil {
		t.Fatal(err)
	}
	if pinned, err := fixture.runtime.hasPinnedRoute(peer); err != nil || pinned {
		t.Fatalf("pinned = %t, %v", pinned, err)
	}
}

// An interruption between the route record and the peer file leaves them with
// different destinations; the peer must not become an ordinary ssh one.
func TestInterruptedMoveOfAPinnedPeerRefusesCallsUntilTrustedAgain(t *testing.T) {
	fixture := newPinnedFixture(t)
	moved := fixture.enroll(t)
	moved.Dest = "agent@old.example"
	if _, err := fixture.runtime.storePeer(moved.Name, fixture.beta.identity, "ssh", moved.Dest, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.runtime.callPeer(t.Context(), moved, []string{"_keys-exchange", "identity"}, nil); err == nil ||
		!strings.Contains(err.Error(), "yard keys trust") {
		t.Fatalf("call after an interrupted trust = %v", err)
	}
	if _, err := os.Stat(fixture.log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ssh ran for the interrupted peer: %v", err)
	}
	peer := fixture.enroll(t)
	if pinned, err := fixture.runtime.hasPinnedRoute(peer); err != nil || !pinned {
		t.Fatalf("pinned after a rerun = %t, %v", pinned, err)
	}
}

func TestPinnedFailuresHaveTheirClass(t *testing.T) {
	fixture := newPinnedFixture(t)
	peer := fixture.enroll(t)
	for _, tt := range []struct{ answer, want, class string }{
		{"echo 'connect: refused' >&2; exit 255", credential.SyncErrorUnreachable + ": connect: refused", "unreachable"},
		{"echo 'Host key verification failed.' >&2; exit 255", "is not the pinned one; check the host, then run yard host repair", "other"},
		{"echo 'yard: credential ledger is busy' >&2; exit 1", ledgerBusy, "busy"},
	} {
		testkit.WriteFile(t, fixture.answer, []byte(tt.answer+"\n"), 0o600)
		_, err := fixture.runtime.callPeer(t.Context(), peer, []string{"_keys-exchange", "bare-path"}, nil)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want %q", tt.answer, err, tt.want)
			continue
		}
		if class := credential.SyncErrorClass(err.Error()); class != tt.class {
			t.Errorf("%s: class = %q, want %q", tt.answer, class, tt.class)
		}
	}
}
