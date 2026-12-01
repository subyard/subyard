package testkit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Reserve space for the fixture directory and the longest socket suffix.
const socketDirPrefix = "sy-"
const maxSocketBaseBytes = 107 - len("/"+socketDirPrefix+"0123456789"+"/storage-pools/default/virtual-machines/builder/qemu.sock")

func hostTempBase() string {
	if scope, err := filepath.EvalSymlinks(os.Getenv("SUBYARD_RUN_TEMP")); err == nil && strings.HasPrefix(scope, "/tmp/") {
		if info, err := os.Stat(scope); err == nil && info.IsDir() {
			return scope
		}
	}
	return "/tmp"
}

// UseHostTempDir keeps Git fixtures outside managed workspaces.
func UseHostTempDir(t testing.TB) {
	t.Helper()
	base := hostTempBase()
	t.Setenv("TMPDIR", base)
	// Go 1.26 also uses GOTMPDIR for testing.T.TempDir.
	t.Setenv("GOTMPDIR", base)
}

// SocketDir creates a private fixture directory with space for Unix socket names.
func SocketDir(t testing.TB) string {
	t.Helper()
	base := hostTempBase()
	for _, base := range []string{base, "/tmp"} {
		if len(base) > maxSocketBaseBytes {
			continue
		}
		path, err := os.MkdirTemp(base, socketDirPrefix)
		if err != nil {
			continue
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(path); err != nil {
				t.Error(err)
			}
		})
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Fatal("could not create a short, private Unix socket fixture directory")
	return ""
}

// TempDir creates a private fixture root independent of the caller's umask.
func TempDir(t testing.TB) string {
	t.Helper()
	path := t.TempDir()
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// WriteFile gives a fixture its exact mode, including when replacing an existing file.
func WriteFile(t testing.TB, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
