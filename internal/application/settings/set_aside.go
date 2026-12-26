package settings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

func CommitCount(count int) string {
	if count == 1 {
		return "1 commit"
	}
	return fmt.Sprintf("%d commits", count)
}

// setAsideRefs is outside refs/heads and refs/tags, so that no ordinary
// push sends a name and no clone copies one.
const setAsideRefs = "refs/set-aside/"

// CheckoutRefusal is a checkout state that config sync pull --set-aside resolves.
type CheckoutRefusal struct{ Code, Text, message string }

func (refusal CheckoutRefusal) Error() string { return refusal.message }

func checkoutDirty(state GitState) error {
	message := fmt.Sprintf("checkout is %s; review it with git -C %q status --short", state.Worktree, state.Checkout)
	if state.Worktree != "dirty" {
		return errors.New(message) // Conflicts are resolved with Git first.
	}
	return CheckoutRefusal{"config-checkout-dirty", "The configuration checkout has uncommitted or untracked files.", message}
}

func checkoutDiverged(message string) error {
	return CheckoutRefusal{"config-checkout-diverged", "The configuration checkout and its upstream both have new commits.", message}
}

// setAsideRefusals names the local states that a set-aside cannot store.
func (service *Service) setAsideRefusals(ctx context.Context, state GitState) (refusals []error) {
	for _, operation := range []struct{ head, name string }{
		{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
	} {
		if _, err := service.gitInspect(ctx, state.Checkout, "rev-parse", "--verify", "--quiet", operation.head); err == nil {
			refusals = append(refusals, fmt.Errorf("a Git %s is in progress; finish or abort it first", operation.name))
		}
	}
	if state.Conflicts != 0 {
		refusals = append(refusals, errors.New("checkout has conflicted files; resolve them with Git first"))
	}
	index, err := service.gitInspect(ctx, state.Checkout, "ls-files", "--stage", "-z")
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

// ignoredRefusal finds an ignored file that the shared version would
// overwrite without a question, or that would block the import after the move.
func (service *Service) ignoredRefusal(ctx context.Context, checkout, hostID string, candidate *GitCandidate) error {
	ignored, err := service.gitInspect(ctx, checkout, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return err
	}
	shared, err := service.gitInspect(ctx, candidate.Checkout, "ls-tree", "-r", "-z", "--name-only", candidate.remoteCommit)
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

func (service *Service) SetAsideNames(ctx context.Context, checkout string) ([]string, error) {
	output, err := service.gitInspect(ctx, checkout, "for-each-ref", "--format=%(refname)", setAsideRefs)
	names := strings.Fields(output)
	for index := range names {
		names[index] = strings.TrimPrefix(names[index], setAsideRefs)
	}
	return names, err
}

// freeSetAsideName is the local date, numbered from its second use on.
func (service *Service) freeSetAsideName(ctx context.Context, checkout string) (string, error) {
	names, err := service.SetAsideNames(ctx, checkout)
	if err != nil {
		return "", err
	}
	date := service.now().Format("2006-01-02")
	name := date
	for number := 2; slices.Contains(names, name); number++ {
		name = fmt.Sprintf("%s-%d", date, number)
	}
	return name, nil
}

// moveCheckoutAside stores the local state under its name and then moves
// the checkout to the shared commit. The order is the safety: the name holds a
// staged version before the index loses it, and every file before the directory
// does; Git checks every path before it writes the first one, and the branch
// moves last. Every write is flushed before the next one replaces its source.
func (service *Service) moveCheckoutAside(ctx context.Context, prepared *PreparedPull) error {
	// The upstream was fetched since the plan was checked: check again right before the first write.
	refusals := append(service.setAsideRefusals(ctx, service.InspectGit(ctx, prepared.Checkout)),
		service.ignoredRefusal(ctx, prepared.Checkout, prepared.hostID, prepared.candidate))
	if err := domain.CollectRefusals(refusals...); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
	}
	git := func(arguments ...string) (string, error) {
		output, err := service.gitOutputWithEnvironment(ctx, prepared.Checkout, map[string]string{
			"GIT_AUTHOR_NAME": "Subyard", "GIT_AUTHOR_EMAIL": "subyard@localhost",
			"GIT_COMMITTER_NAME": "Subyard", "GIT_COMMITTER_EMAIL": "subyard@localhost",
		}, append([]string{"-c", "core.fsync=all"}, arguments...)...)
		return strings.TrimSpace(string(output)), err
	}
	snapshot, named := prepared.ExpectedHead, ""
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
		if _, err := git("update-ref", setAsideRefs+prepared.SetAside, snapshot, named); err != nil {
			return fmt.Errorf("name the local state set-aside/%s: %w", prepared.SetAside, err)
		}
		named = snapshot
		return nil
	}
	if err := store("Staged changes set aside by Subyard"); err != nil {
		return fmt.Errorf("store staged files: %w", err)
	}
	if snapshot != prepared.ExpectedHead {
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
	if _, err := git("read-tree", "-m", "-u", snapshot, prepared.ExpectedRemote); err != nil {
		return fmt.Errorf("the checkout was not moved to the shared version; its state is also kept as set-aside/%s: %w", prepared.SetAside, err)
	}
	if _, err := git("update-ref", "-m", "config sync pull --set-aside", "refs/heads/"+prepared.State.Branch,
		prepared.ExpectedRemote, prepared.ExpectedHead); err != nil {
		return fmt.Errorf("move the branch to the shared version; the local state is kept as set-aside/%s: %w", prepared.SetAside, err)
	}
	return nil
}
