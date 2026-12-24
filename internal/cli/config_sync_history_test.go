package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// syncHistory asks a session and checks the answer against the published schema.
func syncHistory(t *testing.T, handler *rpcHandler, params string) (ownerapi.SyncHistory, string) {
	t.Helper()
	value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodHostSyncHistory, Params: json.RawMessage(params)}, nil)
	if err != nil {
		t.Fatalf("%s: %v", params, err)
	}
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	schema, err := rpcSchemaCompiler(t).Compile(filepath.Join(repositoryRoot(t), "api/yard-rpc/v1/host-sync-history.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(document); err != nil {
		t.Fatalf("%v\n%s", err, payload)
	}
	return value.(ownerapi.SyncHistory), string(payload)
}

func historySubjects(history ownerapi.SyncHistory) (subjects []string) {
	for _, commit := range history.Commits {
		subjects = append(subjects, commit.Subject)
	}
	return subjects
}

func TestSyncHistoryListsRangesPagesAndSettings(t *testing.T) {
	_, handler, checkout, publisher := connectedConfigSource(t)
	mapping := config.SyncableFileMappings(handler.loaded)[0]
	known := "shared/overrides/agents/" + mapping.Relative
	remoteCommit := func(subject string, files map[string]string) {
		t.Helper()
		for path, content := range files {
			writeConfigCommandFile(t, filepath.Join(publisher, path), content)
		}
		commitConfigSource(t, publisher, subject)
	}
	remoteCommit("settings", map[string]string{
		"hosts/owner-a/config.env":             "DEV_UID=2296\nFUTURE_SETTING=future-value\nYARD_IMAGE='images:debian/13?password=hidden-one'\nDEV_SUDO=hidden-invalid\nHOST_BASE=/hidden-path\n",
		"hosts/owner-b/yards/work/config.env":  "YARD_IMAGE=images:debian/13\n",
		"shared/overrides/agents/unknown/x.md": "hidden file text\n",
		known:                                  "hidden file text\n",
		"private-notes.txt":                    "hidden file text\n",
	})
	remoteCommit("removal", map[string]string{"hosts/owner-a/config.env": "# comment\n"})
	runConfigSyncGit(t, publisher, "push", "-q")
	runConfigSyncGit(t, checkout, "fetch", "-q")
	writeConfigCommandFile(t, filepath.Join(checkout, "shared/config.env"), "YARD_IMAGE=images:debian/12\n")
	commitConfigSource(t, checkout, "local change")
	head := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD"))
	upstream := strings.TrimSpace(configSourceGitOutput(t, publisher, "rev-parse", "HEAD"))

	for span, want := range map[string][]string{"outgoing": {"local change"}, "incoming": {"removal", "settings"}, "history": {"local change", "initial"}} {
		history, _ := syncHistory(t, handler, `{"range":"`+span+`"}`)
		if !slices.Equal(historySubjects(history), want) || history.More || history.Truncated || !history.Available ||
			history.Head != head || history.Upstream != upstream || history.Ahead != 1 || history.Behind != 2 || history.Fetch != "offline-cached" {
			t.Errorf("%s: %+v", span, history)
		}
	}
	first, _ := syncHistory(t, handler, `{"range":"incoming","limit":1}`)
	second, _ := syncHistory(t, handler, `{"range":"incoming","limit":1,"offset":1}`)
	if !slices.Equal(historySubjects(first), []string{"removal"}) || !first.More || !slices.Equal(historySubjects(second), []string{"settings"}) || second.More {
		t.Errorf("pages: %+v then %+v", first, second)
	}

	_, payload := syncHistory(t, handler, `{"range":"incoming"}`)
	for _, hidden := range []string{"hidden", "future-value", "private-notes", "test@invalid", "Subyard Test", checkout} {
		if strings.Contains(payload, hidden) {
			t.Errorf("history leaks %q: %s", hidden, payload)
		}
	}
	commit := second.Commits[0]
	paths := map[string]bool{}
	for _, path := range commit.Paths {
		paths[path.Path] = path.Selected
	}
	if commit.PathsOmitted != 1 || !reflect.DeepEqual(paths, map[string]bool{"hosts/owner-a/config.env": true, "hosts/owner-b/yards/work/config.env": false,
		"shared/overrides/agents/unknown/x.md": true, known: true}) {
		t.Errorf("paths=%v omitted=%d", paths, commit.PathsOmitted)
	}
	text := func(value *string) string {
		if value == nil {
			return "-"
		}
		return *value
	}
	rows := func(commit ownerapi.SyncHistoryCommit) (rows []string) {
		for _, setting := range commit.Settings {
			rows = append(rows, fmt.Sprintf("%s %s %s/%s/%s %s %s>%s %t", setting.Kind, setting.Name, setting.Scope, setting.HostID, setting.Yard,
				setting.Change, text(setting.Before), text(setting.After), setting.ValueAvailable))
		}
		return rows
	}
	want := []string{
		"scalar DEV_SUDO host/owner-a/ added ->- false",
		"scalar DEV_UID host/owner-a/ modified 2295>2296 true",
		"scalar FUTURE_SETTING host/owner-a/ added ->- false",
		"scalar HOST_BASE host/owner-a/ added ->- false",
		"scalar YARD_IMAGE host/owner-a/ added ->- false",
		"scalar YARD_IMAGE yard/owner-b/work added ->images:debian/13 true",
		"file " + mapping.Name + " shared// added ->- false",
	}
	if got := rows(commit); !slices.Equal(got, want) {
		t.Errorf("settings=%q", got)
	}
	if got := rows(first.Commits[0]); !slices.Contains(got, "scalar DEV_UID host/owner-a/ deleted 2296>- true") {
		t.Errorf("removed settings=%q", got)
	}
}

func TestSyncHistoryBoundsHostileCommits(t *testing.T) {
	_, handler, checkout, _ := connectedConfigSource(t)
	commit := func(message string) {
		t.Helper()
		commitConfigSource(t, checkout, message)
	}
	for index := range 70 {
		writeConfigCommandFile(t, filepath.Join(checkout, fmt.Sprintf("shared/overrides/agents/unknown/%02d.md", index)), "x\n")
	}
	writeConfigCommandFile(t, filepath.Join(checkout, "shared/overrides/agents/unknown/bad\nname"), "x\n")
	writeConfigCommandFile(t, filepath.Join(checkout, "shared/overrides/agents/unknown/bad\xff"), "x\n")
	// Git reads the lone byte as Latin-1.
	commit("evil \x1b[31m\u202e\xff" + strings.Repeat("é", 200))
	history, _ := syncHistory(t, handler, `{"range":"outgoing"}`)
	entry := history.Commits[0]
	if len(entry.Paths) != 64 || entry.PathsOmitted != 8 || !entry.SubjectTruncated || len(entry.Subject) > 256 ||
		!strings.HasPrefix(entry.Subject, "evil [31mÿé") {
		t.Errorf("hostile commit: %q truncated=%t paths=%d omitted=%d", entry.Subject, entry.SubjectTruncated, len(entry.Paths), entry.PathsOmitted)
	}

	// Six versions of a 900 KiB settings file exceed the 4 MiB read, so pages
	// end early, and following them still reaches every commit.
	filler := "# " + strings.Repeat("x", 900<<10) + "\n"
	for index := range 6 {
		writeConfigCommandFile(t, filepath.Join(checkout, "shared/config.env"), fmt.Sprintf("%sE2E_VM_CPU=%d\n", filler, index+1))
		commit(fmt.Sprintf("large %d", index))
	}
	var values []string
	for offset, truncated := 0, false; ; {
		history, _ := syncHistory(t, handler, fmt.Sprintf(`{"range":"outgoing","offset":%d}`, offset))
		truncated = truncated || history.Truncated
		for _, commit := range history.Commits {
			for _, setting := range commit.Settings {
				values = append(values, *setting.After)
			}
		}
		if offset += len(history.Commits); !history.More {
			if !truncated || offset != 7 {
				t.Errorf("truncated=%t commits=%d", truncated, offset)
			}
			break
		} else if len(history.Commits) == 0 {
			t.Fatal("a page makes no progress")
		}
	}
	if !slices.Equal(values, []string{"6", "5", "4", "3", "2", "1"}) {
		t.Errorf("values=%v", values)
	}
	// A log above the read bound ends inside its first commit, and the next page goes on.
	message := filepath.Join(testkit.TempDir(t), "message")
	writeConfigCommandFile(t, message, strings.Repeat("m", 5<<20))
	runConfigSyncGit(t, checkout, "-c", "user.name=Subyard Test", "-c", "user.email=test@invalid", "commit", "-q", "--allow-empty", "-F", message)
	if history, _ := syncHistory(t, handler, `{"range":"outgoing"}`); len(history.Commits) != 1 || !history.More || !history.Truncated || !history.Commits[0].SubjectTruncated {
		t.Errorf("cut log: commits=%d more=%t truncated=%t", len(history.Commits), history.More, history.Truncated)
	}
	if history, _ := syncHistory(t, handler, `{"range":"outgoing","offset":1,"limit":1}`); !slices.Equal(historySubjects(history), []string{"large 5"}) {
		t.Errorf("page after a cut log: %q", historySubjects(history))
	}
	// A change that cannot be read is counted, not dropped.
	if err := os.Remove(filepath.Join(checkout, "shared/config.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(checkout, "shared/config.env")); err != nil {
		t.Fatal(err)
	}
	commit("link")
	if history, _ := syncHistory(t, handler, `{"range":"outgoing","limit":1}`); history.Commits[0].SettingsOmitted != 1 || len(history.Commits[0].Settings) != 0 {
		t.Errorf("unreadable settings file: %+v", history.Commits[0])
	}
}

// Each commit takes about 400 KB in JSON, where "<" needs six bytes, so three
// of them do not fit into one frame.
func TestSyncHistoryPageFitsTheFrame(t *testing.T) {
	_, handler, checkout, _ := connectedConfigSource(t)
	directory := filepath.Join(checkout, "shared/overrides/agents", strings.Repeat("<", 240), strings.Repeat("<", 240), strings.Repeat("<", 240), strings.Repeat("<", 240))
	for index := range 3 {
		for file := range 64 {
			writeConfigCommandFile(t, filepath.Join(directory, fmt.Sprint(file)), fmt.Sprintln(index))
		}
		commitConfigSource(t, checkout, fmt.Sprintf("wide %d", index))
	}
	first, payload := syncHistory(t, handler, `{"range":"outgoing"}`)
	if !slices.Equal(historySubjects(first), []string{"wide 2", "wide 1"}) || !first.More || !first.Truncated || len(first.Commits[0].Paths) != 64 || len(payload) > rpc.MaxFrameSize-4096 {
		t.Errorf("first page: %q more=%t truncated=%t bytes=%d", historySubjects(first), first.More, first.Truncated, len(payload))
	}
	if second, _ := syncHistory(t, handler, `{"range":"outgoing","offset":2}`); !slices.Equal(historySubjects(second), []string{"wide 0"}) || second.More {
		t.Errorf("second page: %q more=%t", historySubjects(second), second.More)
	}
}

func TestSyncHistoryRunsNothingFromTheCheckoutConfiguration(t *testing.T) {
	_, handler, checkout, _ := connectedConfigSource(t)
	writeConfigCommandFile(t, filepath.Join(checkout, "shared/config.env"), "E2E_VM_CPU=3\n")
	writeConfigCommandFile(t, filepath.Join(checkout, ".gitattributes"), "* diff=evil filter=evil\n")
	marker := filepath.Join(testkit.TempDir(t), "ran")
	script := filepath.Join(filepath.Dir(marker), "evil")
	writeConfigCommandFile(t, script, "#!/bin/sh\necho \"$0 $*\" >>'"+marker+"'\nexit 1\n", 0o700)
	// A signed commit, so that log.showSignature has something to verify.
	signer := filepath.Join(filepath.Dir(marker), "signer")
	writeConfigCommandFile(t, signer, "#!/bin/sh\ncat >/dev/null\nprintf '\\n[GNUPG:] SIG_CREATED D 1 8 00 0 X\\n' >&2\n"+
		"printf -- '-----BEGIN PGP SIGNATURE-----\\n\\nx\\n-----END PGP SIGNATURE-----\\n'\n", 0o700)
	runConfigSyncGit(t, checkout, "add", "-A")
	runConfigSyncGit(t, checkout, "-c", "user.name=Subyard Test", "-c", "user.email=test@invalid", "-c", "gpg.program="+signer, "commit", "-q", "-S", "-m", "local change")
	hooks := filepath.Join(checkout, ".git/evil-hooks")
	for _, hook := range []string{"post-checkout", "reference-transaction", "post-index-change", "pre-auto-gc"} {
		writeConfigCommandFile(t, filepath.Join(hooks, hook), "#!/bin/sh\nexec '"+script+"'\n", 0o700)
	}
	for _, setting := range [][2]string{
		{"core.hooksPath", hooks}, {"core.pager", script}, {"pager.log", script}, {"core.fsmonitor", script}, {"credential.helper", script},
		{"diff.external", script}, {"diff.evil.textconv", script}, {"diff.evil.command", script}, {"filter.evil.clean", script}, {"filter.evil.smudge", script},
		{"log.showSignature", "true"}, {"gpg.program", script}, {"core.sshCommand", script}, {"core.gitProxy", script},
		// A missing object of a partial clone is fetched through this command.
		{"extensions.partialClone", "origin"}, {"remote.origin.promisor", "true"}, {"remote.origin.uploadpack", script},
	} {
		runConfigSyncGit(t, checkout, "config", setting[0], setting[1])
	}
	// The settings of the first commit are gone, so reading them needs that fetch.
	blob := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD:shared/config.env"))
	if err := os.Remove(filepath.Join(checkout, ".git/objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, span := range []string{"history", "outgoing", "incoming"} {
		if history, _ := syncHistory(t, handler, `{"range":"`+span+`"}`); !history.Available ||
			span != "incoming" && (history.Commits[0].SettingsOmitted != 1 || history.Commits[0].Subject != "local change") {
			t.Errorf("%s: %+v", span, history)
		}
	}
	if ran, err := os.ReadFile(marker); err == nil {
		t.Errorf("a history read ran the checkout's commands:\n%s", ran)
	}
}

func TestSyncHistoryRefresh(t *testing.T) {
	_, handler, checkout, publisher := connectedConfigSource(t)
	writeConfigCommandFile(t, filepath.Join(publisher, "hosts/owner-a/config.env"), "DEV_UID=2299\n")
	commitConfigSource(t, publisher, "remote change")
	runConfigSyncGit(t, publisher, "push", "-q")
	published := strings.TrimSpace(configSourceGitOutput(t, publisher, "rev-parse", "HEAD"))
	before := snapshotConfigCheckoutRaw(t, checkout)
	if history, _ := syncHistory(t, handler, `{"range":"incoming"}`); len(history.Commits) != 0 || history.Upstream == published {
		t.Errorf("cached: %+v", history)
	}
	history, _ := syncHistory(t, handler, `{"range":"incoming","refresh":true}`)
	if history.Fetch != "fresh" || history.FetchFailure != "" || history.Upstream != published || history.Behind != 1 ||
		!slices.Equal(historySubjects(history), []string{"remote change"}) || *history.Commits[0].Settings[0].After != "2299" {
		t.Errorf("refreshed: %+v", history)
	}
	if !reflect.DeepEqual(before, snapshotConfigCheckoutRaw(t, checkout)) {
		t.Error("a refresh changed the registered checkout")
	}

	// An unreachable remote still answers from the cached refs.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	remote := "git://" + listener.Addr().String() + "/private-config.git"
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	runConfigSyncGit(t, checkout, "remote", "set-url", "origin", remote)
	// The remote is not the registered one, so it is not contacted.
	if history, _ := syncHistory(t, handler, `{"range":"history","refresh":true}`); history.Fetch != "unavailable" || !history.Available {
		t.Errorf("changed remote: %+v", history)
	}
	home := handler.loaded.Context.Paths.ConfigHome
	if err := os.Remove(configsync.SourceRecordPath(home)); err != nil {
		t.Fatal(err)
	}
	if history, _ := syncHistory(t, handler, `{"range":"history"}`); history.Registration != "not-configured" || history.Available {
		t.Errorf("not registered: %+v", history)
	}
	if err := configsync.RegisterSourceOrigin(home, checkout, remote); err != nil {
		t.Fatal(err)
	}
	history, payload := syncHistory(t, handler, `{"range":"history","refresh":true}`)
	if history.Fetch != "failed" || history.FetchFailure != "network" || !slices.Equal(historySubjects(history), []string{"initial"}) || strings.Contains(payload, "private-config") {
		t.Errorf("unreachable: %s", payload)
	}
}

func TestSyncHistoryRefusals(t *testing.T) {
	fixture, handler, _, _ := connectedConfigSource(t)
	refusal := func(params string) rpc.ErrorCode {
		t.Helper()
		_, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodHostSyncHistory, Params: json.RawMessage(params)}, nil)
		var fault *rpc.Error
		if !errors.As(err, &fault) {
			t.Fatalf("%s: %v", params, err)
		}
		return fault.Code
	}
	for _, params := range []string{`{}`, `{"range":"HEAD~1"}`, `{"range":"history","offset":-1}`, `{"range":"history","offset":10001}`, `{"range":"history","limit":0}`,
		`{"range":"history","limit":101}`, `{"range":"incoming","offset":1,"refresh":true}`, `{"range":"history","path":"x"}`} {
		if code := refusal(params); code != rpc.CodeInvalidParams {
			t.Errorf("%s: %s", params, code)
		}
	}
	handler.loaded.Context.AccessKind = domain.AccessRemote
	if code := refusal(`{"range":"history"}`); code != rpc.CodeRemoteOwnerRequired {
		t.Errorf("remote yard: %s", code)
	}
	// A session whose workspace does not load has no history.
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/default/config.env"), "SSH_PORT=broken\n", 0o600)
	var input, output bytes.Buffer
	codec := rpc.NewCodec(nil, &input)
	for _, request := range [][2]string{{rpc.MethodRpcNegotiate, `{}`}, {rpc.MethodHostSyncHistory, `{"range":"history"}`}} {
		if err := codec.Write(rpc.Request{Version: 1, Type: "request", ID: request[0], Method: request[0], Params: json.RawMessage(request[1])}); err != nil {
			t.Fatal(err)
		}
	}
	program := fixture.New(Options{Arguments: []string{"rpc", "--stdio"}, Stdin: &input, Stdout: &output, Stderr: io.Discard})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("RPC exit=%d", code)
	}
	for reader := rpc.NewCodec(&output, nil); ; {
		response, err := reader.ReadResponse()
		if err != nil {
			t.Fatal(err)
		}
		if response.ID == rpc.MethodHostSyncHistory {
			if response.Error == nil || response.Error.Code != rpc.CodeCapabilityMissing {
				t.Errorf("reduced session: %+v", response)
			}
			return
		}
	}
}

func TestSyncHistoryNamesTheWritingHost(t *testing.T) {
	fixture, handler, checkout, _ := connectedConfigSource(t)
	var stderr strings.Builder
	push := fixture.New(Options{Arguments: []string{"config", "set", "DEV_UID", "2298", "--scope", "host", "--git", "--yes"}, Stdout: io.Discard, Stderr: &stderr,
		Environment: append(slices.Clone(fixture.Environment), "GIT_AUTHOR_NAME=Subyard Test", "GIT_AUTHOR_EMAIL=test@invalid", "GIT_COMMITTER_NAME=Subyard Test", "GIT_COMMITTER_EMAIL=test@invalid")})
	if code := push.Run(context.Background()); code != 0 {
		t.Fatalf("push: code=%d stderr=%s", code, &stderr)
	}
	history, _ := syncHistory(t, handler, `{"range":"history"}`)
	if len(history.Commits) != 2 || history.Commits[0].WriterHostID != "owner-a" || history.Commits[1].WriterHostID != "" {
		t.Errorf("pushed: %+v", history.Commits)
	}
	for trailer, want := range map[string]string{
		"Subyard-Host: owner-b":                        "owner-b", // a statement, not proof
		"Subyard-Host: ../../etc":                      "",
		"Subyard-Host: \x1b[31mowner-b":                "",
		"Subyard-Host: owner-a\nSubyard-Host: owner-b": "",
		"Subyard-Host: owner-a\n owner-b":              "",
		"Subyard-Host: " + strings.Repeat("a", 256):    "",
		"Subyard-Host:":                                "",
		"Subyard-Host: owner-b\n\nanother paragraph":   "",
	} {
		runConfigSyncGit(t, checkout, "-c", "user.name=Subyard Test", "-c", "user.email=test@invalid", "commit", "-q", "--allow-empty", "-m", "forged", "-m", trailer)
		if history, _ := syncHistory(t, handler, `{"range":"history","limit":1}`); history.Commits[0].WriterHostID != want {
			t.Errorf("trailer %q names %q", trailer, history.Commits[0].WriterHostID)
		}
	}
}

func TestSyncStatusNamesTheFilesThatBlockASync(t *testing.T) {
	_, handler, checkout, publisher := connectedConfigSource(t)
	writeConfigCommandFile(t, filepath.Join(publisher, "shared/config.env"), "E2E_VM_CPU=2\n")
	commitConfigSource(t, publisher, "remote change")
	runConfigSyncGit(t, publisher, "push", "-q")
	runConfigSyncGit(t, checkout, "fetch", "-q")
	writeConfigCommandFile(t, filepath.Join(checkout, "shared/config.env"), "E2E_VM_CPU=3\n")
	writeConfigCommandFile(t, filepath.Join(checkout, "aaa.txt"), "x\n")
	commitConfigSource(t, checkout, "local change")
	if output, err := exec.Command("git", "-C", checkout, "-c", "user.name=x", "-c", "user.email=x@invalid", "merge", "-q", "origin/main").CombinedOutput(); err == nil {
		t.Fatalf("the merge did not conflict: %s", output)
	}
	writeConfigCommandFile(t, filepath.Join(checkout, "aaa.txt"), "changed\n")
	writeConfigCommandFile(t, filepath.Join(checkout, "aab.txt"), "x\n")
	runConfigSyncGit(t, checkout, "add", "aab.txt")
	writeConfigCommandFile(t, filepath.Join(checkout, "bad\nname"), "x\n")
	paths := func() ([]ownerapi.SyncPath, int) {
		t.Helper()
		value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodHostSyncStatus, Params: json.RawMessage(`{}`)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		git := value.(ownerapi.HostSyncStatus).Git
		return git.Paths, git.PathsOmitted
	}
	got, omitted := paths()
	if omitted != 1 || !slices.Equal(got, []ownerapi.SyncPath{{Path: "shared/config.env", State: "conflicted"},
		{Path: "aaa.txt", State: "unstaged"}, {Path: "aab.txt", State: "staged"}}) {
		t.Errorf("paths=%v omitted=%d", got, omitted)
	}
	for index := range 70 {
		writeConfigCommandFile(t, filepath.Join(checkout, fmt.Sprintf("new-%02d", index)), "x\n")
	}
	if got, omitted := paths(); len(got) != 64 || omitted != 10 || got[0].State != "conflicted" {
		t.Errorf("paths=%d omitted=%d first=%v", len(got), omitted, got[0])
	}
}
