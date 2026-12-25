package credentialruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

// hangingCall is a shell snippet that marks a call as started and waits until
// the test releases it.
type hangingCall struct{ started, release string }

func newHangingCall(t *testing.T) hangingCall {
	t.Helper()
	root := testkit.TempDir(t)
	call := hangingCall{started: filepath.Join(root, "started"), release: filepath.Join(root, "release")}
	t.Cleanup(func() { testkit.WriteFile(t, call.release, nil, 0o600) })
	return call
}

func (call hangingCall) snippet() string {
	return ": > " + shellquote.Word(call.started) + "; i=0; while [ ! -e " + shellquote.Word(call.release) +
		" ] && [ \"$i\" -lt 1200 ]; do sleep 0.05; i=$((i + 1)); done"
}

// whileHanging runs operation, waits until it reaches the hanging call, runs
// check, releases the call and returns the operation's result.
func (call hangingCall) whileHanging(t *testing.T, operation func() error, check func()) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- operation() }()
	for i := 0; ; i++ {
		if _, err := os.Stat(call.started); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("operation ended before the peer call: %v", err)
		default:
		}
		if i == 1200 {
			t.Fatal("operation never reached the peer call")
		}
		time.Sleep(50 * time.Millisecond)
	}
	check()
	testkit.WriteFile(t, call.release, nil, 0o600)
	return <-done
}

// requireLedgerFree fails unless another writer can take the ledger lock
// within a few seconds.
func requireLedgerFree(t *testing.T, runtime *Runtime, while string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	lock, err := safefs.Lock(ctx, runtime.lockFile, false, 50*time.Millisecond)
	if err != nil {
		t.Errorf("the ledger stayed locked while %s: %v", while, err)
		return
	}
	lock.Release()
}

// A peer that hangs during sync, trust or untrust blocks only that command:
// other writes on this host take the ledger lock meanwhile.
func TestPeerCallsDoNotHoldTheLedger(t *testing.T) {
	for _, tt := range []struct {
		command string
		// setup routes the command's call to the peer into call.
		setup func(t *testing.T, runtime *Runtime, call hangingCall)
		// succeeds is false when the fixture peer cannot finish the command.
		succeeds bool
	}{
		{command: "sync", succeeds: true, setup: func(t *testing.T, runtime *Runtime, call hangingCall) {
			pqPeer(t, runtime, "host-beta", true)
			peerBare := testPeerLedger(t, runtime)
			runtime.git = filepath.Join(testkit.TempDir(t), "git")
			testkit.WriteFile(t, runtime.git, []byte(`#!/bin/sh
case " $* " in
    *" fetch "*`+shellquote.Word(peerBare)+`*) `+call.snippet()+` ;;
esac
exec git "$@"
`), 0o700)
		}},
		{command: "trust", setup: func(t *testing.T, runtime *Runtime, call hangingCall) {
			beta := pqPeer(t, runtime, "host-beta", false)
			identity, err := json.Marshal(beta.identity)
			if err != nil {
				t.Fatal(err)
			}
			runtime.config.Resolve = func(context.Context, string) (Target, error) {
				return Target{Name: "beta", Transport: "local"}, nil
			}
			runtime.config.Dispatcher = filepath.Join(testkit.TempDir(t), "yard")
			testkit.WriteFile(t, runtime.config.Dispatcher, []byte(`#!/bin/sh
case "$*" in
    *' identity') printf '%s\n' `+shellquote.Word(string(identity))+` ;;
    *' pq-statements') printf '%s\n' '{"schemaVersion":1,"statements":[]}' ;;
    *' retired-actors') echo 'unknown keys exchange action "retired-actors"' >&2; exit 2 ;;
    *' trust-import'*) `+call.snippet()+` ;;
    *) exit 2 ;;
esac
`), 0o700)
		}},
		{command: "untrust", succeeds: true, setup: func(t *testing.T, runtime *Runtime, call hangingCall) {
			pqPeer(t, runtime, "host-beta", true)
			runtime.config.Dispatcher = filepath.Join(testkit.TempDir(t), "yard")
			testkit.WriteFile(t, runtime.config.Dispatcher, []byte(`#!/bin/sh
case "$*" in
    *' untrust-import '*) `+call.snippet()+` ;;
esac
`), 0o700)
		}},
	} {
		t.Run(tt.command, func(t *testing.T) {
			runtime, _ := pqLedgerFixture(t)
			call := newHangingCall(t)
			tt.setup(t, runtime, call)
			prepared, err := runtime.Prepare(t.Context(), "", []string{tt.command, "@beta"})
			if err != nil {
				t.Fatal(err)
			}
			err = call.whileHanging(t, func() error { return prepared.Execute(t.Context()) },
				func() { requireLedgerFree(t, runtime, "the peer call of "+tt.command+" hung") })
			if tt.succeeds && err != nil {
				t.Fatalf("%s after the peer returned: %v", tt.command, err)
			}
		})
	}
}

// The sync that finishes a move takes the ledger lock itself. While another
// process holds it, the sync writes neither the peer's statements nor its
// sync state.
func TestSyncWithoutAHeldLockWritesOnlyUnderTheLock(t *testing.T) {
	for _, tt := range []struct {
		name, call string
		cut        bool
		written    func(runtime *Runtime, beta pqHost) string
	}{
		{name: "post-quantum statements", call: "beta pq-statements",
			written: func(runtime *Runtime, beta pqHost) string {
				return filepath.Join(runtime.config.Root, "pq", beta.identity.ActorID, "statement.json")
			}},
		{name: "sync state", call: "beta bare-path", cut: true,
			written: func(runtime *Runtime, _ pqHost) string {
				path, _ := runtime.statePath("beta")
				return path
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runtime, _ := pqLedgerFixture(t)
			beta := pqPeer(t, runtime, "host-beta", true)
			testPeerLedger(t, runtime)
			bundle := filepath.Join(testkit.TempDir(t), "bundle")
			testkit.WriteFile(t, bundle, pqBundleBytes(t, pqEntry(t, beta, beta.pq, beta.key)), 0o600)
			dispatcher := runtime.config.Dispatcher
			runtime.config.Dispatcher = filepath.Join(testkit.TempDir(t), "yard")
			testkit.WriteFile(t, runtime.config.Dispatcher, []byte(`#!/bin/sh
case "$*" in
    *' pq-statements') cat `+shellquote.Word(bundle)+` ;;
    *) exec `+shellquote.Word(dispatcher)+` "$@" ;;
esac
`), 0o700)
			peer, err := runtime.peer("beta")
			if err != nil {
				t.Fatal(err)
			}
			written := tt.written(runtime, beta)
			writtenWhileHeld := make(chan bool, 1)
			runtime.fault = func(call string) error {
				if call != tt.call {
					return nil
				}
				lock, err := safefs.Lock(t.Context(), runtime.lockFile, false, 0)
				if err != nil {
					t.Fatal(err)
				}
				// Another process holds the lock for a second.
				time.AfterFunc(time.Second, func() {
					_, err := os.Stat(written)
					writtenWhileHeld <- err == nil
					lock.Release()
				})
				if tt.cut {
					return errors.New("fixture peer unreachable")
				}
				return nil
			}
			_ = runtime.syncPreparedPeer(t.Context(), peer)
			if <-writtenWhileHeld {
				t.Fatalf("the sync wrote %s while another process held the ledger lock", written)
			}
		})
	}
}

// A write that crashes after encrypting its value leaves no plaintext behind,
// and a write removes the plaintext an older release left.
func TestCrashedWriteLeavesNoPlaintext(t *testing.T) {
	if os.Getenv("SUBYARD_TEST_CRASH_WRITE") != "" {
		runtime, self := pqLedgerFixture(t)
		runtime.writeFault = func(step string) error {
			if step == "record-written" {
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			}
			return nil
		}
		_, _ = runtime.publish(t.Context(), sharedLedger, revisionSpec{
			Label: "fixture", Kind: "token", Zone: "qa", Consumer: "fixture-env", State: "active",
			RecipientActors: []string{self.identity.ActorID}, Syncable: true,
		}, []byte("TOKEN=plaintext\n"))
		t.Fatal("the write was not cut")
	}
	temporary := testkit.TempDir(t)
	leftover := filepath.Join(temporary, ".subyard-credential-older")
	testkit.WriteFile(t, leftover, []byte("TOKEN=older\n"), 0o600)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(leftover, old, old); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestCrashedWriteLeavesNoPlaintext$")
	command.Env = append(os.Environ(), "SUBYARD_TEST_CRASH_WRITE=1", "TMPDIR="+temporary)
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("crashing write = %v: %s", err, output)
	}
	entries, err := os.ReadDir(temporary)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".subyard-credential-") {
			t.Errorf("a crashed write left plaintext %s", entry.Name())
		}
	}
}

// An untrust while a sync runs ends the sync: it makes no further call to the
// removed peer and leaves it no sync state.
func TestUntrustDuringSyncEndsTheExchange(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	pqPeer(t, runtime, "host-beta", true)
	testPeerLedger(t, runtime)
	var calls []string
	untrusted := false
	runtime.fault = func(call string) error {
		calls = append(calls, call)
		if call != "beta pq-statements" || untrusted {
			return nil
		}
		untrusted = true
		prepared, err := runtime.Prepare(t.Context(), "", []string{"untrust", "@beta"})
		if err != nil {
			t.Fatal(err)
		}
		if err := prepared.Execute(t.Context()); err != nil {
			t.Fatalf("untrust during the sync: %v", err)
		}
		calls = append(calls, "untrusted")
		return nil
	}
	if err := runtime.syncPeer(t.Context(), "beta"); !errors.Is(err, errPeerChanged) {
		t.Fatalf("sync across an untrust = %v, want it ended", err)
	}
	after := calls[slices.Index(calls, "untrusted")+1:]
	if len(after) != 0 {
		t.Fatalf("the sync called the removed peer: %v", after)
	}
	state, _ := runtime.statePath("beta")
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the sync left the removed peer sync state: %v", err)
	}
}

func TestCancelledCredentialOperationDoesNotStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	started := false
	prepared := Prepared{run: func(context.Context) error { started = true; return nil }}
	if err := prepared.Execute(ctx); !errors.Is(err, context.Canceled) || started {
		t.Fatalf("cancelled operation: started=%t %v", started, err)
	}
}
