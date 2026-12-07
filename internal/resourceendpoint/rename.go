package resourceendpoint

import (
	"errors"
	"os"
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
