package yardaccess

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/crypto/ssh"
)

func testKey(t *testing.T, seed byte) Key {
	t.Helper()
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	public, err := ssh.NewPublicKey(private.Public())
	if err != nil {
		t.Fatal(err)
	}
	return newKey(public)
}

func TestParseKeyAcceptsOnlyOneBareKey(t *testing.T) {
	key := testKey(t, 1)
	blob := strings.Fields(key.text)[1]
	for _, input := range []string{key.text, key.text + " me@laptop", "  " + key.text} {
		if parsed, err := ParseKey(input); err != nil || parsed != key {
			t.Errorf("%q: %v %v", input, parsed, err)
		}
	}
	for name, input := range map[string]string{
		"empty": "", "no blob": "ssh-ed25519", "options": `command="id" ` + key.text,
		"type mismatch": "ssh-rsa " + blob, "two lines": key.text + "\n" + key.text,
		"trailing newline": key.text + "\n", "carriage return": key.text + "\r", "nul": key.text + "\x00",
		"dsa": "ssh-dss " + blob, "certificate": "ssh-ed25519-cert-v01@openssh.com " + blob,
		"private": "-----BEGIN OPENSSH PRIVATE KEY-----", "oversized": key.text + " " + strings.Repeat("a", maxKeyBytes),
	} {
		if _, err := ParseKey(input); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestSourcePerYardKind(t *testing.T) {
	if source, err := Source(domain.YardContainer, nil); err != nil || source != "127.0.0.1,::1" {
		t.Errorf("container: %q %v", source, err)
	}
	if source, err := Source(domain.YardVM, map[string]string{"ipv4.address": "10.20.30.1/24"}); err != nil || source != "10.20.30.1" {
		t.Errorf("vm: %q %v", source, err)
	}
	for _, address := range []string{"", "none", "auto", "fd00::1/64", "10.20.30.1"} {
		if source, err := Source(domain.YardVM, map[string]string{"ipv4.address": address}); err == nil {
			t.Errorf("bridge address %q gave source %q", address, source)
		}
	}
}

// The guest can write anything into the file. Only marked lines are listed,
// and no change touches a byte of the others.
func TestHostileFileKeepsForeignLines(t *testing.T) {
	const source = "10.0.0.1"
	owner, mine, other, foreign := testKey(t, 1), testKey(t, 2), testKey(t, 3), testKey(t, 4)
	foreignLines := []string{
		"# subyard-access:comment " + mine.text,
		owner.text,
		`command="echo subyard-access:x",from="*" ` + foreign.text + " by hand",
		foreign.text + " not-subyard-access:x",
		"\x1b]0;title\x07 \xff\xfe garbage \x00",
		`from="unterminated ` + mine.text,
		mine.text + " added by hand",
		"",
		strings.Repeat("x", 20000),
	}
	marked := []string{
		render(source, "laptop", mine),
		render("10.9.9.9", "old", other),
		`from="*" ` + other.text + " " + marker + "widened",
		render(source, "x", foreign) + "\x1b[31m\u202e" + strings.Repeat("y", 200),
	}
	file := File{contents: []byte(strings.Join(foreignLines, "\n") + "\n" + strings.Join(marked, "\n")), present: true}

	entries, omitted, others := file.Entries(source, owner.Fingerprint)
	want := []Entry{
		{mine.Fingerprint, "ssh-ed25519", "laptop", source, StatusActive},
		{other.Fingerprint, "ssh-ed25519", "old", "10.9.9.9", StatusStale},
		{other.Fingerprint, "ssh-ed25519", "widened", "", StatusChanged},
		{foreign.Fingerprint, "ssh-ed25519", "x[31m" + strings.Repeat("y", 59), "", StatusChanged},
	}
	if !slices.Equal(entries, want) || omitted != 0 || others != 3 {
		t.Fatalf("entries=%+v others=%d", entries, others)
	}
	prefix := strings.Join(foreignLines, "\n") + "\n"
	check := func(name string, change Change, lines ...string) {
		t.Helper()
		if !change.Changed || string(change.next) != prefix+strings.Join(lines, "\n") {
			t.Errorf("%s: changed=%v\n%q", name, change.Changed, change.next)
		}
	}
	revoked := file.Without(mine.Fingerprint, source)
	check("revoke", revoked, marked[1:]...)
	if !revoked.Unmarked {
		t.Error("the plan hides the line that still admits the key")
	}
	check("revoke both lines", file.Without(other.Fingerprint, source), marked[0], marked[3])
	check("renew", file.Renewed(source), marked[0], render(source, "old", other), marked[2], marked[3])
	check("add over old lines", file.With(other, "new", source), marked[0], marked[3], render(source, "new", other)+"\n")
	respaced := strings.Replace(marked[1], " ssh-", "  ssh-", 1)
	if entries, _, _ := (File{contents: []byte(respaced)}).Entries(source, ""); len(entries) != 1 || entries[0].Status != StatusChanged {
		t.Errorf("a line in another form passes for one of ours: %+v", entries)
	}
	if change := file.Without(owner.Fingerprint, source); change.Changed || !change.Unmarked {
		t.Errorf("an unmarked key can be revoked: %+v", change)
	}
	if change := file.With(mine, "laptop", source); change.Changed {
		t.Error("a repeated add plans a change")
	}
}

// A line counts as ours only with a source that we write for this kind of yard.
func TestSourcesOfOtherShapesAreChangedLines(t *testing.T) {
	key := testKey(t, 2)
	for _, row := range []struct{ current, written, status string }{
		{"10.0.0.1", "10.0.0.1", StatusActive}, {"10.0.0.1", "10.9.9.9", StatusStale},
		{"10.0.0.1", "10.0.0.1,10.9.9.9", StatusChanged}, {"10.0.0.1", loopbackSource, StatusChanged},
		{"10.0.0.1", "fd00::1", StatusChanged}, {"10.0.0.1", "10.9.9", StatusChanged},
		{loopbackSource, loopbackSource, StatusActive}, {loopbackSource, "127.0.0.1", StatusChanged},
		{loopbackSource, "10.0.0.1", StatusChanged},
	} {
		file := File{contents: []byte(render(row.written, "laptop", key) + "\n")}
		entries, _, _ := file.Entries(row.current, "")
		if len(entries) != 1 || entries[0].Status != row.status || file.Renewed(row.current).Changed != (row.status == StatusStale) {
			t.Errorf("%+v: %+v", row, entries)
		}
	}
}

func TestAddingAgainLeavesOneCurrentLine(t *testing.T) {
	const source = "10.0.0.1"
	key, other := testKey(t, 2), testKey(t, 3)
	current, kept := render(source, "laptop", key)+"\n", render(source, "other", other)+"\n"
	for name, before := range map[string]string{
		"stale":     render("10.9.9.9", "laptop", key) + "\n",
		"changed":   `from="*" ` + key.text + " " + marker + "laptop\n",
		"duplicate": current + current,
	} {
		change := (File{contents: []byte(before + kept)}).With(key, "laptop", source)
		if !change.Changed || string(change.next) != kept+current {
			t.Errorf("%s: changed=%v %q", name, change.Changed, change.next)
		}
	}
}

func TestManyLinesStayWithinBounds(t *testing.T) {
	key := testKey(t, 2)
	line := `from="*" ` + key.text + " " + marker + strings.Repeat("\U0001f511\"", 30) + "\n"
	file := File{contents: []byte(strings.Repeat(line, maxEntries+7))}
	entries, omitted, _ := file.Entries(loopbackSource, "")
	if len(entries) != maxEntries || omitted != 7 {
		t.Errorf("entries=%d omitted=%d", len(entries), omitted)
	}
	marked := file.Without(key.Fingerprint, loopbackSource).Marked
	for text, limit := range map[string]int{Describe(marked): domain.MaxOperationStepTextBytes, Labels(marked): 170} {
		if len(text) > limit || !utf8.ValidString(text) || !strings.Contains(text, " more") {
			t.Errorf("%d bytes: %s", len(text), text)
		}
	}
	two := []Entry{{Label: "a"}, {Label: "b"}}
	if Labels(two) != `"a"; "b"` {
		t.Errorf("labels=%s", Labels(two))
	}
}

func TestGuestFile(t *testing.T) {
	ctx, yard, key := context.Background(), domain.Context{DevUser: "dev"}, testKey(t, 2)
	setup := func(t *testing.T) (*testkit.DeveloperGuest, string) {
		guest := testkit.NewDeveloperGuest(t)
		return guest, filepath.Join(guest.Home, ".ssh", "authorized_keys")
	}
	add := func(guest *testkit.DeveloperGuest) error {
		file, err := Read(ctx, guest, yard)
		if err != nil {
			return err
		}
		return file.Write(ctx, guest, yard, file.With(key, "laptop", loopbackSource))
	}
	t.Run("creates and replaces privately", func(t *testing.T) {
		guest, path := setup(t)
		if err := add(guest); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o664); err != nil {
			t.Fatal(err)
		}
		file, err := Read(ctx, guest, yard)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Write(ctx, guest, yard, file.With(key, "renamed", loopbackSource)); err != nil {
			t.Fatal(err)
		}
		contents, _ := os.ReadFile(path)
		if string(contents) != render(loopbackSource, "renamed", key)+"\n" {
			t.Errorf("contents=%q", contents)
		}
		for name, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700 | os.ModeDir} {
			if info, err := os.Stat(name); err != nil || info.Mode() != mode {
				t.Errorf("%s: %v %v", name, info.Mode(), err)
			}
		}
		if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
			t.Errorf("leftovers: %v", entries)
		}
	})
	t.Run("interrupted transfer keeps the old file", func(t *testing.T) {
		guest, path := setup(t)
		if err := add(guest); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(path)
		// A killed earlier run leaves its temporary file.
		testkit.WriteFile(t, filepath.Join(filepath.Dir(path), ".authorized_keys.subyard-access"), []byte("half"), 0o600)
		file, err := Read(ctx, guest, yard)
		if err != nil {
			t.Fatal(err)
		}
		change := file.With(testKey(t, 5), "other", loopbackSource)
		guest.Truncate = 100
		if err := file.Write(ctx, guest, yard, change); err == nil {
			t.Error("a cut transfer was published")
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Errorf("after=%q", after)
		}
		if err := file.Write(ctx, guest, yard, change); err != nil {
			t.Errorf("retry: %v", err)
		}
	})
	t.Run("grown file is not written", func(t *testing.T) {
		guest, path := setup(t)
		if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, bytes.Repeat([]byte("#\n"), maxFileBytes/2), 0o600)
		if err := add(guest); err == nil || !strings.Contains(err.Error(), "would become larger") || guest.Calls != 1 {
			t.Errorf("err=%v calls=%d", err, guest.Calls)
		}
	})
	t.Run("concurrent edit wins", func(t *testing.T) {
		guest, path := setup(t)
		if err := add(guest); err != nil {
			t.Fatal(err)
		}
		file, err := Read(ctx, guest, yard)
		if err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte("edited\n"), 0o600)
		if err := file.Write(ctx, guest, yard, file.Without(key.Fingerprint, loopbackSource)); !errors.Is(err, domain.ErrPlanStale) {
			t.Errorf("err=%v", err)
		}
		if after, _ := os.ReadFile(path); string(after) != "edited\n" {
			t.Errorf("after=%q", after)
		}
	})
	for name, plant := range map[string]func(ssh, path, target string) error{
		"linked file": func(ssh, path, target string) error {
			return errors.Join(os.Mkdir(ssh, 0o700), os.WriteFile(target, []byte("target"), 0o600), os.Symlink(target, path))
		},
		"dangling file link": func(ssh, path, target string) error {
			return errors.Join(os.Mkdir(ssh, 0o700), os.Symlink(target+"-absent", path))
		},
		"linked directory": func(ssh, _, target string) error {
			return errors.Join(os.Mkdir(target, 0o700), os.Symlink(target, ssh))
		},
		"hidden directory": func(ssh, _, _ string) error { return os.Mkdir(ssh, 0) },
		"hidden home":      func(ssh, _, _ string) error { return os.Chmod(filepath.Dir(ssh), 0) },
		"named pipe": func(ssh, path, _ string) error {
			return errors.Join(os.Mkdir(ssh, 0o700), syscall.Mkfifo(path, 0o600))
		},
		"oversized": func(ssh, path, _ string) error {
			return errors.Join(os.Mkdir(ssh, 0o700), os.WriteFile(path, make([]byte, maxFileBytes+1), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			guest, path := setup(t)
			target := filepath.Join(guest.Home, "target")
			if err := plant(filepath.Dir(path), path, target); err != nil {
				t.Fatal(err)
			}
			if _, err := Read(ctx, guest, yard); err == nil {
				t.Error("read succeeded")
			}
			// The write repeats the checks: the guest can swap the path in between.
			absent := File{}
			if err := absent.Write(ctx, guest, yard, absent.With(key, "laptop", loopbackSource)); err == nil {
				t.Error("write succeeded")
			}
		})
	}
}
