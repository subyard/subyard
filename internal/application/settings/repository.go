package settings

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

const maxGitDiagnosticBytes = 4096

const gitStatusTimeout = 15 * time.Second

const gitCandidatePrefix = ".subyard-config-git-candidate-"

var (
	errGitFetch = errors.New("fetch isolated Git candidate")
	errGitClone = errors.New("Git clone failed; configure Git authentication on this owner host")
)

// GitRefusal is a refusal of the Git server. Failures of the local checkout stay plain.
type GitRefusal struct {
	error
	Class string `json:"-"`
}

func (refusal GitRefusal) Unwrap() error { return refusal.error }

func classifyGitRefusal(err error) error {
	class := configsync.FetchFailure(err.Error())
	if class == "other" {
		return err
	}
	return GitRefusal{error: err, Class: class}
}

type GitState struct {
	Checkout       string
	Head           string
	Branch         string
	Upstream       string
	UpstreamCommit string
	RemoteName     string
	RemoteURL      string
	RemoteRaw      string
	Worktree       string
	Staged         int
	Unstaged       int
	Untracked      int
	Conflicts      int
	Paths          []GitPath `json:"-"`
	Ahead          int
	Behind         int
	Relation       string
	FetchState     string
	LastFetch      string
	Problem        error
}

// GitPath is one changed path of the checkout, relative to its root.
type GitPath struct {
	Path  string `json:"path"`
	State string `json:"state"`
}

// GitFetch is one fetch of the registered upstream: fresh, failed with a
// class of failure, or unavailable. A fresh one names a private checkout that
// holds the commits of State until Release.
type GitFetch struct {
	Result, Failure, Checkout string
	State                     configsync.HistoryState
	Release                   func()
}

type gitCandidate struct {
	parent       string
	Checkout     string
	remoteCommit string
	ahead        int
	behind       int
}

func (service *Service) prepareGitCandidate(
	ctx context.Context,
	registered string,
	state GitState,
) (*gitCandidate, error) {
	if state.RemoteName == "" || state.RemoteRaw == "" {
		return nil, errors.New("registered checkout has no readable Git upstream remote")
	}
	remoteBranch := strings.TrimPrefix(state.Upstream, state.RemoteName+"/")
	if remoteBranch == state.Upstream || remoteBranch == "" ||
		strings.HasPrefix(remoteBranch, "refs/") {
		return nil, errors.New("upstream branch cannot be mapped to an exact remote branch")
	}
	parent, err := os.MkdirTemp("", gitCandidatePrefix)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		_ = os.Remove(parent)
		return nil, err
	}
	candidate := &gitCandidate{
		parent: parent, Checkout: filepath.Join(parent, "checkout"),
	}
	if err := service.cloneRegisteredSource(
		ctx, registered, candidate.Checkout,
	); err != nil {
		candidate.cleanup()
		return nil, fmt.Errorf("prepare isolated Git candidate: %w", err)
	}
	if err := service.gitRun(
		ctx, candidate.Checkout, "remote", "set-url", "origin", state.RemoteRaw,
	); err != nil {
		candidate.cleanup()
		return nil, fmt.Errorf("configure isolated Git candidate remote: %w", err)
	}
	if err := service.forPlan(ctx).gitRun(
		ctx, candidate.Checkout, "fetch", "--quiet", "--prune", "--", "origin",
	); err != nil {
		candidate.cleanup()
		return nil, classifyGitRefusal(fmt.Errorf("%w: %w", errGitFetch, err))
	}
	head, err := service.gitOutput(
		ctx, candidate.Checkout, "rev-parse", "--verify", "HEAD",
	)
	if err != nil || strings.TrimSpace(head) != state.Head {
		candidate.cleanup()
		return nil, errors.New("registered checkout HEAD changed while preparing candidate")
	}
	candidate.remoteCommit, err = service.gitOutput(
		ctx, candidate.Checkout, "rev-parse", "--verify", "origin/"+remoteBranch,
	)
	if err != nil {
		candidate.cleanup()
		return nil, errors.New("cannot resolve the exact upstream in isolated candidate")
	}
	candidate.remoteCommit = strings.TrimSpace(candidate.remoteCommit)
	counts, err := service.gitOutput(
		ctx, candidate.Checkout, "rev-list", "--left-right", "--count",
		state.Head+"..."+candidate.remoteCommit,
	)
	fields := strings.Fields(counts)
	if err != nil || len(fields) != 2 {
		candidate.cleanup()
		return nil, errors.New("cannot determine exact candidate relation to upstream")
	}
	candidate.ahead, err = strconv.Atoi(fields[0])
	if err == nil {
		candidate.behind, err = strconv.Atoi(fields[1])
	}
	if err != nil {
		candidate.cleanup()
		return nil, errors.New("cannot parse exact candidate relation to upstream")
	}
	return candidate, nil
}

// checkoutUpstream moves an isolated candidate to the fetched upstream.
func (service *Service) checkoutUpstream(ctx context.Context, candidate *gitCandidate) error {
	if err := service.gitRun(ctx, candidate.Checkout, "checkout", "--quiet", "--detach", candidate.remoteCommit); err != nil {
		return fmt.Errorf("prepare upstream candidate: %w", err)
	}
	return nil
}

func (candidate *gitCandidate) cleanup() {
	if candidate == nil || candidate.parent == "" ||
		filepath.Dir(candidate.Checkout) != candidate.parent ||
		!strings.HasPrefix(filepath.Base(candidate.parent), gitCandidatePrefix) {
		return
	}
	_ = os.RemoveAll(candidate.parent)
	candidate.parent = ""
	candidate.Checkout = ""
}

func (service *Service) fetchRegisteredUpstream(
	ctx context.Context,
	checkout string,
	remote string,
	expectedURL string,
	expectedCommit string,
) error {
	actualURL, err := service.gitOutput(ctx, checkout, "remote", "get-url", remote)
	if err != nil || strings.TrimSpace(actualURL) != expectedURL {
		return fmt.Errorf("%w: upstream remote changed after preview", domain.ErrPlanStale)
	}
	if err := service.gitRun(
		ctx, checkout, "fetch", "--quiet", "--prune", "--", remote,
	); err != nil {
		return fmt.Errorf("refresh upstream after consent: %w", err)
	}
	upstream, err := service.gitOutput(
		ctx, checkout, "rev-parse", "--verify", "@{upstream}",
	)
	if err != nil || strings.TrimSpace(upstream) != expectedCommit {
		return fmt.Errorf("%w: upstream changed after preview; rerun operation", domain.ErrPlanStale)
	}
	return nil
}

func (service *Service) InspectGit(
	ctx context.Context,
	checkout string,
) GitState {
	state := GitState{
		Checkout: checkout, Worktree: "unknown", Relation: "unknown",
		FetchState: "offline-cached",
	}
	info, err := os.Lstat(checkout)
	if err != nil {
		state.Problem = fmt.Errorf("checkout unavailable: %w", err)
		return state
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		state.Problem = errors.New("checkout is not a real directory")
		return state
	}
	top, err := service.gitInspect(ctx, checkout, "rev-parse", "--show-toplevel")
	if err != nil {
		state.Problem = err
		return state
	}
	top, err = filepath.Abs(strings.TrimSpace(top))
	if err != nil || filepath.Clean(top) != filepath.Clean(checkout) {
		state.Problem = errors.New("checkout root does not match the registered path")
		return state
	}
	state.Head, err = service.gitInspect(ctx, checkout, "rev-parse", "--verify", "HEAD")
	if err != nil {
		state.Problem = err
		return state
	}
	state.Head = strings.TrimSpace(state.Head)
	branch, branchErr := service.gitInspect(
		ctx, checkout, "symbolic-ref", "--quiet", "--short", "HEAD",
	)
	if branchErr == nil {
		state.Branch = strings.TrimSpace(branch)
	} else {
		state.Branch = "detached"
	}
	upstream, upstreamErr := service.gitInspect(
		ctx, checkout, "rev-parse", "--abbrev-ref", "--symbolic-full-name",
		"@{upstream}",
	)
	if upstreamErr == nil {
		state.Upstream = strings.TrimSpace(upstream)
		if slash := strings.IndexByte(state.Upstream, '/'); slash > 0 {
			state.RemoteName = state.Upstream[:slash]
		}
	}
	if state.RemoteName != "" {
		raw, remoteErr := service.gitInspect(
			ctx, checkout, "remote", "get-url", state.RemoteName,
		)
		if remoteErr == nil {
			state.RemoteRaw = strings.TrimSpace(raw)
			state.RemoteURL = sanitizeGitURL(state.RemoteRaw)
		}
	}
	state.LastFetch = service.gitLastFetch(ctx, checkout)

	porcelain, statusErr := service.gitInspectBytes(
		ctx, checkout, "status", "--porcelain=v1", "-z", "--untracked-files=all",
	)
	if statusErr == nil {
		parseGitPorcelain(&state, porcelain)
	}
	if state.Upstream != "" {
		state.UpstreamCommit, _ = service.gitInspect(
			ctx, checkout, "rev-parse", "--verify", "@{upstream}",
		)
		state.UpstreamCommit = strings.TrimSpace(state.UpstreamCommit)
		counts, countErr := service.gitInspect(
			ctx, checkout, "rev-list", "--left-right", "--count",
			"HEAD...@{upstream}",
		)
		if countErr == nil {
			fields := strings.Fields(counts)
			if len(fields) == 2 {
				state.Ahead, _ = strconv.Atoi(fields[0])
				state.Behind, _ = strconv.Atoi(fields[1])
				state.Relation = gitRelation(state.Ahead, state.Behind)
			}
		}
	} else {
		state.Upstream = "not configured"
	}
	if statusErr != nil && state.Problem == nil {
		state.Problem = statusErr
	}
	return state
}

func (service *Service) RefreshGitStatus(ctx context.Context, state *GitState) {
	if state.RemoteName == "" || state.RemoteRaw == "" {
		state.FetchState = "unavailable"
		return
	}
	if state.Problem != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, gitStatusTimeout)
	defer cancel()
	candidate, err := service.prepareGitCandidate(ctx, state.Checkout, *state)
	if err != nil {
		state.FetchState = "failed"
		state.Problem = fmt.Errorf(
			"fetch failed: %s", RedactGitDiagnostic(err.Error(), *state),
		)
		return
	}
	defer candidate.cleanup()
	state.FetchState = "fresh"
	state.LastFetch = service.gitLastFetch(ctx, candidate.Checkout)
	state.UpstreamCommit = candidate.remoteCommit
	state.Ahead = candidate.ahead
	state.Behind = candidate.behind
	state.Relation = gitRelation(state.Ahead, state.Behind)
}

// FetchGitHistory fetches the registered upstream into a private
// candidate, as config sync status does, and leaves the checkout unchanged.
func (service *Service) FetchGitHistory(ctx context.Context, record configsync.SourceRecord) GitFetch {
	state := service.InspectGit(ctx, record.Checkout)
	VerifyGitRegistration(record, &state)
	if state.Problem != nil || state.RemoteName == "" || state.RemoteRaw == "" {
		return GitFetch{Result: "unavailable"}
	}
	ctx, cancel := context.WithTimeout(ctx, gitStatusTimeout)
	defer cancel()
	candidate, err := service.withoutPrompts().prepareGitCandidate(ctx, record.Checkout, state)
	if err == nil {
		return GitFetch{Result: "fresh", Checkout: candidate.Checkout, Release: candidate.cleanup, State: configsync.HistoryState{
			Head: state.Head, Upstream: candidate.remoteCommit, LastFetch: service.gitLastFetch(ctx, candidate.Checkout),
			Ahead: candidate.ahead, Behind: candidate.behind}}
	}
	failure := "other"
	switch {
	case ctx.Err() != nil:
		failure = "network"
	case errors.Is(err, errGitFetch):
		failure = configsync.FetchFailure(err.Error())
	}
	return GitFetch{Result: "failed", Failure: failure}
}

func parseGitPorcelain(state *GitState, output []byte) {
	records := bytes.Split(output, []byte{0})
	for index := 0; index < len(records); index++ {
		record := records[index]
		if len(record) < 3 {
			continue
		}
		x, y := record[0], record[1]
		if x == '?' && y == '?' {
			state.Untracked++
			state.Paths = append(state.Paths, GitPath{Path: string(record[3:]), State: "untracked"})
			continue
		}
		pathState := "unstaged"
		if x != ' ' {
			pathState = "staged"
		}
		if gitConflictCode(string(record[:2])) {
			state.Conflicts++
			pathState = "conflicted"
		}
		state.Paths = append(state.Paths, GitPath{Path: string(record[3:]), State: pathState})
		if x != ' ' && x != '?' {
			state.Staged++
		}
		if y != ' ' && y != '?' {
			state.Unstaged++
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			index++
		}
	}
	if state.Conflicts != 0 {
		state.Worktree = "conflicted"
	} else if state.Staged != 0 || state.Unstaged != 0 || state.Untracked != 0 {
		state.Worktree = "dirty"
	} else {
		state.Worktree = "clean"
	}
}

func gitConflictCode(code string) bool {
	switch code {
	case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
		return true
	default:
		return false
	}
}

func gitRelation(ahead, behind int) string {
	switch {
	case ahead == 0 && behind == 0:
		return "up-to-date"
	case ahead != 0 && behind == 0:
		return "ahead"
	case ahead == 0 && behind != 0:
		return "behind"
	default:
		return "diverged"
	}
}

func sanitizeGitURL(value string) string {
	if value == "" {
		return ""
	}
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return "<redacted-invalid-url>"
		}
		if parsed.User != nil {
			if parsed.Scheme == "ssh" {
				parsed.User = url.User(parsed.User.Username())
			} else {
				parsed.User = nil
			}
		}
		parsed.RawQuery = ""
		parsed.Fragment = ""
		return parsed.String()
	}
	if ports.GitSCPStyle(value) {
		return value
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return "<redacted-remote>"
}

func VerifyGitRegistration(
	record configsync.SourceRecord,
	state *GitState,
) {
	if record.Origin == "" {
		return
	}
	if state.RemoteName == "" || state.RemoteRaw == "" {
		if state.Problem == nil {
			state.Problem = errors.New(
				"registered Git origin is no longer configured for the upstream",
			)
		}
		return
	}
	if state.RemoteRaw != record.Origin {
		state.Problem = errors.New(
			"Git remote identity changed after source registration",
		)
	}
}

func (service *Service) gitLastFetch(ctx context.Context, checkout string) string {
	path, err := service.gitInspect(ctx, checkout, "rev-parse", "--git-path", "FETCH_HEAD")
	if err != nil {
		return "never"
	}
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(checkout, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "never"
	}
	return info.ModTime().UTC().Format(time.RFC3339)
}

func RedactGitDiagnostic(message string, state GitState) string {
	if state.RemoteRaw != "" {
		message = strings.ReplaceAll(message, state.RemoteRaw, state.RemoteURL)
	}
	return BoundedGitText(message)
}

func BoundedGitText(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	if len(value) > maxGitDiagnosticBytes {
		return value[:maxGitDiagnosticBytes] + "..."
	}
	return value
}

// checkPreparedGit rechecks the local checkout facts after consent. The
// remote upstream is fetched again only by an apply, once and before its first
// write; a no-op changes nothing that a moved upstream could invalidate.
func (service *Service) checkPreparedGit(ctx context.Context, checkout, head, remote, remoteURL string) error {
	current, err := service.gitInspect(ctx, checkout, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(current) != head {
		return fmt.Errorf("%w: checkout HEAD changed after preview", domain.ErrPlanStale)
	}
	state := service.InspectGit(ctx, checkout)
	if state.Problem != nil || state.RemoteName != remote || state.RemoteRaw != remoteURL {
		return fmt.Errorf("%w: registered upstream changed after preview", domain.ErrPlanStale)
	}
	return nil
}

func (service *Service) registrationGuard(loaded config.Loaded) (func(context.Context) error, error) {
	record, exists, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	binding := appoperation.StateDigest(struct {
		Record any
		Exists bool
	}{record, exists})
	return func(context.Context) error {
		current, present, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
		if err != nil {
			return err
		}
		if binding != appoperation.StateDigest(struct {
			Record any
			Exists bool
		}{current, present}) {
			return fmt.Errorf("%w: configuration source registration changed after preview", domain.ErrPlanStale)
		}
		return nil
	}, nil
}
