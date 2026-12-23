// Package yards holds the use cases of yard identity: stable yard IDs, the
// rename of an owner-local yard and its adoption by controllers.
package yards

import (
	"cmp"
	"errors"
	"fmt"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// KeysID is the yard's stable ID for credential assignments, or "" when
// it has none. It reports an identity record that cannot be read or that
// another yard records too, since then the yard may still be assigned by an
// ID it cannot recognize.
func KeysID(yard domain.Context) (string, error) {
	name := cmp.Or(yard.YardName, "default")
	id, err := config.ReadYardID(yard.Paths.ConfigHome, name)
	if err != nil {
		return "", fmt.Errorf("read yard identity: %w", err)
	}
	if id != "" && config.YardIDShared(config.YardIDRecords(yard.Paths.ConfigHome), name, id) {
		return "", errors.New("another yard records the same stable yard ID")
	}
	return id, nil
}

// LocalID is the yard's stable ID for native ownership checks, or "" when
// it has none, it cannot be read or another yard records it too; the check
// then compares names only.
func LocalID(yard domain.Context) string {
	name := cmp.Or(yard.YardName, "default")
	records := config.YardIDRecords(yard.Paths.ConfigHome)
	if id := records[name]; id != "" && !config.YardIDShared(records, name, id) {
		return id
	}
	return ""
}
