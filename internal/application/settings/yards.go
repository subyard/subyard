package settings

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

func (service *Service) YardInUse(loaded config.Loaded) configsync.YardUseProbe {
	return func(name string) (string, bool, error) {
		projectRoot := filepath.Join(
			loaded.Context.Paths.ConfigHome, "yards", name, "projects",
		)
		entries, err := os.ReadDir(projectRoot)
		if err == nil && len(entries) != 0 {
			return "project state exists", true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		target, err := service.Load(name, loaded)
		if err != nil {
			return "", false, err
		}
		incus, _ := service.Guests()
		_, err = incus.Instance(
			context.Background(), target.Context.IncusProject, target.Context.YardInstanceName,
		)
		if err == nil {
			return "managed Incus yard exists", true, nil
		}
		if errors.Is(err, ports.ErrInstanceNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
}

// LocalYards loads the local yards; complete is false when others may
// exist.
func (service *Service) LocalYards(loaded config.Loaded) (result map[string]config.Loaded, complete bool) {
	names, err := config.YardNames(
		loaded.Context.Paths.ConfigHome,
	)
	complete, result = err == nil, map[string]config.Loaded{}
	for _, name := range names {
		target, err := service.Load(name, loaded)
		if err != nil {
			complete = false
		} else if target.Context.AccessKind != domain.AccessRemote {
			result[name] = target
		}
	}
	return result, complete
}
