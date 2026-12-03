package resourceendpoint

import (
	"context"
	"errors"
	"fmt"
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
	changed := false
	for index := range current.Allocations {
		switch current.Allocations[index].Yard {
		case old:
			current.Allocations[index].Yard = renamed
			changed = true
		}
	}
	if !changed {
		return nil
	}
	seen := map[string]bool{}
	for _, saved := range current.Allocations {
		key := saved.Yard + "\x00" + saved.Resource
		if seen[key] {
			return fmt.Errorf("yard %s already has an endpoint for %s", renamed, saved.Resource)
		}
		seen[key] = true
	}
	return writeState(directory, current)
}
