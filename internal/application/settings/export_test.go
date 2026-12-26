package settings

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/sys/unix"
)

func TestWriteExportedFileKeepsFinalSymlink(t *testing.T) {
	root := testkit.TempDir(t)
	target := filepath.Join(root, "dotfiles", "config.env")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, target, []byte("OLD=1\n"), 0o644)
	link := filepath.Join(root, "checkout", "config.env")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeExportedFile(link, []byte("NEW=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("final symlink replaced: %v %v", info, err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("target metadata: %v %v", info, err)
	}
	if content, _ := os.ReadFile(target); string(content) != "NEW=1\n" {
		t.Fatalf("target content %q", content)
	}

	dangling := filepath.Join(root, "checkout", "missing.env")
	if err := os.Symlink(filepath.Join(root, "absent", "missing.env"), dangling); err != nil {
		t.Fatal(err)
	}
	err = writeExportedFile(dangling, []byte("X=1\n"), 0o600)
	if err == nil || err.Error() != "open "+dangling+": no such file or directory" {
		t.Fatalf("dangling symlink into a missing directory: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "absent")); !os.IsNotExist(err) {
		t.Fatalf("directory behind dangling symlink: %v", err)
	}

	// The kernel fails "missing/.." with ENOENT; a lexical clean would name config.env.
	sibling := filepath.Join(root, "dotfiles", "sibling.env")
	if err := os.Symlink("missing/../config.env", sibling); err != nil {
		t.Fatal(err)
	}
	err = writeExportedFile(sibling, []byte("WRONG=1\n"), 0o600)
	if err == nil || err.Error() != "open "+sibling+": no such file or directory" {
		t.Fatalf("dot-dot through a missing directory: %v", err)
	}
	if content, _ := os.ReadFile(target); string(content) != "NEW=1\n" {
		t.Fatalf("unrelated file overwritten: %q", content)
	}

	if os.Geteuid() != 0 {
		if err := os.Chmod(target, 0o400); err != nil {
			t.Fatal(err)
		}
		err = writeExportedFile(link, []byte("RO=1\n"), 0o600)
		if err == nil || err.Error() != "open "+link+": permission denied" {
			t.Fatalf("read-only target: %v", err)
		}
		if content, _ := os.ReadFile(target); string(content) != "NEW=1\n" {
			t.Fatalf("read-only target replaced: %q", content)
		}
	}

	nested := filepath.Join(root, "checkout", "yards", "named", "config.env")
	if err := writeExportedFile(nested, []byte("Y=1\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(nested); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("new file metadata: %v %v", info, err)
	}
}

func TestWriteExportedFileNeverOpensSpecialFiles(t *testing.T) {
	root := testkit.TempDir(t)
	fifo := filepath.Join(root, "config.env")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := unix.Open(fifo, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(reader)
	if err := writeExportedFile(fifo, []byte("X=1\n"), 0o600); err == nil {
		t.Fatal("published over a FIFO")
	}
	// A writer that opened and closed the FIFO would leave POLLHUP on the reader.
	events := []unix.PollFd{{Fd: int32(reader), Events: unix.POLLIN}}
	if _, err := unix.Poll(events, 0); err != nil {
		t.Fatal(err)
	}
	if events[0].Revents&unix.POLLHUP != 0 {
		t.Fatal("export opened the FIFO before refusing it")
	}
}

func TestLegacySSHSourceCleanupRetainsDefinitionsModesAndUnrelatedOwners(t *testing.T) {
	root := testkit.TempDir(t)
	files := map[string]string{
		"hosts/owner-a/config.env":                  "# preserve\nSSH_PORT='2300'\nDEV_UID=1000\n",
		"hosts/owner-a/yards/named/config.env":      "SSH_PORT=2301\n",
		"hosts/owner-a/overrides/agents/sample/env": "SSH_PORT=asset-content\n",
		"hosts/owner-b/config.env":                  "SSH_PORT=2400\n",
		"shared/config.env":                         "DEV_SUDO=no\n",
	}
	for path, content := range files {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, full, []byte(content), 0o640)
	}
	changed, err := sanitizeLegacySSH(root, "owner-a")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changed, []string{"hosts/owner-a/config.env", "hosts/owner-a/yards/named/config.env"}) {
		t.Fatalf("cleanup paths: %#v", changed)
	}
	for path, before := range files {
		want := before
		if path == "hosts/owner-a/config.env" {
			want = "# preserve\nDEV_UID=1000\n"
		}
		if path == "hosts/owner-a/yards/named/config.env" {
			want = ""
		}
		full := filepath.Join(root, path)
		if content, err := os.ReadFile(full); err != nil || string(content) != want {
			t.Fatalf("cleanup changed unrelated records/definition: %s", path)
		}
		info, err := os.Stat(full)
		if err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("cleanup mode: %s %v", path, err)
		}
	}
}

func TestWriteExportedFileReportsDirectoryTextErrors(t *testing.T) {
	root := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "file"), []byte("keep"), 0o600)
	for text, want := range map[string]string{"dir/.": "is a directory", "file/.": "not a directory"} {
		link := filepath.Join(root, "link-"+filepath.Dir(text))
		if err := os.Symlink(text, link); err != nil {
			t.Fatal(err)
		}
		err := writeExportedFile(link, []byte("X=1\n"), 0o600)
		if err == nil || err.Error() != "open "+link+": "+want {
			t.Fatalf("link to %s: %v", text, err)
		}
	}
	if content, _ := os.ReadFile(filepath.Join(root, "file")); string(content) != "keep" {
		t.Fatalf("file changed: %q", content)
	}
}
