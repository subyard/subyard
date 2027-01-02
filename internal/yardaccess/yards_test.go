package yardaccess

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

const (
	yardA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	yardB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

func ownedBy(id string) func(YardEntry) bool {
	return func(entry YardEntry) bool { return entry.ID == id }
}

// Lines for computers and for yards stay apart in a file the guest wrote: the
// commands for one never change or hide a line of the other.
func TestYardLinesInAHostileFile(t *testing.T) {
	const source, address = "127.0.0.1,::1", "10.80.0.3"
	key, other := testKey(t, 1), testKey(t, 2)
	intact := renderYard(address, yardA, "agents", key)
	lines := []string{
		render(source, "laptop", key),
		intact,
		strings.Replace(intact, ",no-port-forwarding", "", 1),
		strings.Replace(intact, address, "10.80.0.*", 1),
		renderYard(address, "not-an-id", "agents", key),
		renderYard(address, yardB, "x\x1b[31m\u202e"+strings.Repeat("y", 200), other),
		renderYard("999.80.0.3", yardB, "web", other),
		"# " + intact,
		other.text + " " + marker + yardMarker + yardA + ":agents",
		key.text + " by hand",
	}
	file := File{contents: []byte(strings.Join(lines, "\n") + "\n"), present: true}
	var states []string
	for _, entry := range file.Yards() {
		states = append(states, entry.Yard+" "+entry.Status)
		if strings.ContainsAny(entry.Yard, "\x1b\u202e") {
			t.Errorf("unsafe yard %q", entry.Yard)
		}
	}
	want := []string{"agents active", "agents changed", "agents changed", "agents changed", "x[31m" + strings.Repeat("y", 59) + " changed", "web changed"}
	if !slices.Equal(states, want) {
		t.Errorf("states=%q", states)
	}
	if entries, _, others := file.Entries(source, ""); len(entries) != 2 || others != 1 {
		t.Errorf("computers=%+v others=%d", entries, others)
	}
	without := func(drop ...int) string {
		var kept strings.Builder
		for index, line := range lines {
			if !slices.Contains(drop, index) {
				kept.WriteString(line + "\n")
			}
		}
		return kept.String()
	}
	if change := file.Without(key.Fingerprint, source); string(change.next) != without(0) || !change.Unmarked {
		t.Errorf("revoke of a computer: %q", change.next)
	}
	if change := file.WithoutYard(ownedBy(yardA), ""); string(change.next) != without(1, 2, 3) || !change.Unmarked || len(change.Yards) != 3 {
		t.Errorf("revoke of a yard: %q", change.next)
	}
	if change := file.Renewed("10.0.0.1"); change.Changed {
		t.Errorf("init changed a line: %q", change.next)
	}
	added := file.WithYard(yardA, "agents", address, key, ownedBy(yardA))
	if !added.Changed || string(added.next) != without(1, 2, 3)+intact+"\n" {
		t.Errorf("add: %q", added.next)
	}
	again := File{contents: added.next, present: true}
	if change := again.WithYard(yardA, "agents", address, key, ownedBy(yardA)); change.Changed {
		t.Error("a repeated add changes the file")
	}
	if change := (File{contents: []byte(intact), present: true}).WithYard(yardB, "b", address, other, ownedBy(yardB)); string(change.next) != intact+"\n"+renderYard(address, yardB, "b", other)+"\n" {
		t.Errorf("add behind a line without an end: %q", change.next)
	}
}

func testTarget(t *testing.T, id, alias string, seed byte) Target {
	return Target{ID: id, Alias: alias, Address: "10.80.0.2", User: "dev", HostKey: testKey(t, seed)}
}

// Only blocks exactly as written are kept; every other text in the managed
// file is dropped with the next write.
func TestClientConfigurationKeepsOnlyItsOwnBlocks(t *testing.T) {
	targets := []Target{testTarget(t, yardA, "web", 1), testTarget(t, yardB, "db", 2)}
	config, known := renderClient(targets)
	if got := parseTargets(config); !slices.Equal(got, targets) {
		t.Fatalf("targets=%+v", got)
	}
	client := Client{config: rootFile{config, true}, knownHosts: rootFile{known, true}}
	if !client.Holds([]Target{targets[1], targets[0]}) || client.Holds(targets[:1]) || client.Holds(nil) || !(Client{}).Holds(nil) {
		t.Error("the files do not hold exactly their targets")
	}
	for name, spoiled := range map[string]string{
		"proxy":     strings.Replace(string(config), "    Port 22\n", "    Port 22\n    ProxyCommand id\n", 1),
		"host key":  strings.Replace(string(config), "StrictHostKeyChecking yes", "StrictHostKeyChecking no", 1),
		"alias":     strings.Replace(string(config), "Host web", "Host *", 1),
		"duplicate": strings.Replace(string(config), "Host web", "Host db", 1),
	} {
		got := parseTargets([]byte(spoiled))
		if name == "duplicate" {
			if len(got) != 1 {
				t.Errorf("%s: %+v", name, got)
			}
		} else if !slices.Equal(got, targets[1:]) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	for _, alias := range []string{"", "*", "a b", "a\nProxyCommand id", "-oProxyCommand=id", "!web", strings.Repeat("a", 300)} {
		if testTarget(t, yardA, alias, 1).Check() == nil {
			t.Errorf("alias %q was accepted", alias)
		}
	}
}

func TestRootFilesFollowNoLink(t *testing.T) {
	guest := testkit.NewDeveloperGuest(t)
	yard := domain.Context{DevUser: "dev"}
	// The scripts are the same for every directory; root's own needs root.
	root := testkit.TempDir(t)
	run := func(stdin, script string, arguments ...string) int {
		t.Helper()
		result, _ := runAs(context.Background(), guest, yard, "dev", []byte(stdin), script, append([]string{root, configFile}, arguments...)...)
		return result.ExitCode
	}
	if err := os.Mkdir(filepath.Join(root, "ssh_config.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	path, victim := filepath.Join(root, configFile), filepath.Join(root, "victim")
	next := []byte("new\n")
	if code := run(string(next), writeRootScript, "absent", digest(next)); code != 0 {
		t.Fatalf("write: %d", code)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode: %v %v", info, err)
	}
	if code := run("newer", writeRootScript, digest([]byte("other")), digest([]byte("newer"))); code != exitChanged {
		t.Errorf("a changed file was replaced: %d", code)
	}
	if code := run("cut", writeRootScript, digest(next), digest([]byte("cut short"))); code == 0 {
		t.Error("a truncated input was written")
	}
	if contents, _ := os.ReadFile(path); !bytes.Equal(contents, next) {
		t.Errorf("contents=%q", contents)
	}
	testkit.WriteFile(t, victim, []byte("victim"), 0o600)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{"read": readRootScript, "write": writeRootScript, "remove": removeRootScript} {
		if code := run("", script, "1", "2"); code != exitLink {
			t.Errorf("%s through a link: %d", name, code)
		}
	}
	if err := os.Chmod(filepath.Join(root, "ssh_config.d"), 0o777); err != nil {
		t.Fatal(err)
	}
	if code := run("", readRootScript, "1"); code != exitForeign {
		t.Errorf("directory writable for others: %d", code)
	}
}

// The key pair is made once; what stands in its place and is no key of its
// own is replaced, and a link is not followed.
func TestYardKeyLifecycle(t *testing.T) {
	guest := testkit.NewDeveloperGuest(t)
	ctx, yard := context.Background(), domain.Context{DevUser: "dev"}
	if _, found, err := ReadYardKey(ctx, guest, yard, yardB); found || err != nil {
		t.Fatalf("found=%v err=%v", found, err)
	}
	// The yard's own authorized_keys does not concern its key files.
	authorized := filepath.Join(guest.Home, ".ssh/authorized_keys")
	if err := errors.Join(os.MkdirAll(filepath.Dir(authorized), 0o700), os.Symlink("/dev/null", authorized)); err != nil {
		t.Fatal(err)
	}
	key, err := CreateYardKey(ctx, guest, yard, yardB)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(guest.Home, ".ssh", YardKey(yardB))
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", info, err)
	}
	// The public half comes from the private key, not from a file beside it.
	testkit.WriteFile(t, path+".pub", []byte(testKey(t, 9).text), 0o600)
	if got, found, err := ReadYardKey(ctx, guest, yard, yardB); !found || err != nil || got != key {
		t.Errorf("key=%+v found=%v err=%v", got, found, err)
	}
	testkit.WriteFile(t, path, []byte("no key"), 0o600)
	if _, found, err := ReadYardKey(ctx, guest, yard, yardB); found || err != nil {
		t.Errorf("found=%v err=%v", found, err)
	}
	if replaced, err := CreateYardKey(ctx, guest, yard, yardB); err != nil || replaced == key {
		t.Errorf("replaced=%+v err=%v", replaced, err)
	}
	if err := RemoveYardKey(ctx, guest, yard, yardB); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("left %v", entries)
	}
	if err := os.Symlink("/dev/null", path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadYardKey(ctx, guest, yard, yardB); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("err=%v", err)
	}
}

// OpenSSH reads the file as intended, also before a later agent setting.
func TestClientConfigurationForOpenSSH(t *testing.T) {
	config, _ := renderClient([]Target{testTarget(t, yardB, "web", 1)})
	path := filepath.Join(testkit.TempDir(t), "config")
	testkit.WriteFile(t, path, append(config, "Host *\n    IdentityAgent /run/agent\n    ForwardAgent yes\n    User other\n"...), 0o600)
	output, err := exec.Command("ssh", "-G", "-F", path, "--", "web").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hostname 10.80.0.2", "user dev", "identitiesonly yes", "identityagent none", "forwardagent no",
		"stricthostkeychecking true", "hostkeyalias subyard-" + yardB, "userknownhostsfile /etc/ssh/subyard-yards.known_hosts",
		"globalknownhostsfile /dev/null", "updatehostkeys false"} {
		if !strings.Contains("\n"+string(output), "\n"+want+"\n") {
			t.Errorf("ssh does not read %q", want)
		}
	}
}
