package credentialruntime

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestSyncLocalPushRejection(t *testing.T) {
	tests := []struct {
		name         string
		advances     int
		pushAttempts int
		wantError    string
	}{
		{name: "recovers", advances: 1, pushAttempts: 2},
		{name: "exhausts retries", advances: 3, pushAttempts: 3, wantError: "sync did not converge after 3 attempts"},
		{name: "unrelated error", pushAttempts: 1, wantError: "permission denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			runtime, _ := pqLedgerFixture(t)
			pqPeer(t, runtime, "host-beta", true)
			root := testkit.TempDir(t)
			git := func(repo string, args ...string) string {
				t.Helper()
				output, err := runtime.gitRun(ctx, repo, args...)
				if err != nil {
					t.Fatalf("git %v: %v", args, err)
				}
				return strings.TrimSpace(string(output))
			}
			commit := func(repo, message string) {
				t.Helper()
				if _, err := runtime.gitSigned(ctx, repo, "commit", "-q", "--allow-empty", "-m", message); err != nil {
					t.Fatal(err)
				}
			}
			peerBare := filepath.Join(root, "peer.git")
			peerCheckout := filepath.Join(root, "peer")
			writer := filepath.Join(root, "writer")
			git("", "clone", "-q", "--bare", runtime.sharedBare, peerBare)
			git("", "clone", "-q", peerBare, peerCheckout)
			git("", "clone", "-q", runtime.sharedBare, writer)
			commit(peerCheckout, "peer history")
			peerHead := git(peerCheckout, "rev-parse", "main")
			git(peerCheckout, "push", "-q", "origin", "main")
			for attempt := 1; attempt <= tt.advances; attempt++ {
				commit(writer, fmt.Sprintf("concurrent inbound push %d", attempt))
				git(writer, "branch", fmt.Sprintf("advance-%d", attempt))
			}
			writerHead := git(writer, "rev-parse", "main")
			runtime.config.Dispatcher = filepath.Join(root, "yard")
			testkit.WriteFile(t, runtime.config.Dispatcher, []byte(`#!/bin/sh
case "$4" in
    bare-path) printf '%s\n' `+shellquote.Word(peerBare)+` ;;
    pq-statements) printf '%s\n' '{"schemaVersion":1,"statements":[]}' ;;
    pq-statements-import|refresh) ;;
    *) exit 2 ;;
esac
`), 0o700)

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
        printf 'permission denied\n' >&2
        exit 1
    fi
    if [ "$attempt" -le %d ]; then
        git -C %s push -q origin "advance-$attempt:main"
    fi
fi
exec git "$@"
`, shellquote.Word("-C "+runtime.shared+" -c core.hooksPath=/dev/null push -q origin main"),
				shellquote.Word(count), tt.advances, tt.advances, shellquote.Word(writer))), 0o700)

			err := runtime.syncPeer(ctx, "beta")
			if tt.wantError == "" && err != nil || tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("sync error = %v, want %q", err, tt.wantError)
			}
			if got := strings.TrimSpace(string(mustRead(t, count))); got != strconv.Itoa(tt.pushAttempts) {
				t.Fatalf("local pushes = %s, want %d", got, tt.pushAttempts)
			}
			if tt.advances == 0 {
				return
			}
			if err != nil {
				if err := runtime.syncPeer(ctx, "beta"); err != nil {
					t.Fatalf("sync after exhaustion: %v", err)
				}
			}
			head := git(runtime.sharedBare, "rev-parse", "main")
			if peer := git(peerBare, "rev-parse", "main"); peer != head {
				t.Fatalf("peer head = %s, local bare head = %s", peer, head)
			}
			git(runtime.shared, "merge-base", "--is-ancestor", peerHead, head)
			git(runtime.shared, "merge-base", "--is-ancestor", writerHead, head)
		})
	}
}
