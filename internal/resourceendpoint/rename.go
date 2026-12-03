package resourceendpoint

import (
	"context"
	"errors"
	"os"

	"github.com/Subyard/Subyard/internal/domain"
)

// YardAllocations lists the resources with a saved endpoint for one yard.
func YardAllocations(directory, yard string) ([]string, error) {
	if _, err := os.Lstat(directory); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	current, err := readState(directory)
	if err != nil {
		return nil, err
	}
	var resources []string
	for _, saved := range current.Allocations {
		if saved.Yard == yard {
			resources = append(resources, saved.Resource)
		}
	}
	return resources, nil
}

// RenameYard moves every saved endpoint of a renamed yard to its new name and
// keeps hosts and ports. It is idempotent: a completed rename is a no-op.
func RenameYard(ctx context.Context, directory, old, renamed string) error {
	if !domain.SafeName(old) || !domain.SafeName(renamed) || old == renamed {
		return errors.New("invalid endpoint yard rename")
	}
	if _, err := os.Lstat(directory); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	lock, err := acquireLock(ctx, directory)
	if err != nil {
		return err
	}
	defer lock.Release()
	current, err := readState(directory)
	if err != nil {
		return err
	}
	// An endpoint the renamed yard already saved for a resource wins over the
	// old name's, so the rename always converges.
	taken := map[string]bool{}
	for _, saved := range current.Allocations {
		if saved.Yard == renamed {
			taken[saved.Resource] = true
		}
	}
	changed := false
	kept := current.Allocations[:0]
	for _, saved := range current.Allocations {
		if saved.Yard == old {
			changed = true
			if taken[saved.Resource] {
				continue
			}
			saved.Yard = renamed
		}
		kept = append(kept, saved)
	}
	if !changed {
		return nil
	}
	current.Allocations = kept
	return writeState(directory, current)
}
