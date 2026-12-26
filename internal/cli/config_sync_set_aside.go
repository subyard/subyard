package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
)

// configSetAsideRefs is outside refs/heads and refs/tags, so that no ordinary
// push sends a name and no clone copies one.
const configSetAsideRefs = "refs/set-aside/"

// configCheckoutRefusal is a checkout state that config sync pull --set-aside resolves.
type configCheckoutRefusal struct{ code, text, message string }

func (refusal configCheckoutRefusal) Error() string { return refusal.message }

func configCheckoutDirty(state configGitState) error {
	message := fmt.Sprintf("checkout is %s; review it with git -C %q status --short", state.Worktree, state.Checkout)
	if state.Worktree != "dirty" {
		return errors.New(message) // Conflicts are resolved with Git first.
	}
	return configCheckoutRefusal{"config-checkout-dirty", "The configuration checkout has uncommitted or untracked files.", message}
}

func configCheckoutDiverged(message string) error {
	return configCheckoutRefusal{"config-checkout-diverged", "The configuration checkout and its upstream both have new commits.", message}
}

// planRefusal adds Git server and checkout refusals to preparation errors.
func (handler *rpcHandler) planRefusal(definition command.Definition, err error) error {
	failure := preparationRPCError(definition, err)
	var fault *rpc.Error
	if !errors.As(failure, &fault) {
		return failure
	}
	var git configGitRefusal
	if errors.As(err, &git) {
		refusal := rpc.Refusal{Source: rpc.RefusalSourceHost, Code: "config-git-" + git.class}
		switch git.class {
		case "network":
			refusal.Text = "The configuration Git server is unreachable."
			refusal.Next = "Check the owner host's network connection to the Git server, then retry."
		case "auth":
			refusal.Text = "The configuration Git server rejected authentication."
			refusal.Next = "Check Git credentials and repository access on the owner host, or unlock the SSH key in its agent, then retry."
		case "key-locked":
			refusal.Text = "The SSH agent refused to use the key for the configuration Git server."
			refusal.Next = "Unlock or confirm the key in the owner host's SSH agent, then retry."
		case "host-key":
			refusal.Text = "The configuration Git server's SSH host key could not be verified."
			refusal.Next = "Verify the host key with the server administrator and update the owner host's known hosts, then retry."
		}
		data, _ := rpc.DecodeErrorData(fault)
		var collected *domain.Refusals
		data.Incomplete = data.Incomplete || errors.As(err, &collected)
		data.Refusals = append(data.Refusals, refusal)
		return rpc.RefusalError(fault.Code, fault.Message, data)
	}
	var refusal configCheckoutRefusal
	if !errors.As(err, &refusal) {
		return failure
	}
	return rpc.RefusalError(fault.Code, fault.Message, rpc.ErrorData{Refusals: []rpc.Refusal{{
		Source: rpc.RefusalSourceHost, Code: refusal.code, Text: refusal.text,
		Next:   "publish or discard the local changes with Git, or run yard config sync pull --set-aside to keep them under a local name and take the shared version",
		Repair: handler.repair(handler.loaded.Context.YardName, []string{"config", "sync", "pull", "--set-aside"}),
	}}})
}

// configSetAsideRefusals names the local states that a set-aside cannot store.
func (cli *CLI) configSetAsideRefusals(ctx context.Context, state configGitState) (refusals []error) {
	for _, operation := range []struct{ head, name string }{
		{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
	} {
		if _, err := cli.configGitInspectOutput(ctx, state.Checkout, "rev-parse", "--verify", "--quiet", operation.head); err == nil {
			refusals = append(refusals, fmt.Errorf("a Git %s is in progress; finish or abort it first", operation.name))
		}
	}
	if state.Conflicts != 0 {
		refusals = append(refusals, errors.New("checkout has conflicted files; resolve them with Git first"))
	}
	index, err := cli.configGitInspectOutput(ctx, state.Checkout, "ls-files", "--stage", "-z")
	if err != nil {
		return append(refusals, err)
	}
	for _, path := range state.Paths {
		// Git lists an untracked repository as a directory and a tracked one with mode 160000.
		if strings.HasSuffix(path.Path, "/") || slices.ContainsFunc(strings.Split(index, "\x00"), func(entry string) bool {
			return strings.HasPrefix(entry, "160000 ") && strings.HasSuffix(entry, "\t"+path.Path)
		}) {
			refusals = append(refusals, fmt.Errorf("%q is a Git repository inside the checkout, which a commit cannot store; move it away first", path.Path))
		}
	}
	return refusals
}

// configIgnoredRefusal finds an ignored file that the shared version would
// overwrite without a question, or that would block the import after the move.
func (cli *CLI) configIgnoredRefusal(ctx context.Context, checkout, hostID string, candidate *configGitCandidate) error {
	ignored, err := cli.configGitInspectOutput(ctx, checkout, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return err
	}
	shared, err := cli.configGitInspectOutput(ctx, candidate.checkout, "ls-tree", "-r", "-z", "--name-only", candidate.remoteCommit)
	if err != nil {
		return err
	}
	within := func(path, root string) bool { return path == root || strings.HasPrefix(path, root+"/") }
	tracked := strings.FieldsFunc(shared, func(char rune) bool { return char == 0 })
	for _, path := range strings.FieldsFunc(ignored, func(char rune) bool { return char == 0 }) {
		path = strings.TrimSuffix(path, "/")
		if within(path, "subyard-config.json") || within(path, "shared") || within(path, "hosts/"+hostID) ||
			slices.ContainsFunc(tracked, func(name string) bool { return within(path, name) || within(name, path) }) {
			return fmt.Errorf("ignored file %q is in the way of the shared version; move it out of the checkout first", path)
		}
	}
	return nil
}

func (cli *CLI) configSetAsideNames(ctx context.Context, checkout string) ([]string, error) {
	output, err := cli.configGitInspectOutput(ctx, checkout, "for-each-ref", "--format=%(refname)", configSetAsideRefs)
	names := strings.Fields(output)
	for index := range names {
		names[index] = strings.TrimPrefix(names[index], configSetAsideRefs)
	}
	return names, err
}

// freeConfigSetAsideName is the local date, numbered from its second use on.
func (cli *CLI) freeConfigSetAsideName(ctx context.Context, checkout string) (string, error) {
	names, err := cli.configSetAsideNames(ctx, checkout)
	if err != nil {
		return "", err
	}
	clock := cli.options.Clock
	if clock == nil {
		clock = wallClock{}
	}
	date := clock.Now().Format("2006-01-02")
	name := date
	for number := 2; slices.Contains(names, name); number++ {
		name = fmt.Sprintf("%s-%d", date, number)
	}
	return name, nil
}

func (prepared *preparedConfigSyncPull) setAsideText() string {
	parts := []string{}
	if commits := prepared.candidate.ahead; commits != 0 {
		parts = append(parts, strings.Replace(configCommitCount(commits), " ", " local ", 1))
	}
	switch files := len(prepared.state.Paths); files {
	case 0:
	case 1:
		parts = append(parts, "1 uncommitted file")
	default:
		parts = append(parts, fmt.Sprintf("%d uncommitted files", files))
	}
	return "set aside " + strings.Join(parts, " and ") + " as set-aside/" + prepared.setAside
}

// moveConfigCheckoutAside stores the local state under its name and then moves
// the checkout to the shared commit. The order is the safety: the name holds a
// staged version before the index loses it, and every file before the directory
// does; Git checks every path before it writes the first one, and the branch
// moves last. Every write is flushed before the next one replaces its source.
func (cli *CLI) moveConfigCheckoutAside(ctx context.Context, prepared *preparedConfigSyncPull) error {
	// The upstream was fetched since the plan was checked: check again right before the first write.
	refusals := append(cli.configSetAsideRefusals(ctx, cli.inspectConfigGit(ctx, prepared.checkout)),
		cli.configIgnoredRefusal(ctx, prepared.checkout, prepared.hostID, prepared.candidate))
	if err := domain.CollectRefusals(refusals...); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
	}
	git := func(arguments ...string) (string, error) {
		output, err := cli.configGitOutputBytesWithEnvironment(ctx, prepared.checkout, map[string]string{
			"GIT_AUTHOR_NAME": "Subyard", "GIT_AUTHOR_EMAIL": "subyard@localhost",
			"GIT_COMMITTER_NAME": "Subyard", "GIT_COMMITTER_EMAIL": "subyard@localhost",
		}, append([]string{"-c", "core.fsync=all"}, arguments...)...)
		return strings.TrimSpace(string(output)), err
	}
	snapshot, named := prepared.expectedHead, ""
	// store commits the index on top of the snapshot, if it differs.
	store := func(message string) error {
		tree, err := git("write-tree")
		if err != nil {
			return err
		}
		committed, err := git("rev-parse", "--verify", snapshot+"^{tree}")
		if err != nil {
			return err
		}
		if tree != committed {
			snapshot, err = git("commit-tree", "-p", snapshot, "-m", message, tree)
		}
		return err
	}
	name := func() error {
		// An empty old value lets Git only create the name.
		if _, err := git("update-ref", configSetAsideRefs+prepared.setAside, snapshot, named); err != nil {
			return fmt.Errorf("name the local state set-aside/%s: %w", prepared.setAside, err)
		}
		named = snapshot
		return nil
	}
	if err := store("Staged changes set aside by Subyard"); err != nil {
		return fmt.Errorf("store staged files: %w", err)
	}
	if snapshot != prepared.expectedHead {
		if err := name(); err != nil {
			return err
		}
	}
	if _, err := git("add", "--all"); err != nil {
		return fmt.Errorf("collect uncommitted files: %w", err)
	}
	if err := store("Uncommitted changes set aside by Subyard"); err != nil {
		return fmt.Errorf("store uncommitted files: %w", err)
	}
	if err := name(); err != nil {
		return err
	}
	if _, err := git("read-tree", "-m", "-u", snapshot, prepared.expectedRemote); err != nil {
		return fmt.Errorf("the checkout was not moved to the shared version; its state is also kept as set-aside/%s: %w", prepared.setAside, err)
	}
	if _, err := git("update-ref", "-m", "config sync pull --set-aside", "refs/heads/"+prepared.state.Branch,
		prepared.expectedRemote, prepared.expectedHead); err != nil {
		return fmt.Errorf("move the branch to the shared version; the local state is kept as set-aside/%s: %w", prepared.setAside, err)
	}
	return nil
}
