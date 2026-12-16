package credentialruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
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
	return head, interceptSharedPushes(t, runtime, writer, advances, refUpdateRace)
}

func interceptSharedPushes(t *testing.T, runtime *Runtime, writer string, advances int, refUpdateRace bool) string {
	t.Helper()
	root := testkit.TempDir(t)
	count := filepath.Join(root, "push-attempts")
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
	return count
}

func testCredentialAction(t *testing.T, runtime *Runtime, action string, args ...string) error {
	t.Helper()
	prepared, err := runtime.Prepare(t.Context(), action, args)
	if err != nil {
		t.Fatal(err)
	}
	return prepared.Execute(t.Context())
}

func TestSharedPublishRetriesWhenBareAdvancesToLocalAncestor(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	testLedgerCommit(t, runtime, runtime.shared, "already in checkout")
	writer := filepath.Join(testkit.TempDir(t), "writer")
	testLedgerGit(t, runtime, "", "clone", "-q", runtime.shared, writer)
	testLedgerGit(t, runtime, writer, "remote", "set-url", "origin", runtime.sharedBare)
	testLedgerGit(t, runtime, writer, "branch", "advance-1")
	testLedgerCommit(t, runtime, runtime.shared, "local pending commit")
	checkoutHead := ledgerHead(t, runtime)
	count := interceptSharedPushes(t, runtime, writer, 1, true)

	if err := testCredentialAction(t, runtime, "_exchange", "refresh"); err != nil {
		t.Fatalf("publish after the bare ledger advanced to a local ancestor: %v", err)
	}
	if got := strings.TrimSpace(string(mustRead(t, count))); got != "2" {
		t.Fatalf("local pushes = %s, want 2", got)
	}
	if head := testLedgerGit(t, runtime, runtime.sharedBare, "rev-parse", "main"); head != checkoutHead {
		t.Fatalf("bare head = %s, want unchanged checkout head %s", head, checkoutHead)
	}
}

func TestSyncReconcilesHeadsFetchedDuringPublication(t *testing.T) {
	for _, action := range []string{"sync", "refresh"} {
		t.Run(action, func(t *testing.T) {
			runtime, self := pqLedgerFixture(t)
			peer := pqPeer(t, runtime, "host-beta", true)
			spec := revisionSpec{Label: "fixture", Kind: "token", Zone: "qa", Consumer: "fixture-env",
				State: "active", RecipientActors: []string{self.identity.ActorID}, Syncable: true}
			initial, err := runtime.publish(t.Context(), sharedLedger, spec, []byte("initial value"))
			if err != nil {
				t.Fatal(err)
			}
			spec.CredentialID, spec.Parents = initial.CredentialID, []string{initial.RevisionID}
			local, err := runtime.publish(t.Context(), sharedLedger, spec, []byte("updated value"))
			if err != nil {
				t.Fatal(err)
			}
			peerBare := testPeerLedger(t, runtime)
			writer := filepath.Join(testkit.TempDir(t), "writer")
			testLedgerGit(t, runtime, "", "clone", "-q", runtime.sharedBare, writer)
			incoming := local
			incoming.ActorID, incoming.ActorCounter = peer.identity.ActorID, 1
			incoming.RevisionID = "host-beta-000000000001-00000001"
			incomingPath := filepath.Join(writer, "records", incoming.CredentialID, incoming.RevisionID+".json")
			writePQValueAt(t, incomingPath, incoming, []string{self.identity.AgeRecipient}, peer.key, []byte("updated value"))
			testLedgerGit(t, runtime, writer, "add", "records")
			testLedgerCommit(t, runtime, writer, "concurrent sibling revision")
			testLedgerGit(t, runtime, writer, "branch", "advance-1")
			interceptSharedPushes(t, runtime, writer, 1, false)

			if action == "sync" {
				err = runtime.syncPeer(t.Context(), "beta")
			} else {
				err = testCredentialAction(t, runtime, "_exchange", "refresh")
			}
			if err != nil {
				t.Fatal(err)
			}
			_, head, err := runtime.singleHead(t.Context(), initial.CredentialID)
			parents := compactSorted([]string{local.RevisionID, incoming.RevisionID})
			if err != nil || !slices.Equal(head.Parents, parents) {
				t.Fatalf("reconciled head parents = %v, want %v (error: %v)", head.Parents, parents, err)
			}
			path := "main:records/" + initial.CredentialID + "/" + head.RevisionID + ".json"
			testLedgerGit(t, runtime, runtime.sharedBare, "cat-file", "-e", path)
			if action == "sync" {
				testLedgerGit(t, runtime, peerBare, "cat-file", "-e", path)
			}
		})
	}
}

func TestSharedPublishRetriesDuringAdd(t *testing.T) {
	for _, advances := range []int{1, 3} {
		t.Run(strconv.Itoa(advances), func(t *testing.T) {
			runtime, _ := pqLedgerFixture(t)
			writerHead, count := injectSharedPushAdvances(t, runtime, advances, false, false)
			source := valueFile(t, "TOKEN=synthetic\n")
			add := func(label string) error {
				t.Helper()
				return testCredentialAction(t, runtime, "", "add", label, "--file", source,
					"--consumer", "fixture-env", "--zone", label)
			}
			err := add("first")
			if advances == 3 {
				if !errors.Is(err, errSyncDidNotConverge) {
					t.Fatalf("add after three advances = %v, want convergence failure", err)
				}
				if got := strings.TrimSpace(string(mustRead(t, count))); got != "3" {
					t.Fatalf("local pushes = %s, want 3", got)
				}
				if err := add("second"); err != nil {
					t.Fatalf("add after exhaustion: %v", err)
				}
			} else if err != nil {
				t.Fatalf("add after one advance: %v", err)
			}
			testLedgerGit(t, runtime, runtime.sharedBare, "merge-base", "--is-ancestor", writerHead, "main")
			id := credentialByLabel(t, runtime, sharedLedger, "first")
			head, _ := soleHead(t, runtime, sharedLedger, id)
			testLedgerGit(t, runtime, runtime.sharedBare, "cat-file", "-e", "main:records/"+id+"/"+head.RevisionID+".json")
			if advances == 3 {
				id := credentialByLabel(t, runtime, sharedLedger, "second")
				head, _ := soleHead(t, runtime, sharedLedger, id)
				testLedgerGit(t, runtime, runtime.sharedBare, "cat-file", "-e", "main:records/"+id+"/"+head.RevisionID+".json")
			}
		})
	}
}

func TestSharedPublishRetriesDuringRefresh(t *testing.T) {
	for _, advances := range []int{1, 3} {
		t.Run(strconv.Itoa(advances), func(t *testing.T) {
			runtime, _ := pqLedgerFixture(t)
			writerHead, count := injectSharedPushAdvances(t, runtime, advances, false, false)
			testLedgerCommit(t, runtime, runtime.shared, "local history")
			localHead := ledgerHead(t, runtime)
			err := testCredentialAction(t, runtime, "_exchange", "refresh")
			if advances == 3 {
				if !errors.Is(err, errSyncDidNotConverge) {
					t.Fatalf("refresh after three advances = %v, want convergence failure", err)
				}
				if got := strings.TrimSpace(string(mustRead(t, count))); got != "3" {
					t.Fatalf("local pushes = %s, want 3", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("refresh after one advance: %v", err)
			}
			testLedgerGit(t, runtime, runtime.sharedBare, "merge-base", "--is-ancestor", writerHead, "main")
			testLedgerGit(t, runtime, runtime.sharedBare, "merge-base", "--is-ancestor", localHead, "main")
		})
	}
}

func TestPeerRefreshPreservesLastObservedHead(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	peer := pqPeer(t, runtime, "host-beta", true)
	peerBare := testPeerLedger(t, runtime)
	peerHead := testLedgerGit(t, runtime, peerBare, "rev-parse", "main")
	testLedgerGit(t, runtime, peerBare, "push", "-q", runtime.sharedBare, "main")
	before := domain.CredentialSyncState{Peer: "beta", LastAttempt: 1, LastSuccess: 1, LastHead: peerHead}
	path, err := runtime.statePath("beta")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, path, string(payload), 0o600)
	runKeys(t, runtime, "add", "local", "--file", valueFile(t, "TOKEN=local\n"), "--consumer", "fixture-env", "--zone", "local")
	if err := testCredentialAction(t, runtime, "_exchange", "refresh", peer.identity.ActorID); err != nil {
		t.Fatal(err)
	}
	after, err := runtime.readState("beta")
	if err != nil {
		t.Fatal(err)
	}
	if after.LastSuccess <= before.LastSuccess {
		t.Fatalf("refresh left last success at %d", after.LastSuccess)
	}
	if head := testLedgerGit(t, runtime, peerBare, "rev-parse", "main"); head != peerHead {
		t.Fatalf("peer tip changed during local refresh: %s", head)
	}
	if err := runtime.syncPeer(t.Context(), "beta"); err != nil {
		t.Errorf("sync to the previously observed peer head: %v", err)
	}
	if after.LastHead != before.LastHead {
		t.Errorf("refresh recorded head %s, want prior %s", after.LastHead, before.LastHead)
	}
}

func TestRefreshSharedMergesVerifiedTipWhenTrackingRefChanges(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	root := testkit.TempDir(t)
	writer := filepath.Join(root, "writer")
	testLedgerGit(t, runtime, "", "clone", "-q", runtime.sharedBare, writer)
	testLedgerCommit(t, runtime, writer, "fetched history")
	fetched := testLedgerGit(t, runtime, writer, "rev-parse", "main")
	testLedgerGit(t, runtime, writer, "push", "-q", "origin", "main")
	testLedgerCommit(t, runtime, writer, "later history")
	later := testLedgerGit(t, runtime, writer, "rev-parse", "main")
	testLedgerGit(t, runtime, runtime.shared, "fetch", "-q", writer, "main")
	testLedgerCommit(t, runtime, runtime.shared, "unpublished local history")
	local := ledgerHead(t, runtime)

	runtime.git = filepath.Join(root, "git")
	testkit.WriteFile(t, runtime.git, []byte(`#!/bin/sh
set -eu
case "$*" in
    *" merge -q -S "*)
        git -C "$2" update-ref refs/remotes/origin/main `+shellquote.Word(later)+`
        ;;
esac
exec git "$@"
`), 0o700)

	if err := runtime.refreshShared(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tip := testLedgerGit(t, runtime, runtime.shared, "rev-parse", "origin/main"); tip != later {
		t.Fatalf("tracking ref = %s, want moved tip %s", tip, later)
	}
	if parents := testLedgerGit(t, runtime, runtime.shared, "show", "-s", "--format=%P", "main"); parents != local+" "+fetched {
		t.Fatalf("merge parents = %s, want local %s and verified %s", parents, local, fetched)
	}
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

// A fetch by another sync can move the peer ref between validation and merge;
// the sync merges the commit it validated.
func TestSyncMergesTheValidatedPeerCommit(t *testing.T) {
	runtime, _ := pqLedgerFixture(t)
	pqPeer(t, runtime, "host-beta", true)
	peerBare := testPeerLedger(t, runtime)
	unchecked := filepath.Join(testkit.TempDir(t), "unchecked")
	testLedgerGit(t, runtime, "", "clone", "-q", peerBare, unchecked)
	testLedgerGit(t, runtime, unchecked, "-c", "user.name=fixture", "-c", "user.email=fixture@subyard.invalid",
		"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "unchecked history")
	testLedgerGit(t, runtime, runtime.shared, "fetch", "-q", unchecked, "main:refs/unchecked")
	swapped := testLedgerGit(t, runtime, runtime.shared, "rev-parse", "refs/unchecked")
	git := filepath.Join(testkit.TempDir(t), "git")
	testkit.WriteFile(t, git, []byte(`#!/bin/sh
case " $* " in
    *" merge "*) command git -C `+shellquote.Word(runtime.shared)+` update-ref refs/remotes/keys/beta `+swapped+` ;;
esac
exec git "$@"
`), 0o700)
	runtime.git = git
	if err := runtime.syncPeer(t.Context(), "beta"); err != nil {
		t.Fatalf("sync while the peer ref moved: %v", err)
	}
	runtime.git = "git"
	if _, err := runtime.gitRun(t.Context(), runtime.shared, "merge-base", "--is-ancestor", swapped, "HEAD"); err == nil {
		t.Fatal("sync merged a peer commit it did not validate")
	}
}
