package credentialruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

// planReaders are the hosts a plan says can read the value.
func planReaders(prepared Prepared) []string {
	var readers []string
	for _, line := range domain.OperationStepConsequences(prepared.Steps) {
		if actor, found := strings.CutSuffix(strings.TrimPrefix(line, "host "), " can read the value"); found {
			readers = append(readers, actor)
		}
	}
	return readers
}

// Every plan for a new value names the classification and the hosts that can
// read it, and the write encrypts for exactly those.
func TestNewValuePlanNamesTheRecipientsItWrites(t *testing.T) {
	runtime, self := pqLedgerFixture(t)
	beta, gone := pqPeer(t, runtime, "host-beta", true), pqPeer(t, runtime, "host-gone", true)
	// Leave a retirement record for the host while it is trusted again.
	runtime.config.Dispatcher = "/bin/true"
	runKeys(t, runtime, "untrust", "@gone")
	if _, err := runtime.storePeer("gone", gone.identity, "local", "", "", true); err != nil {
		t.Fatal(err)
	}
	run := func(want []string, line string, arguments ...string) string {
		t.Helper()
		runtime.config.Stdin = strings.NewReader("value")
		prepared, err := runtime.Prepare(t.Context(), "", arguments)
		if err != nil {
			t.Fatal(err)
		}
		if err := domain.ValidateOperationSteps(prepared.Steps); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(domain.OperationStepConsequences(prepared.Steps), line) {
			t.Fatalf("%v: the plan lacks %q: %q", arguments, line, domain.OperationStepConsequences(prepared.Steps))
		}
		if got := planReaders(prepared); !slices.Equal(got, want) {
			t.Fatalf("%v: displayed readers %v, want %v", arguments, got, want)
		}
		if err := prepared.Execute(t.Context()); err != nil {
			t.Fatal(err)
		}
		scope, label := sharedLedger, arguments[1]
		if slices.Contains(arguments, "--local-only") {
			scope = localLedger
		}
		id := label
		if arguments[0] == "add" {
			id = credentialByLabel(t, runtime, scope, label)
		}
		head, recipients := soleHead(t, runtime, scope, id)
		classic, pq, _, err := runtime.recipientSets(want, false)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(head.RecipientActors, want) || !slices.Equal(recipients, classic) && !slices.Equal(recipients, pq) {
			t.Fatalf("%v: wrote for %v (%v), displayed %v", arguments, head.RecipientActors, recipients, want)
		}
		return id
	}
	own := self.identity.ActorID
	all := compactSorted([]string{own, beta.identity.ActorID, gone.identity.ActorID})
	shared := "shared through the synchronized ledger"
	id := run(all, "kind token, zone qa, consumer none; "+shared+"; not exclusive", "add", "one", "--kind", "token", "--zone", "qa")
	run([]string{own}, "kind opaque, zone global, consumer none; local-only: never leaves this host's ledger; exclusive to yard "+runtime.ownKey(),
		"add", "two", "--local-only", "--exclusive")

	// The credential still lists the retired host; a rotate does not write for it.
	path, err := runtime.peerPath("gone")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run(compactSorted([]string{own, beta.identity.ActorID}), "kind token, zone qa, consumer none; "+shared+"; not exclusive", "rotate", id)
}

// A plan is stale once the hosts that can read the value change.
func TestNewValuePlanBindsItsReaders(t *testing.T) {
	runtime, self := pqLedgerFixture(t)
	runtime.config.Stdin = strings.NewReader("value")
	prepared, err := runtime.Prepare(t.Context(), "", []string{"add", "one"})
	if err != nil {
		t.Fatal(err)
	}
	pqPeer(t, runtime, "host-late", true)
	if err := prepared.Execute(t.Context()); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("a peer added after the plan was accepted: %v", err)
	}
	runtime.config.Dispatcher = "/bin/true"
	runKeys(t, runtime, "untrust", "@late")
	retired := runtime.retiredPath("host-late")
	record, err := os.ReadFile(retired)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(retired); err != nil {
		t.Fatal(err)
	}
	if prepared, err = runtime.Prepare(t.Context(), "", []string{"add", "one"}); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, retired, record, 0o600)
	if err := prepared.Execute(t.Context()); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("a retirement after the plan was accepted: %v", err)
	}
	// The write itself refuses readers that differ from the displayed ones.
	_, err = runtime.publish(t.Context(), sharedLedger, revisionSpec{Label: "one", Kind: "token", Zone: "qa", Consumer: "none", State: "active",
		RecipientActors: []string{self.identity.ActorID}, Syncable: true, Readers: []string{self.identity.ActorID, "host-late"}}, []byte("value"))
	if !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("other readers than displayed were accepted: %v", err)
	}
	if records, err := runtime.records(t.Context(), sharedLedger); err != nil || len(records) != 0 {
		t.Fatalf("refused writes stored %d record(s): %v", len(records), err)
	}
}

// One prepared add, cut at any step and executed again, stores its value once.
// A new plan of the same add is a new credential.
func TestPreparedAddExecutedAgainStoresOnce(t *testing.T) {
	for _, step := range []string{"record-written", "signed", "staged", "committed"} {
		t.Run(step, func(t *testing.T) {
			runtime, _ := pqLedgerFixture(t)
			prepared, err := runtime.Prepare(t.Context(), "", []string{"add", "one"})
			if err != nil {
				t.Fatal(err)
			}
			runtime.writeFault = func(at string) error {
				if at == step {
					return errors.New("cut")
				}
				return nil
			}
			runtime.config.Stdin = strings.NewReader("value")
			if err := prepared.Execute(t.Context()); err == nil {
				t.Fatal("the cut write reported success")
			}
			runtime.writeFault = nil
			runtime.config.Stdin = strings.NewReader("value")
			if err := prepared.Execute(t.Context()); (step == "committed") != errors.Is(err, domain.ErrPlanStale) || step != "committed" && err != nil {
				t.Fatalf("repeat: %v", err)
			}
			records, err := runtime.records(t.Context(), sharedLedger)
			if err != nil || len(records) != 1 {
				t.Fatalf("stored %d record(s): %v", len(records), err)
			}
			runtime.config.Stdin = strings.NewReader("other")
			runKeys(t, runtime, "add", "two")
		})
	}
}

// A cancelled git removes its lock files, so the next write works.
func TestCancelledGitLeavesTheCheckoutWritable(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	call := newHangingCall(t)
	signer := filepath.Join(testkit.TempDir(t), "ssh-keygen")
	testkit.WriteFile(t, signer, []byte("#!/bin/sh\n"+call.snippet()+"\nexit 1\n"), 0o700)
	git := runtime.git
	runtime.git = filepath.Join(testkit.TempDir(t), "git")
	testkit.WriteFile(t, runtime.git, []byte(`#!/bin/sh
case " $* " in *" commit "*) set -- -c gpg.ssh.program=`+shellquote.Word(signer)+` "$@" ;; esac
exec git "$@"
`), 0o700)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.config.Stdin = strings.NewReader("value")
	prepared, err := runtime.Prepare(t.Context(), "", []string{"add", "one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := call.whileHanging(t, func() error { return prepared.Execute(ctx) }, func() {
		cancel()
		time.Sleep(200 * time.Millisecond)
	}); err == nil {
		t.Fatal("the cancelled write reported success")
	}
	runtime.git = git
	runtime.config.Stdin = strings.NewReader("value")
	runKeys(t, runtime, "add", "two")
}

// A git that ignores the end of its command is killed after a bounded wait,
// and one that ended does not fail when a descendant keeps its output open.
func TestStubbornGitIsNotWaitedForLong(t *testing.T) {
	defer func(delay time.Duration) { gitWaitDelay = delay }(gitWaitDelay)
	gitWaitDelay = 200 * time.Millisecond
	runtime, _ := pqLedgerFixture(t)
	runtime.git = filepath.Join(testkit.TempDir(t), "git")
	prompt := func(run func() error) error {
		t.Helper()
		start := time.Now()
		err := run()
		if waited := time.Since(start); waited > 5*time.Second {
			t.Fatalf("waited %s", waited)
		}
		return err
	}
	call := newHangingCall(t)
	testkit.WriteFile(t, runtime.git, []byte("#!/bin/sh\ntrap '' TERM\n"+call.snippet()+"\n"), 0o700)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for i := 0; i < 1200; i++ {
			if _, err := os.Stat(call.started); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	if err := prompt(func() error { _, err := runtime.gitRun(ctx, "", "status"); return err }); err == nil {
		t.Fatal("the cancelled git reported success")
	}
	testkit.WriteFile(t, runtime.git, []byte("#!/bin/sh\nsleep 10 &\necho done\n"), 0o700)
	if err := prompt(func() error {
		output, err := runtime.gitRun(t.Context(), "", "status")
		if err == nil && string(output) != "done\n" {
			err = fmt.Errorf("output %q", output)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Waiting for the ledger ends with its context, before the value is read.
func TestLedgerWaitEndsWithItsContext(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	runtime.config.Stdin = readerFunc(func([]byte) (int, error) { return 0, errors.New("the value was read") })
	prepared, err := runtime.Prepare(t.Context(), "", []string{"add", "one"})
	if err != nil {
		t.Fatal(err)
	}
	gaveUp := errors.New("gave up")
	if err := runtime.withLock(t.Context(), func() error {
		ctx, cancel := context.WithTimeoutCause(t.Context(), 100*time.Millisecond, gaveUp)
		defer cancel()
		if err := prepared.Execute(ctx); !errors.Is(err, gaveUp) {
			return fmt.Errorf("waiting write: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type readerFunc func([]byte) (int, error)

func (read readerFunc) Read(buffer []byte) (int, error) { return read(buffer) }
