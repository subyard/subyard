package testvmsruntime

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestStreamGuestFilePreservesDestinationOnShortInput(t *testing.T) {
	root := testkit.TempDir(t)
	fakeIncus := filepath.Join(root, "incus")
	testkit.WriteFile(t, fakeIncus, []byte(`#!/bin/bash
set -eu
[[ "$#" = 16 && "${*:1:9}" = "exec guest --project project --mode=non-interactive -- sh -eu -c" ]]
[[ "${11}" = subyard-install-file ]]
shift 6
umask 077
if [[ "${SHORT_INPUT:-}" = 1 ]]; then
  head -c 1 | "$@"
else
  exec "$@"
fi
`), 0700)
	source := filepath.Join(root, "source")
	payload := bytes.Repeat([]byte{0, '\n', '\r', 0xff}, 1<<20)
	testkit.WriteFile(t, source, payload, 0640)
	destination := filepath.Join(root, "guest", "engine 'with spaces'")
	if err := os.Mkdir(filepath.Dir(destination), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, destination, []byte("old engine"), 0600)
	old, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	transfer := func(short string) error {
		return streamGuestFile(context.Background(), ProcessRunner{}, fakeIncus, "project", "guest",
			[]string{"SHORT_INPUT=" + short}, source, destination, "", "", "no")
	}
	if err := transfer("1"); err == nil || !strings.Contains(err.Error(), "incomplete guest file transfer") {
		t.Fatalf("short input error = %v", err)
	}
	if body, err := os.ReadFile(destination); err != nil || string(body) != "old engine" {
		t.Fatalf("short input changed installed bytes: %q, %v", body, err)
	}
	if err := transfer("0"); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(destination); err != nil || !bytes.Equal(body, payload) {
		t.Fatalf("installed %d bytes, want %d: %v", len(body), len(payload), err)
	}
	if body, err := io.ReadAll(old); err != nil || string(body) != "old engine" {
		t.Fatalf("replacement overwrote the old inode: %q, %v", body, err)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	if info.Mode().Perm() != 0640 || int(stat.Uid) != os.Getuid() || int(stat.Gid) != os.Getgid() {
		t.Fatalf("installed mode = %04o, owner = %d:%d", info.Mode().Perm(), stat.Uid, stat.Gid)
	}
	entries, err := os.ReadDir(filepath.Dir(destination))
	if err != nil || len(entries) != 1 {
		t.Fatalf("guest staging files remain: %v, %v", entries, err)
	}
}
