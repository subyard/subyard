package cli

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardstate"
)

func (cli *CLI) initializeOwnerAdmission() {
	if cli.ownerAdmissionMutex == nil {
		cli.ownerAdmissionMutex = &sync.Mutex{}
	}
}

// Audit and native writers share the command's original installation authority.
// An audit only writes DataHome; other roots remain facts for their own writers.
func (cli *CLI) auditWriteAdmission(home string) func(context.Context) (func(), bool, error) {
	loaded := config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{DataHome: home}}}
	_, _ = cli.originalOwnerWrite(loaded)
	return func(ctx context.Context) (func(), bool, error) {
		admission, err := cli.originalOwnerWrite(loaded)
		if err != nil {
			return func() {}, false, nil
		}
		generation := admission.generation
		admission.generation = nil
		if cli.ownerMutationLock == nil {
			for _, root := range generation {
				if root.Path == home {
					admission.generation = []uninstall.Tree{root}
				}
			}
		}
		// An already admitted transaction may have published its own roots.
		// acquireOwnerMutation still verifies the held descriptor and epoch.
		release, err := cli.acquireOwnerMutation(ctx, admission, false, true)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, false, err
			}
			return func() {}, false, nil
		}
		return release, true, nil
	}
}

// Called with the admission mutex and stable owner barrier held. Only the
// command's own first home publication can refine its original absent fact.
func (cli *CLI) acceptOwnerHomePublication(home string, epoch uint64, created uninstall.Tree) {
	if original := cli.ownerAdmission; original != nil && original.home == home && original.epoch == epoch {
		for index, root := range original.generation {
			if root.Path == home && len(root.Entries) == 0 {
				original.generation[index] = created
			}
		}
	}
}

// sessionLogAdmission fences a long-lived session's log writes against the
// installation generation the session started in. Unlike auditWriteAdmission
// it keeps no writer state, so concurrent callers may use it: each write waits
// for the owner barrier only until ctx ends and never creates the data home.
func (cli *CLI) sessionLogAdmission(home string) func(context.Context) (func(), bool, error) {
	loaded := config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{DataHome: home}}}
	admission, err := cli.originalOwnerWrite(loaded)
	var root *uninstall.Tree
	for index := range admission.generation {
		if admission.generation[index].Path == home && len(admission.generation[index].Entries) > 0 {
			root = &admission.generation[index]
		}
	}
	return func(ctx context.Context) (func(), bool, error) {
		if err != nil || root == nil {
			return func() {}, false, nil
		}
		_, unlock, lockErr := uninstall.OwnerLock(ctx, home, nil)
		if lockErr != nil {
			return func() {}, false, nil
		}
		if uninstall.Admit(home, []uninstall.Tree{*root}, admission.epoch, false, true) != nil {
			unlock()
			return func() {}, false, nil
		}
		return unlock, true, nil
	}
}

// yardStateWriteAdmission admits a write of the yard-state store. No other
// owner state depends on the store, so its writers share the owner barrier
// with observations, such as the release gate, and wait out only an owner
// mutation or a full uninstall. The installation epoch fences a write after an
// uninstall, and the store's own lock serializes its writers. A command that
// holds the owner barrier writes under it.
func (cli *CLI) yardStateWriteAdmission(store yardstate.Store) func(context.Context) (func(), bool, error) {
	home := filepath.Dir(store.Root)
	if cli.ownerMutationLock != nil {
		return cli.auditWriteAdmission(home)
	}
	loaded := config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{DataHome: home}}}
	admission, err := cli.originalOwnerWrite(loaded)
	var generation []uninstall.Tree
	for _, root := range admission.generation {
		if root.Path == home {
			generation = append(generation, root)
		}
	}
	waitEnded := func(err error) bool {
		return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	}
	return func(ctx context.Context) (func(), bool, error) {
		if err != nil {
			return func() {}, false, nil
		}
		_, unlockOwner, lockErr := uninstall.OwnerSharedLock(ctx, home)
		if lockErr != nil {
			if waitEnded(lockErr) {
				return nil, false, lockErr
			}
			return func() {}, false, nil
		}
		if uninstall.Admit(home, generation, admission.epoch, false, true) != nil {
			unlockOwner()
			return func() {}, false, nil
		}
		unlockStore, lockErr := store.LockWrites(ctx)
		if lockErr != nil {
			unlockOwner()
			if waitEnded(lockErr) {
				return nil, false, lockErr
			}
			return func() {}, false, nil
		}
		return func() { unlockStore(); unlockOwner() }, true, nil
	}
}
