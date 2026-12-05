package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const testWorkspaces = "/srv/workspaces"

// groupsDocument reads a groups file in tests.
type groupsDocument struct {
	Schema int          `json:"schema"`
	Groups []spaceGroup `json:"groups"`
}

// projects makes an inventory of registered projects, each with a nested checkout.
func projects(ids ...string) inventory {
	checkouts := make(map[string]checkout)
	for _, id := range ids {
		checkouts[id] = checkout{Name: strings.ToUpper(id[:1]) + id[1:], Folder: filepath.Join(testWorkspaces, id, "src")}
		checkouts[id+"/src/private"] = checkout{Name: id + "/private", Folder: filepath.Join(testWorkspaces, id, "src/private")}
	}
	return desired(checkouts)
}

// groupsHome makes a home whose groups file directory exists.
func groupsHome(t *testing.T) (string, string) {
	t.Helper()
	home := testkit.TempDir(t)
	path := groupsPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return home, path
}

// publish publishes the groups of the inventory's projects.
func publish(path string, inventory inventory) error {
	return publishGroups(path, inventory, planGroups(testWorkspaces, inventory))
}

// read returns the file at path after checking it against the mod's contract.
func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	validateGroups(t, data)
	return data
}

// groupsIn returns the raw groups of a file in order.
func groupsIn(t *testing.T, data []byte) []json.RawMessage {
	t.Helper()
	var document struct{ Groups []json.RawMessage }
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("groups file %s: %v", data, err)
	}
	return document.Groups
}

// groupIDs lists the group IDs of a file, prefixing Subyard's with "+".
func groupIDs(t *testing.T, data []byte) []string {
	t.Helper()
	var ids []string
	for _, raw := range groupsIn(t, data) {
		var group map[string]json.RawMessage
		if err := json.Unmarshal(raw, &group); err != nil {
			t.Fatal(err)
		}
		var id string
		_ = json.Unmarshal(group["id"], &id)
		if _, own := group[groupMarkKey]; own {
			id = "+" + id
		}
		ids = append(ids, id)
	}
	return ids
}

func captureStdout(t *testing.T, run func() error) (string, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = writer
	done := make(chan []byte)
	go func() {
		data, _ := io.ReadAll(reader)
		done <- data
	}()
	runErr := run()
	os.Stdout = old
	writer.Close()
	output := <-done
	reader.Close()
	return string(output), runErr
}

func status(t *testing.T, home string) string {
	t.Helper()
	output, err := captureStdout(t, func() error { return reportGroups(home) })
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func counts(own, other int) string {
	return fmt.Sprintf("Project groups: %d from Subyard, %d other in ~/.config/herdr-grouped-spaces/groups.json\n", own, other)
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

func TestGroupsOnePerRegisteredProject(t *testing.T) {
	got := planGroups(testWorkspaces, projects("beta", "alpha"))
	want := []spaceGroup{
		{ID: "alpha", Title: "Alpha", Main: "/srv/workspaces/alpha/src", Folders: []string{"/srv/workspaces/alpha"}, Mark: groupMark{Project: "alpha"}},
		{ID: "beta", Title: "Beta", Main: "/srv/workspaces/beta/src", Folders: []string{"/srv/workspaces/beta"}, Mark: groupMark{Project: "beta"}},
	}
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("groups:\n%+v\nwant\n%+v", got, want)
	}
	_, path := groupsHome(t)
	if err := publish(path, projects("beta", "alpha")); err != nil {
		t.Fatal(err)
	}
	data := read(t, path)
	const alpha = `{
      "id": "alpha",
      "title": "Alpha",
      "main": "/srv/workspaces/alpha/src",
      "folders": [
        "/srv/workspaces/alpha"
      ],
      "x-subyard": {
        "project": "alpha"
      }
    }`
	if !bytes.HasPrefix(data, []byte("{\n  \"schema\": 1,\n  \"groups\": [\n    "+alpha+",\n")) || !bytes.HasSuffix(data, []byte("}\n  ]\n}\n")) ||
		bytes.Contains(data, []byte(`"spaces"`)) || bytes.Contains(data, []byte(`"generator"`)) {
		t.Fatalf("encoded groups: %s", data)
	}
}

func TestGroupIDsAreValidStableAndDistinct(t *testing.T) {
	long := strings.Repeat("p", 70)
	hashed := hashedGroupID(long)
	if !validGroupID(hashed) || len(hashed) != 64 || hashed != hashedGroupID(long) {
		t.Fatalf("long ID: %q", hashed)
	}
	if id := hashedGroupID("bad id/ä"); !validGroupID(id) || !strings.HasPrefix(id, "bad-id--") {
		t.Fatalf("invalid characters: %q", id)
	}
	_, path := groupsHome(t)
	// An overlong project ID, and a valid one equal to its hashed ID.
	inventory := projects(long, hashed, "ok")
	if err := publish(path, inventory); err != nil {
		t.Fatal(err)
	}
	data := read(t, path)
	ids := groupIDs(t, data)
	if len(ids) != 3 || ids[0] != "+ok" || ids[1] != "+"+hashed || ids[2] == ids[1] || !validGroupID(ids[2][1:]) {
		t.Fatalf("IDs: %v", ids)
	}
	if err := publish(path, inventory); err != nil || !bytes.Equal(read(t, path), data) {
		t.Fatalf("IDs changed: %v", err)
	}
}

// Another writer's group with the ID Subyard would use keeps it; Subyard's
// group gets the hashed ID and keeps it, also after the other group goes, until
// another group takes it.
func TestGroupIDsAvoidOtherGroups(t *testing.T) {
	_, path := groupsHome(t)
	const theirs = `{"id":"alpha","title":"Mine","folders":["/home/dev/alpha"]}`
	testkit.WriteFile(t, path, []byte(`{"schema":1,"groups":[`+theirs+`]}`), 0o600)
	inventory := projects("alpha", "beta")
	if err := publish(path, inventory); err != nil {
		t.Fatal(err)
	}
	hashed := "+" + hashedGroupID("alpha")
	data := read(t, path)
	if ids := groupIDs(t, data); !slices.Equal(ids, []string{"alpha", hashed, "+beta"}) || string(groupsIn(t, data)[0]) != theirs {
		t.Fatalf("collision: %s", data)
	}
	released := bytes.Replace(data, []byte(theirs+",\n    "), nil, 1)
	testkit.WriteFile(t, path, released, 0o600)
	before := inode(t, path)
	if err := publish(path, inventory); err != nil || inode(t, path) != before {
		t.Fatalf("released collision rewrote the file: %v", err)
	}
	taken := bytes.Replace(released, []byte("\n  ]"), []byte(`,{"id":"beta","folders":["/b"]}`+"\n  ]"), 1)
	testkit.WriteFile(t, path, taken, 0o600)
	if err := publish(path, inventory); err != nil {
		t.Fatal(err)
	}
	if ids := groupIDs(t, read(t, path)); !slices.Equal(ids, []string{hashed, "+" + hashedGroupID("beta"), "beta"}) {
		t.Fatalf("taken ID: %v", ids)
	}
}

// A project whose ID another group takes never takes the ID another project's
// group keeps.
func TestGroupIDsKeptByOtherProjectsStay(t *testing.T) {
	_, path := groupsHome(t)
	second := hashedGroupID("alpha")
	group := func(id string) string {
		return `{"id":"` + id + `","folders":["/srv/workspaces/` + id + `"],"x-subyard":{"project":"` + id + `"}}`
	}
	testkit.WriteFile(t, path, []byte(`{"schema":1,"groups":[`+group("alpha")+`,`+group(second)+`,{"id":"alpha","folders":["/a"]}]}`), 0o600)
	if err := publish(path, projects("alpha", second)); err != nil {
		t.Fatal(err)
	}
	ids := groupIDs(t, read(t, path))
	if !slices.Equal(ids, []string{"+" + hashedGroupID("alpha\x001"), "+" + second, "alpha"}) {
		t.Fatalf("IDs: %v", ids)
	}
}

func TestPublishGroupsWritesChangesAtomicallyWithExactModes(t *testing.T) {
	home := testkit.TempDir(t)
	path := groupsPath(home)
	old := syscall.Umask(0o277)
	defer syscall.Umask(old)
	if err := publish(path, desired(nil)); err != nil {
		t.Fatal(err)
	}
	for file, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700 | os.ModeDir, filepath.Join(home, ".config"): 0o700 | os.ModeDir} {
		if info, err := os.Stat(file); err != nil || info.Mode() != mode {
			t.Fatalf("%s: %v, %v", file, info.Mode(), err)
		}
	}
	if data := read(t, path); string(data) != "{\n  \"schema\": 1,\n  \"groups\": []\n}\n" {
		t.Fatalf("empty file: %q", data)
	}
	first := inode(t, path)
	if err := publish(path, desired(nil)); err != nil || inode(t, path) != first {
		t.Fatalf("unchanged groups were rewritten: %v", err)
	}
	// An interrupted write leaves the previous file and no staging file.
	groupsFault = func(point safefs.Point) error {
		if point == safefs.BeforePublish {
			return errors.New("interrupted")
		}
		return nil
	}
	err := publish(path, projects("alpha"))
	groupsFault = nil
	if err == nil || inode(t, path) != first {
		t.Fatalf("interrupted write: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("staging files remain: %v", entries)
	}
	if err := publish(path, projects("alpha")); err != nil || inode(t, path) == first {
		t.Fatalf("changed groups: %v", err)
	}
	if output := status(t, home); output != counts(1, 0) {
		t.Fatalf("status: %q", output)
	}
}

func TestPublishGroupsLeavesFilesItCannotMerge(t *testing.T) {
	for _, test := range []struct{ name, content, status string }{
		{"invalid JSON", `{"schema":1,`, "is not a JSON object"},
		{"trailing data", `{"schema":1,"groups":[]} x`, "is not a JSON object"},
		{"array", `[]`, "is not a JSON object"},
		{"newer schema", `{"schema":2,"groups":[]}`, "is not written for schema 1"},
		{"no schema", `{"groups":[{"id":"notes","folders":["/n"]}]}`, "is not written for schema 1"},
		{"no groups", `{"schema":1,"x-other":{"state":"draft"}}`, "has no groups list"},
		{"groups not a list", `{"schema":1,"groups":{}}`, "has no groups list"},
		{"groups null", `{"schema":1,"groups":null}`, "has no groups list"},
		{"too large", `{"schema":1,"groups":[],"x":"` + strings.Repeat("x", groupsBytes) + `"}`, "is larger than 1 MiB"},
		{"repeated groups", `{"schema":1,"groups":[{"id":"hand","folders":["/h"]}],"groups":[]}`, "repeats a top-level key"},
		{"repeated key spelled otherwise", `{"schema":1,"groups":[],"x-a":1,"x-\u0061":2}`, "repeats a top-level key"},
		{"names that decode alike", `{"schema":1,"groups":[],"\ud800":1,"\ud801":2}`, "repeats a top-level key"},
		{"invalid UTF-8", "{\"schema\":1,\"groups\":[],\"label\":\"a\xffb\"}", "is not valid UTF-8"},
		{"symlink", "", "is not a regular file"},
		{"directory", "", "is not a regular file"},
		{"fifo", "", "is not a regular file"},
		{"socket", "", "is not a regular file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, path := groupsHome(t)
			switch test.name {
			case "symlink":
				testkit.WriteFile(t, filepath.Join(home, "dotfiles.json"), []byte(`{"schema":1,"groups":[]}`), 0o600)
				if err := os.Symlink(filepath.Join(home, "dotfiles.json"), path); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			case "socket":
				home = testkit.SocketDir(t)
				path = groupsPath(home)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				listener, err := net.Listen("unix", path)
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
			default:
				testkit.WriteFile(t, path, []byte(test.content), 0o644)
			}
			before := inode(t, path)
			if err := publish(path, projects("alpha")); err != nil || inode(t, path) != before {
				t.Fatalf("file replaced: %v", err)
			}
			if test.content != "" {
				if data, _ := os.ReadFile(path); string(data) != test.content {
					t.Fatalf("file changed: %s", data)
				}
			}
			want := "Project groups: ~/.config/herdr-grouped-spaces/groups.json " + test.status + "; Subyard leaves it unchanged\n"
			if output := status(t, home); output != want {
				t.Fatalf("status: %q", output)
			}
		})
	}
}

// Subyard changes only its own groups: every other group keeps its bytes and
// place through adds, renames and removals, other top-level keys stay as read,
// and Subyard's new groups go last.
func TestPublishGroupsKeepsOtherGroupsByteIdentical(t *testing.T) {
	home, path := groupsHome(t)
	const hand = `{ "id": "notes",
      "title": "Notes é", "color": "ansi4", "folders": ["/home/dev/notes"], "x-future": {"weight": 1.50, "list": [1e3]} }`
	const script = `{"id":"tools","folders":["/home/dev/tools"],"x-my-tool":{"rev":7}}`
	testkit.WriteFile(t, path, []byte(`{"generator":"my-tool 2.3","groups":[`+hand+`],"schema":1,"x-my-tool":{"seen":["a<b"]},"x-\u0061" : 1.00}`), 0o600)
	// With no groups of its own to add, Subyard leaves the file.
	before := inode(t, path)
	if err := publish(path, desired(nil)); err != nil || inode(t, path) != before {
		t.Fatalf("file without Subyard groups rewritten: %v", err)
	}
	check := func(stage string, ids []string, others ...string) []byte {
		t.Helper()
		data := read(t, path)
		groups := groupsIn(t, data)
		kept := 0
		for _, raw := range groups {
			if !bytes.Contains(raw, []byte(`"`+groupMarkKey+`"`)) {
				if string(raw) != others[kept] {
					t.Fatalf("%s: other group changed: %s", stage, raw)
				}
				kept++
			}
		}
		if !slices.Equal(groupIDs(t, data), ids) || kept != len(others) ||
			!bytes.HasSuffix(data, []byte("],\n  \"generator\": \"my-tool 2.3\",\n  \"x-my-tool\": {\"seen\":[\"a<b\"]},\n  \"x-\\u0061\": 1.00\n}\n")) {
			t.Fatalf("%s: %s", stage, data)
		}
		return data
	}
	if err := publish(path, projects("alpha", "beta")); err != nil {
		t.Fatal(err)
	}
	data := check("add", []string{"notes", "+alpha", "+beta"}, hand)
	// Another writer adds its group later.
	testkit.WriteFile(t, path, bytes.Replace(data, []byte("\n  ]"), []byte(",\n    "+script+"\n  ]"), 1), 0o600)
	// A renamed project changes in place, a removed one goes, a new one goes last; the next
	// publishes change nothing.
	renamed := projects("alpha", "gamma")
	renamed.Checkouts["alpha"] = checkout{Name: "Alpha renamed", Folder: renamed.Checkouts["alpha"].Folder}
	var settled uint64
	for round := range 3 {
		if err := publish(path, renamed); err != nil {
			t.Fatal(err)
		}
		data = check("rename", []string{"notes", "+alpha", "tools", "+gamma"}, hand, script)
		if round > 0 && inode(t, path) != settled {
			t.Fatalf("round %d rewrote the file", round)
		}
		settled = inode(t, path)
	}
	if !bytes.Contains(groupsIn(t, data)[1], []byte(`"Alpha renamed"`)) {
		t.Fatalf("rename: %s", data)
	}
	if output := status(t, home); output != counts(2, 2) {
		t.Fatalf("status: %q", output)
	}
	for round := range 3 {
		if err := publish(path, desired(nil)); err != nil {
			t.Fatal(err)
		}
		check("remove", []string{"notes", "tools"}, hand, script)
		if round > 0 && inode(t, path) != settled {
			t.Fatalf("round %d rewrote the file", round)
		}
		settled = inode(t, path)
	}
	if output := status(t, home); output != counts(0, 2) {
		t.Fatalf("status without projects: %q", output)
	}
}

// Only a group's own x-subyard key makes it Subyard's, whatever its value:
// not another spelling, the generator, a top-level x-subyard, nor an ID, title
// or folders equal to a project's.
func TestGroupOwnershipIsTheGroupMarkKey(t *testing.T) {
	home, path := groupsHome(t)
	const lookalike = `{"id":"alpha","title":"Alpha","main":"/srv/workspaces/alpha/src","folders":["/srv/workspaces/alpha"]}`
	const spelled = `{"id":"other","folders":["/o"],"X-Subyard":{"project":"beta"}}`
	content := `{"schema":1,"generator":"subyard","groups":[` +
		`{"id":"m1","folders":["/m"],"x-subyard":{}},` + lookalike + `,` +
		`{"id":"m2","folders":["/m"],"x-subyard":null},{"id":"m3","folders":["/m"],"x-subyard":1.0},` + spelled +
		`,{"id":"m4","folders":["/m"],"x-subyard":{"project":"gone"}}],"x-subyard":{"omittedGroups":1}}`
	testkit.WriteFile(t, path, []byte(content), 0o600)
	if output := status(t, home); output != counts(4, 2) {
		t.Fatalf("status: %q", output)
	}
	for round := range 2 {
		if err := publish(path, desired(nil)); err != nil {
			t.Fatal(err)
		}
		data := read(t, path)
		if groups := groupsIn(t, data); len(groups) != 2 || string(groups[0]) != lookalike || string(groups[1]) != spelled ||
			!bytes.HasSuffix(data, []byte("\"generator\": \"subyard\",\n  \"x-subyard\": {\"omittedGroups\":1}\n}\n")) {
			t.Fatalf("round %d: %s", round, data)
		}
	}
	if output := status(t, home); output != counts(0, 2) {
		t.Fatalf("status after: %q", output)
	}
}

// A project that a scan problem hides keeps its group as written; one proven
// absent loses it.
func TestGroupsKeepProjectsHiddenByScanProblems(t *testing.T) {
	partial := desired(nil)
	partial.Partial = true
	kept := desired(nil)
	kept.Kept = map[string]bool{"example": true}
	const group = `{"id":"example","title":"Old","folders":["/srv/workspaces/example"],"x-subyard":{"project":"example"}}`
	for name, test := range map[string]struct {
		inventory inventory
		kept      bool
	}{"partial scan": {partial, true}, "project problem": {kept, true}, "proven absent": {desired(nil, "example"), false}} {
		t.Run(name, func(t *testing.T) {
			_, path := groupsHome(t)
			testkit.WriteFile(t, path, []byte(`{"schema":1,"groups":[`+group+`]}`), 0o600)
			if err := publish(path, test.inventory); err != nil {
				t.Fatal(err)
			}
			if groups := groupsIn(t, read(t, path)); test.kept != (len(groups) == 1 && string(groups[0]) == group) || !test.kept && len(groups) != 0 {
				t.Fatalf("groups: %s", groups)
			}
		})
	}
}

// Subyard refuses a change that would make the file larger than Herdr reads,
// and leaves a full file it has nothing to change in.
func TestGroupsOverTheSizeLimit(t *testing.T) {
	home, path := groupsHome(t)
	if err := publish(path, projects("alpha")); err != nil {
		t.Fatal(err)
	}
	data := read(t, path)
	head := bytes.TrimSuffix(data, []byte("\n}\n"))
	padding := groupsBytes - len(head) - len(",\n  \"x-pad\": \"\"\n}\n")
	full := append(head, []byte(",\n  \"x-pad\": \""+strings.Repeat("x", padding)+"\"\n}\n")...)
	testkit.WriteFile(t, path, full, 0o600)
	if len(full) != groupsBytes {
		t.Fatalf("%d bytes", len(full))
	}
	before := inode(t, path)
	if err := publish(path, projects("alpha")); err != nil || inode(t, path) != before {
		t.Fatalf("a full file with nothing to change: %v", err)
	}
	err := publish(path, projects("alpha", "beta"))
	if err == nil || err.Error() != "Herdr project groups file is left unchanged: with Subyard's groups it would be larger than 1 MiB" || inode(t, path) != before {
		t.Fatalf("over the limit: %v", err)
	}
	if output := status(t, home); output != counts(1, 0) {
		t.Fatalf("status: %q", output)
	}
	// Removing a project makes room again.
	if err := publish(path, desired(nil)); err != nil || inode(t, path) == before {
		t.Fatalf("shrinking: %v", err)
	}
}

func TestGroupsStatusOfMissingAndUnreadableFiles(t *testing.T) {
	home, path := groupsHome(t)
	if output := status(t, home); output != "Project groups: ~/.config/herdr-grouped-spaces/groups.json is not written yet\n" {
		t.Fatalf("missing: %q", output)
	}
	testkit.WriteFile(t, path, []byte(`{"schema":1,"groups":[]}`), 0o000)
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	if _, err := captureStdout(t, func() error { return reportGroups(home) }); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("unreadable file: %v", err)
	}
	if err := publish(path, projects("alpha")); err == nil {
		t.Fatal("an unreadable file was replaced")
	}
}

// validateGroups checks data against the mod's schema, pinned in
// testdata/grouped-spaces with its source commit, and the rule the schema
// cannot express: group IDs are unique in the file.
func validateGroups(t *testing.T, data []byte) {
	t.Helper()
	if len(data) > groupsBytes {
		t.Fatalf("groups file has %d bytes", len(data))
	}
	schema, err := jsonschema.NewCompiler().Compile("testdata/grouped-spaces/groups.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Fatalf("schema: %v", err)
	}
	seen := make(map[string]bool)
	for _, raw := range groupsIn(t, data) {
		var group struct{ ID string }
		if err := json.Unmarshal(raw, &group); err != nil {
			t.Fatal(err)
		}
		if seen[group.ID] {
			t.Fatalf("group ID %q repeats in %s", group.ID, data)
		}
		seen[group.ID] = true
	}
}

// A typical file Subyard writes stays byte-identical to the golden file the
// mod's tests read; see testdata/grouped-spaces/SOURCE.md to change it.
func TestGroupsGoldenFile(t *testing.T) {
	_, path := groupsHome(t)
	testkit.WriteFile(t, path, []byte(`{"schema":1,"groups":[{"id":"alpha","title":"Mine","folders":["/home/dev/alpha"]}]}`), 0o600)
	if err := publish(path, projects("alpha", "beta")); err != nil {
		t.Fatal(err)
	}
	data := read(t, path)
	expected, err := os.ReadFile(filepath.Join("testdata", "grouped-spaces", "subyard.golden.json"))
	if err != nil || !bytes.Equal(data, expected) {
		t.Fatalf("written groups file differs from subyard.golden.json (%v); follow testdata/grouped-spaces/SOURCE.md to change the written format:\n%s", err, data)
	}
}

// Another writer that replaces the file after Subyard read it keeps its file.
func TestPublishGroupsLeavesAFileWrittenDuringTheWrite(t *testing.T) {
	_, path := groupsHome(t)
	testkit.WriteFile(t, path, []byte(`{"schema":1,"groups":[]}`), 0o600)
	const foreign = `{"schema":1,"groups":[{"id":"hand","folders":["/h"]}]}`
	groupsFault = func(point safefs.Point) error {
		if point == safefs.AfterStage {
			testkit.WriteFile(t, path+".new", []byte(foreign), 0o600)
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	defer func() { groupsFault = nil }()
	if err := publish(path, projects("alpha")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != foreign {
		t.Fatalf("a concurrently written file was replaced: %s", data)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("staging files remain: %v", entries)
	}
}

// Through sync, restore and project removal another writer's group stays first.
func TestSyncKeepsOtherWritersGroups(t *testing.T) {
	useLibrary(t)
	home, _ := groupsHome(t)
	t.Setenv("HOME", home)
	root := projectFixture(t)
	const theirs = `{"id":"example","folders":["/home/dev/example"],"x-owner":{"by":"hand"}}`
	testkit.WriteFile(t, groupsPath(home), []byte(`{"schema":1,"groups":[`+theirs+`]}`), 0o600)
	herdr := &fakeHerdr{}
	socket := herdr.serve(t)
	check := func(stage string, own ...string) {
		t.Helper()
		data := read(t, groupsPath(home))
		if groups := groupsIn(t, data); len(groups) == 0 || string(groups[0]) != theirs ||
			!slices.Equal(groupIDs(t, data), append([]string{"example"}, own...)) {
			t.Fatalf("%s: %s", stage, data)
		}
	}
	renamed := "+" + hashedGroupID("example")
	if err := syncProjects(socket, root, false, false); err != nil {
		t.Fatal(err)
	}
	check("sync", renamed)
	if err := syncProjects(socket, root, true, false); err != nil {
		t.Fatal(err)
	}
	check("restore", renamed)
	if err := os.RemoveAll(filepath.Join(root, "example")); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"removal", "after removal"} {
		if err := syncProjects(socket, root, false, false); err != nil {
			t.Fatal(err)
		}
		check(stage)
	}
}
