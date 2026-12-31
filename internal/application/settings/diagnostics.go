package settings

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

func (service *Service) TargetState(ctx context.Context, target Target) (string, error) {
	if target.Loaded.Context.AccessKind == domain.AccessRemote {
		return "remote", nil
	}
	incus, _ := service.Guests()
	instance, err := incus.Instance(ctx, target.Loaded.Context.IncusProject, target.Loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) || errors.Is(err, os.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(instance.Status, "running") {
		return "stopped", nil
	}
	return "running", nil
}

// InstalledEvidence accompanies the release projection without
// turning desired fallback values into evidence of installed state.
type InstalledEvidence struct {
	Applied ports.AppliedIntegrationConfiguration
	Known   map[string]bool
}

// shows reports whether the installed value of a setting was read. The installed
// projection fills some unrecorded values from the desired ones, which is no
// evidence; content needs its digest.
func (evidence *InstalledEvidence) shows(desired config.Loaded, name string, baseline bool) bool {
	_, wanted := desired.Environment[name]
	definition, _ := desired.Catalog.LookupSetting(name)
	if definition.Sensitive || wanted && desired.Catalog.IntegrationDiagnosticFile(name) {
		return false
	}
	_, recorded := evidence.Applied.Settings[name]
	return evidence.Known[name] || recorded || baseline && !wanted && desired.Catalog.AppliedIntegrationInitSetting(name)
}

// TrackedSettings names, in stable order, the settings that the comparison of
// desired and installed configuration can cover.
func TrackedSettings(loaded config.Loaded) []string {
	names := slices.Concat(config.SettingNames(loaded.Settings), slices.Collect(maps.Keys(loaded.Environment)))
	for _, definition := range loaded.Catalog.SettingCatalog() {
		names = append(names, definition.Name)
	}
	slices.Sort(names)
	return slices.DeleteFunc(slices.Compact(names), func(name string) bool {
		definition, ok := loaded.Catalog.LookupSetting(name)
		file := definition.Kind == config.SettingFile && definition.Application == config.SettingConfigApply
		return name != "INTEGRATION_HOST_LINKS" && (!ok || !file && !loaded.Catalog.IntegrationDiagnosticSetting(name) &&
			name != "ENVIRONMENT_PROFILES" && name != "WEB_PREVIEW_HOST_PORT" && name != "SESSION_MEMORY_PERCENT" && name != "SESSION_SWAP_PERCENT")
	})
}

// InspectTarget assesses the materialized files of one yard. A failed
// assessment still tells the yard's state, unless err names a foreign instance
// or the state cannot be read either, as stateErr says.
func (service *Service) InspectTarget(ctx context.Context, target Target, checkDrift bool) (assessment Assessment, stateErr, err error) {
	assessment, err = service.Assess(ctx, target, checkDrift)
	var foreign *domain.NativeTargetRefusal
	if err != nil && !errors.As(err, &foreign) {
		assessment.State, stateErr = service.TargetState(ctx, target)
	}
	return assessment, stateErr, err
}

// Diagnose is the one comparison of a yard's desired and installed
// settings: config status prints it and settings.applied returns it.
func (service *Service) Diagnose(ctx context.Context, target Target, assessment Assessment) (domain.YardConfigurationDiagnostic, error) {
	diagnostic, err := service.installedDiagnostic(ctx, target, assessment.State)
	for _, difference := range assessment.Differences {
		if !slices.ContainsFunc(diagnostic.Differences, func(existing domain.ConfigurationDifference) bool { return existing.Name == difference.Name }) {
			diagnostic.Differences = append(diagnostic.Differences, difference)
		}
	}
	diagnostic.Equal = append(diagnostic.Equal, assessment.equal...)
	return diagnostic, err
}

func contentDiagnostics(target Target, applied ports.AppliedIntegrationConfiguration) domain.YardConfigurationDiagnostic {
	result := domain.YardConfigurationDiagnostic{Yard: target.Name}
	// Reuse the materializer's consumer selection for instruction files; package
	// settings are owned by their selected integration's catalog namespace.
	sources, _ := config.SelectMaterializationSources(target.Loaded.Environment, target.Loaded.Context.DevUser, config.MaterializationRuntime, target.Loaded.Catalog.Integrations()...)
	active := map[string]bool{}
	for _, source := range sources {
		active[source.Asset.Setting] = true
	}
	consumer := func(name string) bool {
		if active[name] {
			return true
		}
		if !target.Loaded.Integrations.AllowsCodingTools {
			return false
		}
		if strings.HasPrefix(name, "CCUSAGE_") {
			return true
		}
		definition, _ := target.Loaded.Catalog.LookupSetting(name)
		for _, selected := range target.Loaded.Integrations.Effective {
			if strings.HasPrefix(name, "AGENT_"+selected+"_") || definition.Owner == "integration:"+selected {
				return true
			}
		}
		return false
	}
	if applied.Diagnostics == nil {
		for name := range target.Loaded.Environment {
			definition, _ := target.Loaded.Catalog.LookupSetting(name)
			if consumer(name) && target.Loaded.Environment[name] != "" && (definition.Sensitive || target.Loaded.Catalog.IntegrationDiagnosticFile(name)) {
				result.Unavailable = "some installed content unknown (no diagnostic baseline)"
				break
			}
		}

	} else {
		key, err := hex.DecodeString(applied.Diagnostics.Key)
		if err == nil && target.Loaded.Catalog.ValidIntegrationDiagnosticEvidence(applied.Diagnostics.Key, applied.Diagnostics.Digests) {
			now := target.Loaded.Catalog.IntegrationDiagnosticDigests(target.Loaded.Environment, key, target.Loaded.ProspectiveFiles.ReadAsset)
			names := map[string]bool{}
			for name := range applied.Diagnostics.Digests {
				names[name] = true
			}
			for name := range target.Loaded.Environment {
				if target.Loaded.Catalog.IntegrationDiagnosticSetting(name) {
					names[name] = true
				}
			}
			for name := range names {
				definition, ok := target.Loaded.Catalog.LookupSetting(name)
				file := target.Loaded.Catalog.IntegrationDiagnosticFile(name)
				if !consumer(name) || !ok || (!definition.Sensitive && !file) {
					continue
				}
				before, beforeOK := applied.Diagnostics.Digests[name]
				after, afterOK := now[name]
				oldValue, oldSet := applied.Settings[name]
				newValue, newSet := target.Loaded.Environment[name]
				if !definition.Sensitive && (oldSet != newSet || oldValue != newValue) {
					continue
				}
				if beforeOK && afterOK && before == after {
					result.Equal = append(result.Equal, name)
					continue
				}
				row := domain.ConfigurationDifference{Name: name, Installed: oldValue, Desired: newValue, InstalledSet: oldSet, DesiredSet: newSet}
				result.Differences = append(result.Differences, contentDifference(row, definition, file, before, after))
			}
		}
		if key, err := hex.DecodeString(applied.Diagnostics.Key); err == nil {
			assets, err := EffectiveAssets(target.Loaded)
			if err == nil {
				for _, asset := range assets {
					installed, known := applied.Diagnostics.Files[asset.Setting]
					if !known {
						continue
					}
					if installed.Path != asset.Source {
						result.Differences = append(result.Differences, domain.ConfigurationDifference{Name: asset.Setting, Installed: installed.Path, Desired: asset.Source, InstalledSet: true, DesiredSet: true})
						continue
					}
					payload, err := target.Loaded.ProspectiveFiles.ReadAsset(config.MaterializedAsset{Source: asset.Source})
					definition, ok := target.Loaded.Catalog.LookupSetting(asset.Setting)
					if err != nil || !ok {
						result.Differences = append(result.Differences, domain.ConfigurationDifference{Name: asset.Setting, Kind: domain.ConfigurationContentUnknown})
					} else if config.ConfigurationInputDigest(asset.Setting, definition.Kind, key, payload) != installed.Digest {
						result.Differences = append(result.Differences, domain.ConfigurationDifference{Name: asset.Setting, Installed: installed.Path, Desired: asset.Source, InstalledSet: true, DesiredSet: true, Kind: domain.ConfigurationContentChanged})
					}
				}
			}
		}
	}
	return result
}

// Keep raw sensitive values outside the diagnostic row and operation-plan digest.
func contentDifference(row domain.ConfigurationDifference, definition config.SettingDefinition, file bool, before, after string) domain.ConfigurationDifference {
	row.Kind = domain.ConfigurationContentChanged
	if definition.Sensitive {
		row.Kind = domain.ConfigurationSensitive
		row.Installed, row.Desired = "", ""
	}
	if (!definition.Sensitive || file) && (before == "" || after == "" && row.DesiredSet) {
		row.Kind = domain.ConfigurationContentUnknown
	}
	return row
}

// installedDiagnostic distinguishes unavailable inspection from an empty
// applied settings snapshot. It never substitutes desired values for a baseline.
func (service *Service) installedDiagnostic(ctx context.Context, target Target, state string) (domain.YardConfigurationDiagnostic, error) {
	result := domain.YardConfigurationDiagnostic{Yard: target.Name}
	if state == "stopped" {
		result.Unavailable = "stopped; not inspected"
		return result, nil
	}
	if state == "absent" || strings.HasPrefix(state, "remote") {
		result.Unavailable = "installed configuration unknown (not inspected)"
		return result, nil
	}
	installed, baseline, err := service.Installed(ctx, target)
	if err != nil {
		return result, err
	}
	return service.CompareInstalled(target, installed, baseline)
}

// Both status and pending-init use the same normalized, consumer-filtered rows.
// The release projection itself keeps its existing fallback and repair semantics.
func (service *Service) CompareInstalled(target, installed Target, baseline bool) (domain.YardConfigurationDiagnostic, error) {
	result := domain.YardConfigurationDiagnostic{Yard: target.Name}
	evidence := installed.Installed
	if evidence == nil {
		evidence = &InstalledEvidence{}
	}
	if !baseline {
		result.Unavailable = "installed integration settings unknown (no applied baseline)"
	}
	differing := service.PendingInit(target.Loaded, installed.Loaded)
	settings := slices.Clone(differing)
	settings = slices.DeleteFunc(settings, func(row domain.ConfigurationDifference) bool {
		return !evidence.Known[row.Name] && !(baseline && (target.Loaded.Catalog.IntegrationInitSetting(row.Name) || row.Name == "INTEGRATION_HOST_LINKS"))
	})
	settings, err := service.PendingEffective(target.Loaded, installed.Loaded, settings)
	result.Differences = settings
	content := contentDiagnostics(target, evidence.Applied)
	if result.Unavailable == "" {
		result.Unavailable = content.Unavailable
	}
	result.Differences = append(result.Differences, content.Differences...)
	result.Equal = content.Equal
	for _, name := range TrackedSettings(target.Loaded) {
		// A difference dropped above has no installed evidence or no consumer.
		if evidence.shows(target.Loaded, name, baseline) &&
			!slices.ContainsFunc(differing, func(row domain.ConfigurationDifference) bool { return row.Name == name }) {
			result.Equal = append(result.Equal, name)
		}
	}
	slices.SortFunc(result.Differences, func(a, b domain.ConfigurationDifference) int { return strings.Compare(a.Name, b.Name) })
	return result, err
}
