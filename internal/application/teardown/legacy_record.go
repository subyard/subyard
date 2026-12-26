package teardown

import (
	"fmt"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// LegacyRecordPath is where releases before the removal of init --continue-legacy
// recorded consent to reconcile an unmarked yard. The record authorizes nothing by itself: it
// proves that this installation initialized the yard, and is then removed.
func LegacyRecordPath(yard domain.Context) string {
	return filepath.Join(yard.Paths.ConfigHome, "ownership", "legacy-continuations", yard.YardName+".json")
}

// RetireLegacyRecord removes the record of a registered or deleted yard, also
// one that cannot be read: it authorizes nothing there.
func RetireLegacyRecord(yard domain.Context) error {
	path := LegacyRecordPath(yard)
	if err := config.RemovePersistentFile(yard.Paths.ConfigHome, path); err != nil {
		return fmt.Errorf("remove the unused legacy continuation record %s: %w", path, err)
	}
	return nil
}
