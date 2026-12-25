package configsync

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

const (
	historyGitTimeout = 10 * time.Second
	maxHistoryOutput  = 4 << 20
	// WriterTrailer names the host that wrote a commit. It is a statement of
	// the commit, which anyone who can push may forge.
	WriterTrailer = "Subyard-Host"
	maxHostID     = 255
)

var errHistoryBound = errors.New("Git output exceeds the history bound")

// HistoryState is one checkout's position. Upstream is empty without an upstream.
type HistoryState struct {
	Head, Upstream, LastFetch string
	Ahead, Behind             int
}

// HistoryCommit is one commit compared with its first parent.
type HistoryCommit struct {
	ID, Subject, WriterHostID string
	Time                      time.Time
	Files                     []HistoryFile
	// SettingsCut means that settings files are missing from Files.
	SettingsCut bool

	parent string
}

// HistoryFile is one changed path. Before and After hold the content of a
// settings file, nil where it is absent; Unread means they could not be read.
type HistoryFile struct {
	Path, Change  string
	Source        SourcePath
	Managed       bool
	Before, After []byte
	Unread        bool

	beforeID, afterID string
}

// SourcePath is one path of the managed repository layout. Asset is the path
// of a versioned file below overrides/agents; other scoped paths are settings.
type SourcePath struct {
	Scope, HostID, Yard, Asset string
}

// ParseSourcePath reports whether a repository path belongs to the managed layout.
func ParseSourcePath(path string) (SourcePath, bool) {
	if path == "subyard-config.json" {
		return SourcePath{Scope: "manifest"}, true
	}
	var source SourcePath
	parts := strings.Split(path, "/")
	switch {
	case parts[0] == "shared":
		source.Scope, parts = "shared", parts[1:]
	case parts[0] == "hosts" && len(parts) > 2 && safeHostID(parts[1]):
		source.Scope, source.HostID, parts = "host", parts[1], parts[2:]
		if parts[0] == "yards" && len(parts) > 2 && domain.SafeName(parts[1]) {
			source.Scope, source.Yard, parts = "yard", parts[1], parts[2:]
		}
	default:
		return SourcePath{}, false
	}
	if len(parts) == 1 && parts[0] == "config.env" {
		return source, true
	}
	if len(parts) < 3 || parts[0] != "overrides" || parts[1] != "agents" {
		return SourcePath{}, false
	}
	source.Asset = strings.Join(parts[2:], "/")
	return source, safeRelative(source.Asset) && !forbiddenPath(source.Asset)
}

// ReadHistoryState reads refs only.
func ReadHistoryState(ctx context.Context, checkout string) (HistoryState, error) {
	info, err := os.Lstat(checkout)
	if err != nil || !info.IsDir() {
		return HistoryState{}, errors.New("checkout is not a real directory")
	}
	// Without an upstream Git fails after it printed the other lines.
	output, _, gitErr := historyGit(ctx, checkout, "", "rev-parse", "--show-toplevel", "--git-path", "FETCH_HEAD", "HEAD^{commit}", "@{upstream}^{commit}")
	lines := strings.Split(string(output), "\n")
	if ctx.Err() != nil {
		return HistoryState{}, ctx.Err()
	}
	if len(lines) < 4 || filepath.Clean(lines[0]) != filepath.Clean(checkout) || !objectID(lines[2]) {
		return HistoryState{}, errors.New("checkout has no readable commit")
	}
	state := HistoryState{Head: lines[2], LastFetch: "never"}
	fetched := lines[1]
	if !filepath.IsAbs(fetched) {
		fetched = filepath.Join(checkout, fetched)
	}
	if info, err := os.Stat(fetched); err == nil {
		state.LastFetch = info.ModTime().UTC().Format(time.RFC3339)
	}
	if gitErr != nil || !objectID(lines[3]) {
		return state, nil
	}
	state.Upstream = lines[3]
	output, _, err = historyGit(ctx, checkout, "", "rev-list", "--left-right", "--count", "--end-of-options", state.Head+"..."+state.Upstream)
	if err != nil {
		return HistoryState{}, err
	}
	if fields := strings.Fields(string(output)); len(fields) == 2 {
		state.Ahead, _ = strconv.Atoi(fields[0])
		state.Behind, _ = strconv.Atoi(fields[1])
	}
	return state, nil
}

// HistoryPage is one page of a range. Truncated means that a read bound ended
// it early, at the last complete commit; a single commit is kept as far as it
// was read. More means that the range goes on after the page.
type HistoryPage struct {
	Commits         []HistoryCommit
	More, Truncated bool
}

// ReadHistory lists at most limit commits of one range: "outgoing" and
// "incoming" compare with the upstream, "history" follows first parents.
// assets are the versioned files that are settings: together with every
// config.env they are read before, and thus not displaced by, other paths.
func ReadHistory(ctx context.Context, checkout string, state HistoryState, span string, offset, limit int, assets []string) (HistoryPage, error) {
	arguments := []string{"log", "-z", "--no-patch", "--no-show-signature", "--no-ext-diff", "--no-textconv", "--no-color", "--no-notes", "--encoding=UTF-8",
		"--format=%H%x00%P%x00%ct%x00%s%x00%(trailers:key=" + WriterTrailer + ",valueonly,separator=%x2C)",
		"--skip=" + strconv.Itoa(offset), "--max-count=" + strconv.Itoa(limit+1)}
	revisions := state.Head
	switch {
	case span == "history":
		arguments = append(arguments, "--first-parent")
	case state.Upstream == "":
		return HistoryPage{}, nil
	case span == "outgoing":
		revisions = state.Upstream + ".." + state.Head
	default:
		revisions = state.Head + ".." + state.Upstream
	}
	output, cut, err := historyGit(ctx, checkout, "", append(arguments, "--end-of-options", revisions, "--")...)
	if err != nil {
		return HistoryPage{}, err
	}
	page := HistoryPage{Commits: parseHistoryLog(output, cut), Truncated: cut}
	page.More = cut && len(page.Commits) != 0
	page.keep(limit)
	return page.withFiles(ctx, checkout, assets)
}

// ReadIncomingChange compares the upstream directly with the head: the
// combined effect of all incoming commits, in the form of one commit.
func ReadIncomingChange(ctx context.Context, checkout string, state HistoryState, assets []string) (HistoryCommit, error) {
	page, err := HistoryPage{Commits: []HistoryCommit{{ID: state.Upstream, parent: state.Head}}}.withFiles(ctx, checkout, assets)
	if err != nil {
		return HistoryCommit{}, err
	}
	return page.Commits[0], nil
}

func (page HistoryPage) withFiles(ctx context.Context, checkout string, assets []string) (HistoryPage, error) {
	var settings []string
	// Without its wildcard "share[d]" would also match below a directory of that name.
	for _, scope := range []string{":(glob)share[d]/", ":(glob)hosts/*/", ":(glob)hosts/*/yards/*/"} {
		settings = append(settings, scope+"config.env")
		for _, asset := range assets {
			settings = append(settings, scope+"overrides/agents/"+asset)
		}
	}
	for pass, read := range []func() (int, error){
		func() (int, error) { return readHistoryFiles(ctx, checkout, page.Commits, settings) },
		func() (int, error) { return readHistoryFiles(ctx, checkout, page.Commits, nil) },
		func() (int, error) { return readHistorySettings(ctx, checkout, page.Commits) },
	} {
		whole, err := read()
		if err != nil {
			return HistoryPage{}, err
		}
		if pass == 0 && whole == 0 && len(page.Commits) != 0 {
			page.Commits[0].SettingsCut = true
		}
		page.Truncated = page.Truncated || whole < len(page.Commits)
		page.keep(max(whole, 1))
	}
	return page, nil
}

func (page *HistoryPage) keep(count int) {
	if count < len(page.Commits) {
		page.Commits, page.More = page.Commits[:count], true
	}
}

func parseHistoryLog(output []byte, cut bool) (commits []HistoryCommit) {
	fields := strings.Split(string(output), "\x00")
	for index := 0; index+3 < len(fields); index += 5 {
		seconds, err := strconv.ParseInt(fields[index+2], 10, 64)
		if err != nil || seconds < 0 || seconds >= 253402300800 { // the year 10000
			seconds = 0
		}
		parent, _, _ := strings.Cut(fields[index+1], " ")
		commit := HistoryCommit{ID: fields[index], parent: parent, Time: time.Unix(seconds, 0).UTC(), Subject: fields[index+3]}
		// The last field of cut output can be a part of the trailer. Several
		// trailers are joined by a comma, so they name no host.
		if last := index + 4; last < len(fields) && (!cut || last+1 < len(fields)) &&
			len(fields[last]) <= maxHostID && safeHostID(fields[last]) {
			commit.WriterHostID = fields[last]
		}
		commits = append(commits, commit)
	}
	return commits
}

// readHistoryFiles adds the changed files that match, without those a former
// call added. It returns how many commits have their complete list.
func readHistoryFiles(ctx context.Context, checkout string, commits []HistoryCommit, pathspecs []string) (int, error) {
	if len(commits) == 0 {
		return 0, nil
	}
	var input strings.Builder
	positions, known := map[string]int{}, map[string]bool{}
	for index, commit := range commits {
		for _, file := range commit.Files {
			known[commit.ID+file.Path] = true
		}
		positions[commit.ID] = index
		input.WriteString(strings.TrimSpace(commit.ID+" "+commit.parent) + "\n")
	}
	output, cut, err := historyGit(ctx, checkout, input.String(), append([]string{"diff-tree", "--stdin", "-z", "-r", "--root", "--raw", "--no-abbrev", "--no-renames",
		"--no-ext-diff", "--no-textconv", "--no-color", "--"}, pathspecs...)...)
	if err != nil {
		return 0, err
	}
	// The output is NUL-terminated: the last token is empty or cut.
	tokens := strings.Split(string(output), "\x00")
	tokens = tokens[:len(tokens)-1]
	current := 0
	for index := 0; index < len(tokens); index++ {
		meta, raw := strings.CutPrefix(tokens[index], ":")
		if !raw {
			current = positions[tokens[index]]
			continue
		}
		fields := strings.Fields(meta)
		if index++; index == len(tokens) || len(fields) != 5 {
			break
		}
		if known[commits[current].ID+tokens[index]] {
			continue
		}
		file := HistoryFile{Path: tokens[index], Change: "modified"}
		switch fields[4] {
		case "A":
			file.Change = "added"
		case "D":
			file.Change = "deleted"
		}
		file.Source, file.Managed = ParseSourcePath(file.Path)
		if file.Managed && file.Source.Scope != "manifest" && file.Source.Asset == "" {
			regular := func(mode, id string) string {
				if mode == "000000" {
					return ""
				}
				file.Unread = file.Unread || !strings.HasPrefix(mode, "100")
				return id
			}
			file.beforeID, file.afterID = regular(fields[0], fields[2]), regular(fields[1], fields[3])
		}
		commits[current].Files = append(commits[current].Files, file)
	}
	if cut {
		return current, nil
	}
	return len(commits), nil
}

// readHistorySettings returns how many commits have all their settings files.
func readHistorySettings(ctx context.Context, checkout string, commits []HistoryCommit) (int, error) {
	var input strings.Builder
	contents := map[string][]byte{}
	for _, commit := range commits {
		for _, file := range commit.Files {
			for _, id := range []string{file.beforeID, file.afterID} {
				if _, seen := contents[id]; id != "" && !seen && !file.Unread {
					contents[id] = nil
					input.WriteString(id + "\n")
				}
			}
		}
	}
	if input.Len() == 0 {
		return len(commits), nil
	}
	output, cut, err := historyGit(ctx, checkout, input.String(), "cat-file", "--batch")
	if err != nil {
		return 0, err
	}
	reached := map[string]bool{}
	for len(output) != 0 {
		header, rest, _ := bytes.Cut(output, []byte("\n"))
		fields := strings.Fields(string(header))
		if len(fields) != 3 { // "<id> missing", or a cut header
			if len(fields) == 2 {
				reached[fields[0]] = true
			}
			output = rest
			continue
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size >= len(rest) {
			break
		}
		reached[fields[0]] = true
		if size <= maxConfigBytes {
			contents[fields[0]] = rest[:size:size]
		}
		output = rest[size+1:]
	}
	whole := len(commits)
	for index := range commits {
		for position := range commits[index].Files {
			file := &commits[index].Files[position]
			for _, side := range []struct {
				id      string
				content *[]byte
			}{{file.beforeID, &file.Before}, {file.afterID, &file.After}} {
				if side.id == "" || file.Unread {
					continue
				}
				*side.content = contents[side.id]
				file.Unread = *side.content == nil
				if cut && !reached[side.id] {
					whole = min(whole, index)
				}
			}
		}
	}
	return whole, nil
}

func objectID(value string) bool {
	return (len(value) == 40 || len(value) == 64) && strings.Trim(value, "0123456789abcdef") == ""
}

// historyGit runs one bounded Git read. It uses neither the operator's nor the
// system's Git configuration, and nothing that the checkout's own
// configuration names is run. cut reports that the output bound was reached.
func historyGit(ctx context.Context, checkout, input string, arguments ...string) (output []byte, cut bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, historyGitTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, "git", append([]string{"-C", checkout, "--no-pager", "--no-replace-objects",
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.pager=cat", "-c", "trailer.separators=:"}, arguments...)...)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			command.Env = append(command.Env, entry)
		}
	}
	// A partial clone would fetch a missing object through its remote's
	// transport, which can name a command.
	command.Env = append(command.Env, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=none")
	command.Stdin = strings.NewReader(input)
	stdout := &historyOutput{}
	command.Stdout = stdout
	command.WaitDelay = time.Second
	err = command.Run()
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if stdout.cut {
		err = nil
	}
	return stdout.content.Bytes(), stdout.cut, err
}

type historyOutput struct {
	content bytes.Buffer
	cut     bool
}

func (output *historyOutput) Write(content []byte) (int, error) {
	if room := maxHistoryOutput - output.content.Len(); len(content) > room {
		output.cut = true
		_, _ = output.content.Write(content[:room])
		return room, errHistoryBound
	}
	return output.content.Write(content)
}

// FetchFailure classifies the text of a failed Git fetch. A locked key that is
// in no agent is "auth": OpenSSH reports it as a plain refusal.
func FetchFailure(text string) string {
	text = strings.ToLower(text)
	for _, class := range []struct {
		name  string
		marks []string
	}{
		{"host-key", []string{"host key verification failed", "remote host identification has changed"}},
		{"key-locked", []string{"agent refused operation", "incorrect passphrase"}},
		{"auth", []string{"permission denied", "authentication failed", "could not read username", "could not read password", "returned error: 401", "returned error: 403"}},
		{"network", []string{"could not resolve host", "connection refused", "connection timed out", "connection reset", "connection closed", "operation timed out",
			"network is unreachable", "no route to host", "failed to connect", "unable to connect", "couldn't connect"}},
	} {
		for _, mark := range class.marks {
			if strings.Contains(text, mark) {
				return class.name
			}
		}
	}
	return "other"
}
