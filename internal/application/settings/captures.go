package settings

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

type SettingsCapture struct {
	Loaded          config.Loaded
	prepared        ports.PreparedSettingsCapture
	identityChanged bool
}

func (service *Service) PrepareCaptures(ctx context.Context, loaded config.Loaded, prospective *Prospective, requests ...Request) ([]SettingsCapture, error) {
	names := []string{loaded.Context.YardName}
	if requests[0].Scope != config.ScopeYard {
		var err error
		names, err = config.YardNames(loaded.Context.Paths.ConfigHome)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(names, "default") {
			names = append(names, "default")
		}
		slices.Sort(names)
	}
	environment := maps.Clone(service.Environment)
	for name := range environment {
		if _, known := loaded.Catalog.LookupSetting(name); known || loaded.Catalog.IsLegacySetting(name) {
			delete(environment, name)
		}
	}
	environment["SUBYARD_CONFIG_HOME"], environment["SUBYARD_HOME"] = loaded.Context.Paths.ConfigHome, loaded.Context.Paths.DataHome
	var captures []SettingsCapture
	var failures []error
	for _, name := range names {
		options := config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot, OperatorHome: loaded.Context.Paths.OperatorHome, YardName: name, Environment: environment}
		before, err := config.Load(options)
		if err != nil {
			failures = append(failures, fmt.Errorf("yard %s: %w", name, err))
			continue
		}
		options.FileOverrides = map[string]string{prospective.path: prospective.draft}
		after, err := config.Load(options)
		if err != nil {
			failures = append(failures, fmt.Errorf("yard %s: %w", name, err))
			continue
		}
		if before.Context.AccessKind != domain.AccessLocal {
			continue
		}
		var changed []string
		identityChanged := false
		for _, request := range requests {
			setting := request.Name
			if !loaded.Catalog.IntegrationInitSetting(setting) || before.Environment[setting] == after.Environment[setting] {
				continue
			}
			if strings.HasPrefix(setting, "AGENT_") && !slices.ContainsFunc(before.Integrations.Effective, func(id string) bool {
				return strings.HasPrefix(setting, "AGENT_"+id+"_")
			}) {
				continue
			}
			changed = append(changed, setting)
			identityChanged = identityChanged || setting == "DEV_USER" || setting == "DEV_UID"
		}
		if len(changed) == 0 {
			continue
		}
		platform, ok := service.Platform(before).(interface {
			PrepareAppliedIntegrationSettings(context.Context) (ports.PreparedSettingsCapture, error)
		})
		if !ok {
			continue
		}
		incus, _ := service.Guests()
		if ports.LocalInstallationAbsent(incus) {
			continue
		}
		instance, err := incus.Instance(ctx, before.Context.IncusProject, before.Context.YardInstanceName)
		if errors.Is(err, ports.ErrInstanceNotFound) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("yard %s: %w", name, err))
			continue
		}
		if !strings.EqualFold(instance.Status, "running") {
			failures = append(failures, fmt.Errorf("yard %s: applied integration settings cannot be verified while stopped; start the yard before editing %s", name, strings.Join(changed, ", ")))
			continue
		}
		if identityChanged {
			if _, _, err := config.ReadAppliedIdentityHint(before.Context.Paths.ConfigHome, name); err != nil {
				failures = append(failures, fmt.Errorf("yard %s: %w", name, err))
				continue
			}
			if checker, ok := platform.(interface{ CheckAppliedGuestIdentity(context.Context) error }); ok {
				if err := checker.CheckAppliedGuestIdentity(ctx); err != nil {
					failures = append(failures, fmt.Errorf("yard %s: %w", name, err))
					continue
				}
			}
		}
		capture, err := platform.PrepareAppliedIntegrationSettings(ctx)
		if err != nil {
			failures = append(failures, fmt.Errorf("yard %s: %w", name, err))
			continue
		}
		captures = append(captures, SettingsCapture{Loaded: before, prepared: capture, identityChanged: identityChanged})
	}
	return captures, domain.CollectRefusals(failures...)
}

func (service *Service) lockCaptures(ctx context.Context, loaded config.Loaded, yardLocked bool, captures []SettingsCapture) (func(), error) {
	var unlocks []func()
	unlock := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	for _, capture := range captures {
		if yardLocked && capture.Loaded.Context.YardName == loaded.Context.YardName {
			continue
		}
		release, err := service.Hold(ctx, capture.Loaded)
		if err != nil {
			unlock()
			return nil, err
		}
		unlocks = append(unlocks, release)
	}
	return unlock, nil
}
