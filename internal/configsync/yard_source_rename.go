package configsync

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
)

// YardSourceRename is a yard whose Git settings the source moved from
// yards/Old to yards/New while this owner still registers Old locally.
type YardSourceRename struct{ Old, New string }

// PendingYardSourceRename finds the one source rename the plan applies: it
// removes the synced definition of a yard that keeps its local registration
// and adds the definition of a yard without one. The synced settings move,
// but the yard stays Old, with its instance, until yard -Y Old rename New.
func (plan Plan) PendingYardSourceRename() (YardSourceRename, bool) {
	home := plan.options.ConfigHome
	local := func(name string) bool {
		_, err := os.Lstat(filepath.Join(home, "yards", name, "config.env"))
		return err == nil || !errors.Is(err, os.ErrNotExist)
	}
	var removed, added []string
	for _, change := range plan.Changes {
		name, definition := deletedYardDefinition(change.Path)
		if !definition || filepath.ToSlash(change.Path) != config.GitSettingsRelativePath+"/yards/"+name+"/config.env" {
			continue
		}
		switch {
		case change.Action == "delete" && local(name):
			removed = append(removed, name)
		case change.Action == "add" && !local(name):
			added = append(added, name)
		}
	}
	if len(removed) != 1 || len(added) != 1 {
		return YardSourceRename{}, false
	}
	return YardSourceRename{Old: removed[0], New: added[0]}, true
}
