package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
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

func ownedSpaces(t *testing.T, rows ...map[string]json.RawMessage) []space {
	t.Helper()
	_, spaces, err := loadLayout(jsonValue(map[string]any{"spaces": rows}))
	if err != nil {
		t.Fatal(err)
	}
	return spaces
}

func projectCheckout(id, name, path string) (string, checkout) {
	key := checkoutKey(id, path)
	folder := filepath.Join(testWorkspaces, id, "src")
	if path != "" {
		folder, name = filepath.Join(testWorkspaces, id, path), name+"/"+strings.TrimPrefix(path, "src/")
	}
	return key, checkout{Name: name, Folder: folder}
}

func testInventory(projects map[string][]string) (inventory, []map[string]json.RawMessage) {
	result := desired(nil)
	var rows []map[string]json.RawMessage
	for _, id := range slices.Sorted(maps.Keys(projects)) {
		for _, path := range append([]string{""}, projects[id]...) {
			key, value := projectCheckout(id, strings.ToUpper(id[:1])+id[1:], path)
			result.Checkouts[key] = value
			rows = append(rows, checkoutSpace(key, value))
		}
	}
	return result, rows
}

func TestGroupsFollowProjectsInLayoutOrder(t *testing.T) {
	inventory, _ := testInventory(map[string][]string{"alpha": nil, "beta": {"src/private", "wt-x"}, "gamma": nil})
	row := func(key string) map[string]json.RawMessage { return checkoutSpace(key, inventory.Checkouts[key]) }
	removed := checkoutSpace("removed", checkout{Name: "Removed", Folder: "/srv/workspaces/removed/src"})
	foreign := map[string]json.RawMessage{"id": jsonValue("user-space"), "folder": jsonValue("/srv/workspaces/alpha/src")}
	// Gamma has no space, as after a user closed it.
	spaces := ownedSpaces(t, row("beta/wt-x"), foreign, row("beta"), removed, row("alpha"), row("beta/src/private"))
	got := planGroups(testWorkspaces, inventory, spaces)
	want := groupsDocument{Schema: 1, Generator: "subyard", Groups: []spaceGroup{
		{ID: "beta", Title: "Beta", Main: "/srv/workspaces/beta/src", Folders: []string{"/srv/workspaces/beta"},
			Spaces: []string{spaceID("beta"), spaceID("beta/wt-x"), spaceID("beta/src/private")}},
		{ID: "alpha", Title: "Alpha", Main: "/srv/workspaces/alpha/src", Folders: []string{"/srv/workspaces/alpha"},
			Spaces: []string{spaceID("alpha")}},
		{ID: "gamma", Title: "Gamma", Main: "/srv/workspaces/gamma/src", Folders: []string{"/srv/workspaces/gamma"}},
	}}
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("groups:\n%+v\nwant\n%+v", got, want)
	}
	data, err := fitGroups(got)
	if err != nil || bytes.Contains(data, []byte(`"spaces": null`)) || !bytes.HasSuffix(data, []byte("}\n")) {
		t.Fatalf("encoded groups: %s, %v", data, err)
	}
}

func TestGroupIDsAreValidStableAndDistinct(t *testing.T) {
	long := strings.Repeat("p", 70)
	hashed := hashedGroupID(long)
	if !validGroupID(hashed) || len(hashed) != 64 || hashed != hashedGroupID(long) || groupID(long) != hashed {
		t.Fatalf("long ID: %q", hashed)
	}
	if id := groupID("bad id/ä"); !validGroupID(id) || !strings.HasPrefix(id, "bad-id--") {
		t.Fatalf("invalid characters: %q", id)
	}
	for _, id := range []string{"Subyard-d2dfd1fb", "a.b_c-d", strings.Repeat("x", 64)} {
		if groupID(id) != id {
			t.Fatalf("valid ID %q changed to %q", id, groupID(id))
		}
	}
	// A valid project ID equal to another project's hashed ID must not repeat it.
	projects := map[string][]string{}
	inventory, rows := testInventory(projects)
	for _, id := range []string{hashed, long} {
		key, value := projectCheckout(id, "Project", "")
		inventory.Checkouts[key] = value
		rows = append(rows, checkoutSpace(key, value))
	}
	document := planGroups(testWorkspaces, inventory, ownedSpaces(t, rows...))
	if len(document.Groups) != 2 || document.Groups[0].ID != hashed || !validGroupID(document.Groups[1].ID) ||
		document.Groups[1].ID == hashed || document.Note != nil {
		t.Fatalf("colliding IDs: %+v", document)
	}
	if title := groupTitleOf(strings.Repeat("ж", 81)); title != strings.Repeat("ж", 80) {
		t.Fatalf("title: %q", title)
	}
}

func TestGroupsRespectModLimits(t *testing.T) {
	projects := make(map[string][]string)
	for index := range 201 {
		projects[fmt.Sprintf("project-%03d", index)] = nil
	}
	nested := make([]string, 0, 500)
	for index := range 500 {
		nested = append(nested, fmt.Sprintf("wt-%03d", index))
	}
	projects["project-000"] = nested
	inventory, rows := testInventory(projects)
	document := planGroups(testWorkspaces, inventory, ownedSpaces(t, rows...))
	if len(document.Groups) != 200 || document.Groups[199].ID != "project-199" || len(document.Groups[0].Spaces) != 500 ||
		document.Groups[0].Spaces[0] != spaceID("project-000") || *document.Note != (groupsNote{OmittedGroups: 1, OmittedSpaces: 1}) {
		t.Fatalf("limits: %d groups, %d spaces, %+v", len(document.Groups), len(document.Groups[0].Spaces), document.Note)
	}
	// Space lists of the last groups go first when the file would exceed 256 KiB.
	for index := range document.Groups {
		document.Groups[index].Spaces = slices.Repeat([]string{strings.Repeat("s", 256)}, 5)
	}
	data, err := fitGroups(document)
	if err != nil || len(data) > groupsBytes {
		t.Fatalf("fit: %d bytes, %v", len(data), err)
	}
	var fitted groupsDocument
	if err := json.Unmarshal(data, &fitted); err != nil {
		t.Fatal(err)
	}
	dropped := 0
	for _, group := range fitted.Groups {
		if group.Spaces == nil {
			dropped++
		} else if dropped > 0 {
			t.Fatalf("a group before a dropped space list kept its own: %s", group.ID)
		}
	}
	if dropped == 0 || dropped == 200 || fitted.Note.OmittedSpaces != 1+5*dropped || fitted.Note.OmittedGroups != 1 {
		t.Fatalf("dropped %d space lists, note %+v", dropped, fitted.Note)
	}
	validateGroups(t, data)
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

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

func TestPublishGroupsWritesChangesAtomicallyWithExactModes(t *testing.T) {
	home := testkit.TempDir(t)
	path := groupsPath(home)
	old := syscall.Umask(0o277)
	defer syscall.Umask(old)
	inventory, rows := testInventory(map[string][]string{"alpha": {"src/private"}})
	document := planGroups(testWorkspaces, inventory, ownedSpaces(t, rows...))
	if err := publishGroups(path, document); err != nil {
		t.Fatal(err)
	}
	for file, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700 | os.ModeDir, filepath.Join(home, ".config"): 0o700 | os.ModeDir} {
		if info, err := os.Stat(file); err != nil || info.Mode() != mode {
			t.Fatalf("%s: %v, %v", file, info.Mode(), err)
		}
	}
	first := inode(t, path)
	if err := publishGroups(path, document); err != nil || inode(t, path) != first {
		t.Fatalf("unchanged groups were rewritten: %v", err)
	}
	// An interrupted write leaves the previous file and no staging file.
	changed := planGroups(testWorkspaces, inventory, nil)
	groupsFault = func(point safefs.Point) error {
		if point == safefs.BeforePublish {
			return errors.New("interrupted")
		}
		return nil
	}
	err := publishGroups(path, changed)
	groupsFault = nil
	if err == nil || inode(t, path) != first {
		t.Fatalf("interrupted write: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("staging files remain: %v", entries)
	}
	if err := publishGroups(path, changed); err != nil || inode(t, path) == first {
		t.Fatalf("changed groups: %v", err)
	}
	data, err := os.ReadFile(path)
	want, _ := fitGroups(changed)
	if err != nil || !bytes.Equal(data, want) {
		t.Fatalf("content: %s, %v", data, err)
	}
	output, err := captureStdout(t, func() error { return reportGroups(home) })
	if err != nil || output != "Project groups: 1 in ~/.config/herdr-grouped-spaces/groups.json\n" {
		t.Fatalf("status: %q, %v", output, err)
	}
}

func TestPublishGroupsLeavesForeignFiles(t *testing.T) {
	document := planGroups(testWorkspaces, desired(map[string]checkout{"alpha": {Name: "Alpha", Folder: "/srv/workspaces/alpha/src"}}), nil)
	for _, test := range []struct{ name, content, status string }{
		{"other generator", `{"schema":1,"generator":"my-tool 2.3","groups":[]}`, `was written by "my-tool 2.3"`},
		{"no generator", `{"schema":1,"groups":[{"id":"mine","folders":["/home/dev"]}]}`, "was written by another tool"},
		{"invalid JSON", `{"schema":1,`, "is not a JSON object"},
		{"array", `[]`, "is not a JSON object"},
		{"too large", `{"generator":"subyard","x":"` + strings.Repeat("x", groupsBytes) + `"}`, "is larger than 256 KiB"},
		{"symlink", "", "is not a regular file"},
		{"directory", "", "is not a regular file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := testkit.TempDir(t)
			path := groupsPath(home)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			switch test.name {
			case "symlink":
				testkit.WriteFile(t, filepath.Join(home, "dotfiles.json"), []byte(`{"schema":1,"generator":"subyard","groups":[]}`), 0o600)
				if err := os.Symlink(filepath.Join(home, "dotfiles.json"), path); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			default:
				testkit.WriteFile(t, path, []byte(test.content), 0o644)
			}
			before := inode(t, path)
			if err := publishGroups(path, document); err != nil || inode(t, path) != before {
				t.Fatalf("foreign file replaced: %v", err)
			}
			if test.content != "" {
				if data, _ := os.ReadFile(path); string(data) != test.content {
					t.Fatalf("foreign file changed: %s", data)
				}
			}
			output, err := captureStdout(t, func() error { return reportGroups(home) })
			want := "Project groups: ~/.config/herdr-grouped-spaces/groups.json " + test.status + "; Subyard leaves it unchanged\n"
			if err != nil || output != want {
				t.Fatalf("status: %q, %v", output, err)
			}
		})
	}
}

func TestGroupsStatusReportsOmissions(t *testing.T) {
	home := testkit.TempDir(t)
	output, err := captureStdout(t, func() error { return reportGroups(home) })
	if err != nil || output != "Project groups: ~/.config/herdr-grouped-spaces/groups.json is not written yet\n" {
		t.Fatalf("missing: %q, %v", output, err)
	}
	document := groupsDocument{Schema: 1, Generator: "subyard", Groups: []spaceGroup{}, Note: &groupsNote{OmittedGroups: 2, OmittedSpaces: 7}}
	if err := publishGroups(groupsPath(home), document); err != nil {
		t.Fatal(err)
	}
	output, err = captureStdout(t, func() error { return reportGroups(home) })
	want := "Project groups: 0 in ~/.config/herdr-grouped-spaces/groups.json\n" +
		"Project groups omit 2 projects to stay within the limit of 200 groups\n" +
		"Project groups list 7 fewer space IDs to stay within the file limits; folders still group those spaces\n"
	if err != nil || output != want {
		t.Fatalf("omissions: %q, %v", output, err)
	}
	if err := os.Chmod(groupsPath(home), 0o000); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := captureStdout(t, func() error { return reportGroups(home) }); err == nil || !strings.Contains(err.Error(), "could not be read") {
			t.Fatalf("unreadable file: %v", err)
		}
		if err := publishGroups(groupsPath(home), document); err == nil {
			t.Fatal("an unreadable file was replaced")
		}
	}
}

// validateGroups checks data against the mod's own schema and parser, copied in
// testdata/grouped-spaces with their source commit.
func validateGroups(t *testing.T, data []byte) {
	t.Helper()
	if len(data) > groupsBytes {
		t.Fatalf("groups file has %d bytes", len(data))
	}
	compiler := jsonschema.NewCompiler()
	schema, err := compiler.Compile("testdata/grouped-spaces/groups.schema.json")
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
	node, err := exec.LookPath("node")
	if err != nil {
		t.Log("node is not installed; the mod parser check is skipped")
		return
	}
	module, err := filepath.Abs("testdata/grouped-spaces/grouping.mjs")
	if err != nil {
		t.Fatal(err)
	}
	program := `import { readFileSync } from "node:fs";
const { parseGroups } = await import(process.argv[1]);
const result = parseGroups(readFileSync(0, "utf8"));
process.stdout.write(JSON.stringify(result));`
	command := exec.Command(node, "--input-type=module", "-e", program, "file://"+module)
	command.Stdin = bytes.NewReader(data)
	output, err := command.Output()
	var result struct {
		Status   string
		Problems []string
		Groups   []struct{ ID string }
	}
	if err != nil || json.Unmarshal(output, &result) != nil || result.Status != "ok" {
		t.Fatalf("mod parser: %s, %v", output, err)
	}
	var document groupsDocument
	if err := json.Unmarshal(data, &document); err != nil || len(result.Groups) != len(document.Groups) {
		t.Fatalf("mod parser groups: %+v, %v", result.Groups, err)
	}
}

func TestGroupsFilesMatchTheModContract(t *testing.T) {
	inventory, rows := testInventory(map[string][]string{"alpha": {"src/private", "wt-x"}, "beta": nil})
	long := strings.Repeat("q", 80)
	key, value := projectCheckout(long, strings.Repeat("Ж", 90), "")
	inventory.Checkouts[key] = value
	rows = append(rows, checkoutSpace(key, value))
	empty := planGroups(testWorkspaces, desired(nil), nil)
	for _, document := range []groupsDocument{empty, planGroups(testWorkspaces, inventory, ownedSpaces(t, rows...)),
		{Schema: 1, Generator: "subyard", Groups: []spaceGroup{}, Note: &groupsNote{OmittedGroups: 1}}} {
		data, err := fitGroups(document)
		if err != nil {
			t.Fatal(err)
		}
		validateGroups(t, data)
	}
}

// A project that a scan problem hides keeps its group while its spaces stay;
// one proven absent loses it.
func TestGroupsKeepProjectsHiddenByScanProblems(t *testing.T) {
	_, main := projectCheckout("example", "Example", "")
	_, nested := projectCheckout("example", "Example", "src/private")
	spaces := ownedSpaces(t, checkoutSpace("example", main), checkoutSpace("example/src/private", nested))
	partial := desired(nil)
	partial.Partial = true
	kept := desired(nil)
	kept.Kept = map[string]bool{"example": true}
	for name, test := range map[string]struct {
		inventory inventory
		groups    int
	}{"partial scan": {partial, 1}, "project problem": {kept, 1}, "proven absent": {desired(nil, "example", "example/src/private"), 0}} {
		document := planGroups(testWorkspaces, test.inventory, spaces)
		if len(document.Groups) != test.groups {
			t.Fatalf("%s: %+v", name, document)
		}
		if test.groups == 1 {
			group := document.Groups[0]
			if group.ID != "example" || group.Title != "Example" || group.Main != "/srv/workspaces/example/src" ||
				!slices.Equal(group.Spaces, []string{spaceID("example"), spaceID("example/src/private")}) {
				t.Fatalf("%s: %+v", name, group)
			}
		}
	}
}

func TestPublishGroupsLeavesAFileWrittenDuringTheWrite(t *testing.T) {
	home := testkit.TempDir(t)
	path := groupsPath(home)
	const foreign = `{"schema":1,"generator":"other","groups":[]}`
	groupsFault = func(point safefs.Point) error {
		if point == safefs.AfterStage {
			testkit.WriteFile(t, path, []byte(foreign), 0o600)
		}
		return nil
	}
	defer func() { groupsFault = nil }()
	if err := publishGroups(path, planGroups(testWorkspaces, desired(nil), nil)); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != foreign {
		t.Fatalf("a concurrently written file was replaced: %s", data)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("staging files remain: %v", entries)
	}
}
