package testkit

import (
	"os"
	"path/filepath"
	"testing"
)

// CredentialLedgerGit installs dir/git, a git that reports every credential
// record in a ledger checkout as committed and does nothing else, and returns
// its path for SUBYARD_GIT_BIN.
func CredentialLedgerGit(t testing.TB, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "git")
	WriteFile(t, path, []byte(`#!/bin/sh
while [ "$1" = -C ] || [ "$1" = -c ]; do [ "$1" = -C ] && cd "$2"; shift 2; done
case "$1" in
    rev-parse) find records -name '*.json' 2>/dev/null | sort | cksum ;;
    ls-tree) find records -name '*.json' 2>/dev/null ;;
esac
`), 0o700)
	return path
}
