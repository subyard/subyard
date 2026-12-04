package configsync

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/config"
)

// keepRegistrationAction writes an empty local registration for a yard the
// source renamed while its state still exists.
const keepRegistrationAction = "keep-registration"

// localAction reports a change that writes a local file, not the Git cache.
func localAction(action string) bool {
	return action == "localize-ssh-port" || action == keepRegistrationAction
}

// YardSourceRename is a yard whose Git settings the source moved from
// yards/Old to yards/New while this owner still keeps Old.
type YardSourceRename struct{ Old, New string }

func yardDefinitionPath(name string) string {
	return gitSettingsPath(filepath.ToSlash(filepath.Join("yards", name, "config.env")))
}

func localYardRegistered(configHome, name string) bool {
	_, err := os.Lstat(filepath.Join(configHome, "yards", name, "config.env"))
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

// sourceRenamedYard returns the old name when the source removes exactly
// one synced yard definition and adds exactly one for a yard without a local
// registration.
func sourceRenamedYard(configHome string, source sourceSnapshot, previous map[string]ManagedFile) string {
	removed, added := yardDefinitionChanges(source, previous)
	if len(removed) != 1 || len(added) != 1 || localYardRegistered(configHome, added[0]) {
		return ""
	}
	return removed[0]
}

func yardDefinitionChanges(source sourceSnapshot, previous map[string]ManagedFile) (removed, added []string) {
	for path := range previous {
		if name, ok := deletedYardDefinition(path); ok && path == yardDefinitionPath(name) {
			if _, kept := source.files[path]; !kept {
				removed = append(removed, name)
			}
		}
	}
	for path := range source.files {
		if name, ok := deletedYardDefinition(path); ok && path == yardDefinitionPath(name) {
			if _, known := previous[path]; !known {
				added = append(added, name)
			}
		}
	}
	slices.Sort(removed)
	slices.Sort(added)
	return removed, added
}

func keepRegistrationChange(configHome, name string) (Change, error) {
	path := filepath.ToSlash(filepath.Join("yards", name, "config.env"))
	_, exists, err := inspectLiveFile(configHome, filepath.Join(configHome, filepath.FromSlash(path)), true)
	if err != nil {
		return Change{}, err
	}
	if exists {
		return Change{}, errors.New("yards/" + name + "/config.env appeared while planning")
	}
	return Change{Path: path, Action: keepRegistrationAction, AfterDigest: digestBytes(nil), Mode: 0o600,
		Applications: []config.SettingApplication{config.SettingNextCommand},
		Detail:       "keep the yard registered under its old name until yard rename adopts the renamed source settings"}, nil
}

// PendingYardSourceRename finds the one source rename the plan applies: it
// removes the synced definition of a yard that keeps a local registration,
// or gets one because its state exists, and adds the definition of a yard
// without one. The synced settings move, but the yard stays Old, with its
// instance, until yard -Y Old rename New.
func (plan Plan) PendingYardSourceRename() (YardSourceRename, bool) {
	home := plan.options.ConfigHome
	var removed, added []string
	for _, change := range plan.Changes {
		name, definition := deletedYardDefinition(change.Path)
		if !definition || change.Path != yardDefinitionPath(name) {
			continue
		}
		kept := slices.ContainsFunc(plan.Changes, func(other Change) bool {
			return other.Action == keepRegistrationAction && other.Path == filepath.ToSlash(filepath.Join("yards", name, "config.env"))
		})
		switch {
		case change.Action == "delete" && (kept || localYardRegistered(home, name)):
			removed = append(removed, name)
		case change.Action == "add" && !localYardRegistered(home, name):
			added = append(added, name)
		}
	}
	if len(removed) != 1 || len(added) != 1 {
		return YardSourceRename{}, false
	}
	return YardSourceRename{Old: removed[0], New: added[0]}, true
}

// pendingSourceRenamePair names the candidate's one yard without Git settings
// whose synced directory remains, which the source renamed, and its one
// Git-only new name.
func pendingSourceRenamePair(configHome string, localYards, gitYards map[string]string) [2]string {
	var old, renamed []string
	for name, local := range localYards {
		if name == "default" || local == "" || gitYards[name] != "" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(configHome, config.GitSettingsRelativePath, "yards", name)); err == nil {
			old = append(old, name)
		}
	}
	for name, git := range gitYards {
		if name != "default" && git != "" && localYards[name] == "" {
			renamed = append(renamed, name)
		}
	}
	if len(old) != 1 || len(renamed) != 1 {
		return [2]string{}
	}
	return [2]string{old[0], renamed[0]}
}
