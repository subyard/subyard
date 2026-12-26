package setup

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// Keep the integration inputs of every init plan, including already-canonical
// selections. Adoption is only one possible settings mutation during init.
type integrationBaseline struct {
	Selection config.IntegrationSelection
	Settings  map[string]config.SettingTrace
	Sources   map[string]IntegrationSource
	Packages  map[string]string
}

type IntegrationSource struct {
	Exists        bool
	Digest        [32]byte
	Device, Inode uint64
	Mode          os.FileMode
}

func CaptureIntegrationBaseline(loaded config.Loaded) (*integrationBaseline, error) {
	baseline := &integrationBaseline{Selection: loaded.Integrations, Settings: map[string]config.SettingTrace{}, Sources: map[string]IntegrationSource{}}
	baseline.Packages = map[string]string{}
	for _, definition := range loaded.Catalog.Integrations() {
		if definition.Retired {
			continue
		}
		binding, err := definition.SourceBinding()
		if err != nil {
			return nil, err
		}
		baseline.Packages[definition.Name] = binding
	}
	for name, trace := range loaded.Settings {
		field, _ := loaded.Catalog.LookupSetting(name)
		if !initIntegrationSetting(name) && !strings.HasPrefix(field.Owner, "integration:") {
			continue
		}
		// A new settings file can add unset trace entries without changing any
		// integration input (for example when bootstrap saves environment profiles).
		// Keep every assigned resolution and its exact source identity.
		resolutions := make([]config.SettingResolution, 0, len(trace.Resolutions))
		for _, resolution := range trace.Resolutions {
			if resolution.Status != "unset" {
				resolutions = append(resolutions, resolution)
			}
		}
		trace.Resolutions = resolutions
		baseline.Settings[name] = trace
		paths := []string{}
		for _, resolution := range trace.Resolutions {
			if filepath.IsAbs(resolution.Path) {
				paths = append(paths, resolution.Path)
			}
		}
		if (trace.Kind == config.SettingFile || trace.Type == config.SettingRegularFilePath) && filepath.IsAbs(trace.EffectiveValue) {
			paths = append(paths, trace.EffectiveValue)
		}
		for _, path := range paths {
			if _, seen := baseline.Sources[path]; seen {
				continue
			}
			source, err := ReadIntegrationSource(path)
			if err != nil {
				return nil, err
			}
			baseline.Sources[path] = source
		}
	}
	return baseline, nil
}

func initIntegrationSetting(name string) bool {
	switch name {
	case "CODING_TOOL_INTEGRATIONS", "ALLOWS_CODING_TOOLS", "YARD_TEMPLATE", "HOST_LINKS":
		return true
	}
	return strings.HasPrefix(name, "AGENT_") || strings.HasPrefix(name, "CCUSAGE_")
}

func ReadIntegrationSource(path string) (IntegrationSource, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return IntegrationSource{}, nil
	}
	if err != nil {
		return IntegrationSource{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return IntegrationSource{}, fmt.Errorf("init integration source must be a bounded regular file: %s", path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return IntegrationSource{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return IntegrationSource{}, fmt.Errorf("cannot identify init integration source: %s", path)
	}
	return IntegrationSource{Exists: true, Digest: sha256.Sum256(content), Device: uint64(stat.Dev), Inode: stat.Ino, Mode: info.Mode()}, nil
}

func (execution *Execution) CheckIntegrationBaseline(service *Service) error {
	if execution.IntegrationBaseline == nil {
		return nil
	}
	options := config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot, OperatorHome: execution.Loaded.Context.Paths.OperatorHome, YardName: execution.Loaded.Context.YardName, Environment: service.BaseEnvironment, ProspectiveFiles: execution.Loaded.ProspectiveFiles}
	if execution.Bootstrap != nil {
		options.YardSettingsFile = execution.Bootstrap.SourcePath
	}
	loaded, err := config.Load(options)
	if err != nil {
		return err
	}
	if execution.ProfileSetup != nil {
		for _, setup := range execution.ProfileSetup.Items {
			if !setup.Definition.Selected(loaded.Context.YardName, loaded.Environment) {
				return fmt.Errorf("%w: profile selection changed", domain.ErrPlanStale)
			}
		}
		for _, name := range []string{"SUBYARD_KEYS_ROOT", "SUBYARD_KEYS_CONSUMER_ROOT", "SUBYARD_KEYS_TOOLS_DIR"} {
			if loaded.Environment[name] != execution.Loaded.Environment[name] {
				return fmt.Errorf("%w: profile credential location changed", domain.ErrPlanStale)
			}
		}
	}
	current, err := CaptureIntegrationBaseline(loaded)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, execution.IntegrationBaseline) {
		return fmt.Errorf("%w: init integration configuration changed after planning", domain.ErrPlanStale)
	}
	return nil
}

// A composed resource bootstrap may publish ENVIRONMENT_PROFILES before init.
// Accept only the exact bytes from that already-authorized CAS, keeping all
// other source and integration-setting observations unchanged.
func (baseline *integrationBaseline) acceptPublishedSource(path string, content []byte) error {
	if baseline == nil {
		return nil
	}
	if _, tracked := baseline.Sources[path]; !tracked {
		return nil
	}
	observed, err := ReadIntegrationSource(path)
	if err != nil {
		return err
	}
	if !observed.Exists || observed.Digest != sha256.Sum256(content) {
		return fmt.Errorf("%w: composed bootstrap settings changed", domain.ErrPlanStale)
	}
	baseline.Sources[path] = observed
	return nil
}
