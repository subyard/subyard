package state

import (
	"context"
	"errors"

	"github.com/Subyard/Subyard/internal/domain"
)

// OpenProjects opens a yard's project records for use by their owner, after
// repairing the permissions and names that earlier releases wrote.
func OpenProjects(ctx context.Context, directory string) (*FileStore, error) {
	store, err := NewFileStore(directory)
	if err != nil {
		return nil, err
	}
	if _, err := store.RepairLegacyPermissions(ctx); err != nil {
		return nil, err
	}
	if _, err := store.MigrateLegacyNames(ctx); err != nil {
		return nil, err
	}
	return store, nil
}

// ReadOnlyProjects reads a yard's project records without repairing them.
type ReadOnlyProjects struct{ Files *FileStore }

func OpenProjectsReadOnly(directory string) (ReadOnlyProjects, error) {
	store, err := NewFileStore(directory)
	if err != nil {
		return ReadOnlyProjects{}, err
	}
	return ReadOnlyProjects{Files: store}, nil
}

func (store ReadOnlyProjects) List(ctx context.Context) ([]domain.ProjectRecord, error) {
	return store.Files.ListReadOnly(ctx)
}

func (store ReadOnlyProjects) Get(ctx context.Context, id string) (domain.ProjectRecord, error) {
	return store.Files.GetReadOnly(ctx, id)
}

func (store ReadOnlyProjects) Put(context.Context, domain.ProjectRecord) error {
	return errors.New("read-only project store")
}

func (store ReadOnlyProjects) Delete(context.Context, string) error {
	return errors.New("read-only project store")
}
