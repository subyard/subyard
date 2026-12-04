package configsync

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// keepRegistrationAction writes a local file that keeps a yard the source
// renamed registered under its old name: an empty registration for a yard
// with state but no local one, and the record naming its pending new name.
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

// sourceRenamePair is the rename this sync applies: the source removes
// exactly one yard definition and adds exactly one, for a yard without a local
// registration.
func sourceRenamePair(configHome string, source sourceSnapshot, previous Manifest) (YardSourceRename, bool) {
	known := map[string]bool{}
	var removed, added []string
	for _, file := range previous.Files {
		known[file.Path] = true
		if name, ok := deletedYardDefinition(file.Path); ok && file.Path == yardDefinitionPath(name) {
			if _, kept := source.files[file.Path]; !kept {
				removed = append(removed, name)
			}
		}
	}
	for path := range source.files {
		if name, ok := deletedYardDefinition(path); ok && path == yardDefinitionPath(name) && !known[path] {
			added = append(added, name)
		}
	}
	if len(removed) != 1 || len(added) != 1 || localYardRegistered(configHome, added[0]) {
		return YardSourceRename{}, false
	}
	return YardSourceRename{Old: removed[0], New: added[0]}, true
}

// PendingYardSourceRenames lists the yards config sync kept under their old
// name after the source renamed their settings, while the old name is still
// registered here and the new one only in the synced source.
func PendingYardSourceRenames(configHome string) ([]YardSourceRename, error) {
	directory := filepath.Dir(config.PendingYardSourceRenamePath(configHome, "x"))
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result []YardSourceRename
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			return nil, err
		}
		rename := YardSourceRename{Old: entry.Name(), New: strings.TrimSpace(string(content))}
		if !domain.SafeName(rename.Old) || !domain.SafeName(rename.New) || !localYardRegistered(configHome, rename.Old) ||
			localYardRegistered(configHome, rename.New) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(configHome, filepath.FromSlash(yardDefinitionPath(rename.New)))); err != nil {
			continue
		}
		result = append(result, rename)
	}
	slices.SortFunc(result, func(a, b YardSourceRename) int { return strings.Compare(a.Old, b.Old) })
	return result, nil
}

// keepChange plans one local file of a pending source rename.
func keepChange(configHome, relative string, content []byte, detail string) (Change, candidateFile, error) {
	_, exists, err := inspectLiveFile(configHome, filepath.Join(configHome, filepath.FromSlash(relative)), true)
	if err != nil {
		return Change{}, candidateFile{}, err
	}
	if exists {
		return Change{}, candidateFile{}, errors.New(relative + " already exists")
	}
	digest := digestBytes(content)
	return Change{Path: relative, Action: keepRegistrationAction, AfterDigest: digest, Mode: 0o600,
			Applications: []config.SettingApplication{config.SettingNextCommand}, Detail: detail},
		candidateFile{Content: content, Digest: digest, Mode: 0o600}, nil
}
