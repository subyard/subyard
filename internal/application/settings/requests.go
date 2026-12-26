package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/config"
)

type Request struct {
	Action        string
	Name          string
	Value         string
	InputPath     string
	Scope         config.SettingScope
	AssumeYes     bool
	Git           bool
	Pull          bool // receive the commits of a checkout that is only behind first
	Storage       string
	SourceBinding string
	SourceGuard   func() error
}

func Assignments(requests []Request) []config.PersistentAssignment {
	assignments := make([]config.PersistentAssignment, 0, len(requests))
	for _, request := range requests {
		assignments = append(assignments, config.PersistentAssignment{Name: request.Name, Value: request.Value, Unset: request.Action == "unset"})
	}
	return assignments
}

// GitAuthoringMessage names the selected settings without their values.
func GitAuthoringMessage(requests []Request) string {
	names := make([]string, 0, len(requests))
	for index, request := range requests {
		name := request.Name
		if index == 0 || request.Action != requests[index-1].Action {
			name = request.Action + " " + name
		}
		names = append(names, name)
	}
	return fmt.Sprintf("%s in %s settings", strings.Join(names, ", "), requests[0].Scope)
}

func (service *Service) FilePath(
	loaded config.Loaded,
	request Request,
) (string, error) {
	var relative string
	for _, mapping := range config.SyncableFileMappings(loaded) {
		if mapping.Name == request.Name {
			relative = filepath.FromSlash(mapping.Relative)
			break
		}
	}
	if relative == "" {
		return "", fmt.Errorf(
			"file setting %s has no shipped persistent mapping", request.Name,
		)
	}
	root := loaded.Context.Paths.ConfigHome
	switch request.Scope {
	case config.ScopeShared:
		root = filepath.Join(root, "overrides", "shared")
	case config.ScopeHost:
		root = filepath.Join(root, "overrides", "host")
	case config.ScopeYard:
		name := loaded.Context.YardName
		if name == "" {
			name = "default"
		}
		root = filepath.Join(root, "yards", name, "overrides")
	}
	return filepath.Join(root, "agents", relative), nil
}

func ReadTarget(path string) (config.PersistentFileSnapshot, error) {
	content, err := ReadInput(path)
	if errors.Is(err, os.ErrNotExist) {
		return config.PersistentFileSnapshot{}, nil
	}
	if err != nil {
		return config.PersistentFileSnapshot{}, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return config.PersistentFileSnapshot{}, err
	}
	identity := config.PersistentFileIdentity{}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		identity = config.PersistentFileIdentity{Device: uint64(stat.Dev), Inode: stat.Ino, Mode: stat.Mode, UID: stat.Uid, GID: stat.Gid, Links: uint64(stat.Nlink)}
	}
	return config.PersistentFileSnapshot{Exists: true, Content: content, Identity: identity}, nil
}

func ReadInput(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		info.Size() > 8<<20 {
		return nil, errors.New("input must be a bounded regular non-symlink file")
	}
	return os.ReadFile(path)
}
