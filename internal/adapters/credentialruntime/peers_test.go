package credentialruntime

import (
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

	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestSyncLocalPushRejection(t *testing.T) {
	tests := []struct {
		name                   string
		advances               int
		pushAttempts           int
		wantError              string
		reconcile              bool
		unsigned               bool
		refUpdateRace          bool
		refreshAfterExhaustion bool
	}{
		{name: "recovers", advances: 1, pushAttempts: 2},
		{name: "bare ref changed during push", advances: 1, pushAttempts: 2, refUpdateRace: true},
		{name: "reconciles", advances: 1, pushAttempts: 2, reconcile: true},
		{name: "exhausts retries", advances: 3, pushAttempts: 3, wantError: "sync did not converge after 3 attempts"},
		{name: "refresh after exhaustion", advances: 3, pushAttempts: 3, refreshAfterExhaustion: true,
			wantError: "sync did not converge after 3 attempts"},
		{name: "unrelated error", pushAttempts: 1, wantError: "permission denied"},
		{name: "unsigned inbound history", advances: 1, pushAttempts: 1, unsigned: true,
			wantError: "the local bare ledger " + unverifiedHistory},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			runtime, self := pqLedgerFixture(t)
			pqPeer(t, runtime, "host-beta", true)
			var credentialID string
			var parents []string
			if tt.reconcile {
				spec := revisionSpec{Label: "fixture", Kind: "token", Zone: "qa", Consumer: "fixture-env",
					State: "active", RecipientActors: []string{self.identity.ActorID}, Syncable: true}
				initial, err := runtime.publish(ctx, sharedLedger, spec, []byte("value"))
				if err != nil {
					t.Fatal(err)
				}
				credentialID = initial.CredentialID
				spec.CredentialID, spec.Parents = credentialID, []string{initial.RevisionID}
				for range 2 {
					head, err := runtime.publish(ctx, sharedLedger, spec, []byte("updated value"))
					if err != nil {
						t.Fatal(err)
					}
					parents = append(parents, head.RevisionID)
				}
				slices.Sort(parents)
			}
			peerBare := testPeerLedger(t, runtime)
			peerHead := testLedgerGit(t, runtime, peerBare, "rev-parse", "main")
			writerHead, count := injectSharedPushAdvances(t, runtime, tt.advances, tt.unsigned, tt.refUpdateRace)

			err := runtime.syncPeer(ctx, "beta")
			if tt.wantError == "" && err != nil || tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("sync error = %v, want %q", err, tt.wantError)
			}
			if got := strings.TrimSpace(string(mustRead(t, count))); got != strconv.Itoa(tt.pushAttempts) {
				t.Fatalf("local pushes = %s, want %d", got, tt.pushAttempts)
			}
			if tt.unsigned {
				if head := testLedgerGit(t, runtime, runtime.sharedBare, "rev-parse", "main"); head != writerHead {
					t.Fatalf("unsigned advance missing from local bare repository: head = %s, want %s", head, writerHead)
				}
				if head := ledgerHead(t, runtime); head != peerHead {
					t.Fatalf("checkout head = %s, want verified peer head %s", head, peerHead)
				}
				if head := testLedgerGit(t, runtime, peerBare, "rev-parse", "main"); head != peerHead {
					t.Fatalf("peer head = %s, want unchanged head %s", head, peerHead)
				}
				return
			}
			if tt.advances == 0 {
				return
			}
			if tt.refreshAfterExhaustion {
				prepared, err := runtime.Prepare(ctx, "_exchange", []string{"refresh", "host-beta"})
				if err != nil {
					t.Fatal(err)
				}
				if err := prepared.Execute(ctx); err != nil {
					t.Fatalf("peer refresh after exhaustion: %v", err)
				}
			}
			if err != nil {
				if err := runtime.syncPeer(ctx, "beta"); err != nil {
					t.Fatalf("sync after exhaustion: %v", err)
				}
			}
			head := testLedgerGit(t, runtime, runtime.sharedBare, "rev-parse", "main")
			if peer := testLedgerGit(t, runtime, peerBare, "rev-parse", "main"); peer != head {
				t.Fatalf("peer head = %s, local bare head = %s", peer, head)
			}
			testLedgerGit(t, runtime, runtime.shared, "merge-base", "--is-ancestor", peerHead, head)
			testLedgerGit(t, runtime, runtime.shared, "merge-base", "--is-ancestor", writerHead, head)
			if tt.reconcile {
				_, reconciled, err := runtime.singleHead(ctx, credentialID)
				if err != nil || !slices.Equal(reconciled.Parents, parents) {
					t.Fatalf("reconciled head parents = %v, want %v (error: %v)", reconciled.Parents, parents, err)
				}
			}
		})
	}
}

func testLedgerGit(t *testing.T, runtime *Runtime, repo string, args ...string) string {
	t.Helper()
	output, err := runtime.gitRun(t.Context(), repo, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(output))
}

func testLedgerCommit(t *testing.T, runtime *Runtime, repo, message string) {
	t.Helper()
	if _, err := runtime.gitSigned(t.Context(), repo, "commit", "-q", "--allow-empty", "-m", message); err != nil {
		t.Fatal(err)
	}
}

func testPeerLedger(t *testing.T, runtime *Runtime) string {
	t.Helper()
	root := testkit.TempDir(t)
	bare := filepath.Join(root, "peer.git")
	checkout := filepath.Join(root, "peer")
	testLedgerGit(t, runtime, "", "clone", "-q", "--bare", runtime.sharedBare, bare)
	testLedgerGit(t, runtime, "", "clone", "-q", bare, checkout)
	testLedgerCommit(t, runtime, checkout, "peer history")
	testLedgerGit(t, runtime, checkout, "push", "-q", "origin", "main")
	runtime.config.Dispatcher = filepath.Join(root, "yard")
	testkit.WriteFile(t, runtime.config.Dispatcher, []byte(`#!/bin/sh
case "$4" in
    bare-path) printf '%s\n' `+shellquote.Word(bare)+` ;;
    pq-statements) printf '%s\n' '{"schemaVersion":1,"statements":[]}' ;;
    pq-statements-import|refresh) ;;
    *) exit 2 ;;
esac
`), 0o700)
	return bare
}

func injectSharedPushAdvances(t *testing.T, runtime *Runtime, advances int, unsigned, refUpdateRace bool) (head, count string) {
	t.Helper()
	root := testkit.TempDir(t)
	writer := filepath.Join(root, "writer")
	testLedgerGit(t, runtime, "", "clone", "-q", runtime.sharedBare, writer)
	for attempt := 1; attempt <= advances; attempt++ {
		message := fmt.Sprintf("concurrent inbound push %d", attempt)
		if unsigned {
			testLedgerGit(t, runtime, writer, "-c", "user.name=fixture", "-c", "user.email=fixture@subyard.invalid",
				"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", message)
		} else {
			testLedgerCommit(t, runtime, writer, message)
		}
		testLedgerGit(t, runtime, writer, "branch", fmt.Sprintf("advance-%d", attempt))
	}
	head = testLedgerGit(t, runtime, writer, "rev-parse", "main")
	count = filepath.Join(root, "push-attempts")
	runtime.git = filepath.Join(root, "git")
	testkit.WriteFile(t, runtime.git, []byte(fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$*" = %s ]; then
    count=%s
    attempt=0
    if [ -f "$count" ]; then read -r attempt < "$count"; fi
    attempt=$((attempt + 1))
    printf '%%s\n' "$attempt" > "$count"
    if [ %d -eq 0 ]; then
        printf "remote: error: cannot lock ref 'refs/heads/main': permission denied\n" >&2
        exit 1
    fi
    if [ "$attempt" -le %d ]; then
        writer=%s
        if [ %s = true ]; then
            expected=$(git -C "$writer" rev-parse "advance-$attempt^")
            current=$(git -C "$writer" rev-parse "advance-$attempt")
            git -C "$writer" push -q origin "advance-$attempt:main"
            printf "remote: error: cannot lock ref 'refs/heads/main': is at %%s but expected %%s        \n" "$current" "$expected" >&2
            printf ' ! [remote rejected] main -> main (failed to update ref)\n' >&2
            exit 1
        fi
        git -C "$writer" push -q origin "advance-$attempt:main"
    fi
fi
exec git "$@"
`, shellquote.Word("-C "+runtime.shared+" -c core.hooksPath=/dev/null push -q origin main"),
		shellquote.Word(count), advances, advances, shellquote.Word(writer), strconv.FormatBool(refUpdateRace))), 0o700)
	return head, count
}

func TestMergeFetchedAbortsCanceledMerge(t *testing.T) {
	for _, name := range []string{"restores checkout", "reports abort failure"} {
		t.Run(name, func(t *testing.T) {
			runtime, _ := pqLedgerFixture(t)
			ctx := t.Context()
			git := func(args ...string) string {
				t.Helper()
				output, err := runtime.gitRun(ctx, runtime.shared, args...)
				if err != nil {
					t.Fatalf("git %v: %v", args, err)
				}
				return strings.TrimSpace(string(output))
			}
			commit := func(path string) {
				t.Helper()
				testkit.WriteFile(t, filepath.Join(runtime.shared, path), []byte("fixture"), 0o600)
				git("add", path)
				if _, err := runtime.gitSigned(ctx, runtime.shared, "commit", "-q", "-m", path); err != nil {
					t.Fatal(err)
				}
			}
			git("branch", "incoming")
			commit("local-file")
			before := git("rev-parse", "main")
			git("switch", "-q", "incoming")
			commit("incoming-file")
			git("switch", "-q", "main")

			root := testkit.TempDir(t)
			ready := filepath.Join(root, "merge-started")
			runtime.git = filepath.Join(root, "git")
			abort := "exec git \"$@\""
			if name == "reports abort failure" {
				abort = "echo 'fixture abort failed' >&2; exit 1"
			}
			testkit.WriteFile(t, runtime.git, []byte(`#!/bin/sh
set -eu
case "$*" in
    *" merge --abort") `+abort+` ;;
    *" merge -q -S "*)
        git -C "$2" -c user.name=fixture -c user.email=fixture@subyard.invalid merge --no-commit --no-ff incoming
        : > `+shellquote.Word(ready)+`
        exec sleep 60
        ;;
esac
exec git "$@"
`), 0o700)

			mergeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			started := make(chan bool, 1)
			go func() {
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-mergeCtx.Done():
						started <- false
						return
					case <-ticker.C:
						if _, err := os.Stat(ready); err == nil {
							started <- true
							cancel()
							return
						}
					}
				}
			}()

			err := runtime.mergeFetched(mergeCtx, "incoming", false)
			cancel()
			if !<-started {
				t.Fatalf("merge never reached the cancellation point: %v", err)
			}
			if err == nil {
				t.Fatal("canceled merge succeeded")
			}
			if name == "reports abort failure" {
				if !strings.Contains(err.Error(), "fixture abort failed") {
					t.Fatalf("abort failure is missing from error: %v", err)
				}
				return
			}
			if _, err := os.Stat(filepath.Join(runtime.shared, ".git", "MERGE_HEAD")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("canceled merge left MERGE_HEAD: %v", err)
			}
			if head, status := git("rev-parse", "main"), git("status", "--porcelain"); head != before || status != "" {
				t.Fatalf("checkout was not restored: head=%s status=%q", head, status)
			}
		})
	}
}
