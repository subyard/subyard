package cli

import (
	"fmt"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// Releases before the removal of init --continue-legacy recorded consent to
// reconcile an unmarked yard here. The record authorizes nothing by itself: it
// proves that this installation initialized the yard, and is then removed.
func legacyRecordPath(yard domain.Context) string {
	return filepath.Join(yard.Paths.ConfigHome, "ownership", "legacy-continuations", yard.YardName+".json")
}

// retireLegacyRecord removes the record of a registered or deleted yard, also
// one that cannot be read: it authorizes nothing there.
func retireLegacyRecord(yard domain.Context) error {
	path := legacyRecordPath(yard)
	if err := config.RemovePersistentFile(yard.Paths.ConfigHome, path); err != nil {
		return fmt.Errorf("remove the unused legacy continuation record %s: %w", path, err)
	}
	return nil
}
