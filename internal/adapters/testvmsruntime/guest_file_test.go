package testvmsruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestStreamGuestFilePublishesOnlyCompleteInput(t *testing.T) {
	root := testkit.TempDir(t)
	fakeIncus := filepath.Join(root, "incus")
	testkit.WriteFile(t, fakeIncus, []byte(`#!/bin/bash
set -eu
[[ "$#" = 16 && "${*:1:9}" = "exec guest --project project --mode=non-interactive -- sh -eu -c" ]]
[[ "${11}" = subyard-install-file ]]
shift 6
umask 077
export PATH="${0%/*}:$PATH"
if [[ "${SHORT_INPUT:-}" = 1 ]]; then
  head -c 1 | "$@"
else
  exec "$@"
fi
`), 0700)
	testkit.WriteFile(t, filepath.Join(root, "cat"), []byte(`#!/bin/bash
set -eu
if [[ -n "${TRANSFER_SIGNAL:-}" ]]; then
  kill -s "$TRANSFER_SIGNAL" "$PPID"
  exit 0
fi
exec /bin/cat "$@"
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
	transfer := func(short, signal string) error {
		return streamGuestFile(context.Background(), ProcessRunner{}, fakeIncus, "project", "guest",
			[]string{"SHORT_INPUT=" + short, "TRANSFER_SIGNAL=" + signal}, source, destination, "", "", "no")
	}
	err = transfer("1", "")
	if message := fmt.Sprint(err); !strings.HasPrefix(message, "staging "+destination+" into guest: ") ||
		!strings.Contains(message, "incomplete guest file transfer") || strings.Contains(message, "\n") {
		t.Errorf("short input error = %v", err)
	}
	for _, interrupted := range []struct {
		signal string
		status int
	}{
		{"HUP", 129},
		{"INT", 130},
		{"TERM", 143},
	} {
		t.Run(interrupted.signal, func(t *testing.T) {
			err := transfer("0", interrupted.signal)
			var command *CommandError
			if !errors.As(err, &command) || command.ExitCode != interrupted.status {
				t.Errorf("want exit %d, got %v", interrupted.status, err)
			}
			entries, err := os.ReadDir(filepath.Dir(destination))
			if err != nil || len(entries) != 1 {
				t.Errorf("guest staging files remain: %v, %v", entries, err)
			}
		})
	}
	if body, err := os.ReadFile(destination); err != nil || string(body) != "old engine" {
		t.Fatalf("short input changed installed bytes: %q, %v", body, err)
	}
	if err := transfer("0", ""); err != nil {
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
