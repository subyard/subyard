package settings

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/ports"
)

// LegacyTestYard is the pre-v0.11 test-yard name. Release work never loads it.
const LegacyTestYard = "e2e-yard"

// Target is one yard and its effective configuration.
type Target struct {
	Installed *InstalledEvidence `json:"-"`
	Name      string
	Loaded    config.Loaded
}

// Assessment compares the configuration files of a yard with the desired ones.
type Assessment struct {
	NativeOwner             string
	Target                  Target
	State                   string
	Changed                 bool
	DesiredFingerprint      string
	MaterializedFingerprint string
	Differences             []domain.ConfigurationDifference
	// StoppedInstance is the read behind a "stopped" state; it reaches no fingerprint.
	StoppedInstance *ports.InstanceInfo
	// Files are a running yard's observed config files; Instance is its identity.
	Files    []guestconfig.File `json:",omitempty"`
	Running  bool               `json:"-"`
	Instance string             `json:"-"`
	// Refusal is the plan's refusal of this yard alone: a file it cannot
	// replace. The other yards of the plan are still refreshed.
	Refusal error `json:"-"`
	// equal names the settings whose files in the yard have the desired content.
	equal []string
}

// TargetSelector lists the yards of a plan again.
type TargetSelector func() ([]Target, error)

// Asset is one configuration file of a yard and the setting it comes from.
type Asset struct {
	OwnedFormat     string
	Setting         string
	Name            string
	Source          string
	Destination     string
	Scope           string
	Role            string
	ApprovalSources []string
}

func EffectiveResolution(
	trace config.SettingTrace,
) (config.SettingResolution, bool) {
	for _, resolution := range trace.Resolutions {
		if resolution.Status == "effective" {
			return resolution, true
		}
	}
	return config.SettingResolution{}, false
}

func (service *Service) LocalTargets(loaded config.Loaded, allLocal bool) ([]Target, error) {
	targets, _, err := service.Targets(context.Background(), loaded, allLocal, false)
	return targets, err
}

func (service *Service) ReleaseTargets(ctx context.Context, loaded config.Loaded, allLocal bool) ([]Target, error) {
	targets, _, err := service.Targets(ctx, loaded, allLocal, true)
	return targets, err
}

func (service *Service) Targets(ctx context.Context, loaded config.Loaded, allLocal, release bool) ([]Target, []config.Loaded, error) {
	if !allLocal {
		if release && loaded.Context.YardName == LegacyTestYard {
			return nil, nil, nil
		}
		return []Target{{Name: loaded.Context.YardName, Loaded: loaded}}, nil, nil
	}
	names, err := config.YardNames(
		loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		return nil, nil, err
	}
	if loaded.ProspectiveFiles != nil {
		for _, name := range loaded.ProspectiveFiles.Yards {
			if !domain.SafeName(name) {
				return nil, nil, errors.New("invalid prospective yard name")
			}
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	targets := make([]Target, 0, len(names))
	var findings []error
	var addressOnly []config.Loaded
	for _, name := range names {
		if release && name == LegacyTestYard {
			continue
		}
		targetLoaded, err := service.LoadTarget(ctx, name, loaded)
		if err != nil {
			findings = append(findings, service.Finding(err, name, "configuration", "config status", "inspect", loaded.Context.Paths.ConfigHome))
			if release {
				addresses, err := service.LoadAddresses(name, loaded.Context.Paths.ConfigHome, loaded.ProspectiveFiles, loaded.Context.Paths.ConfigDir)
				if err == nil && addresses.Context.AccessKind != domain.AccessRemote {
					addressOnly = append(addressOnly, addresses)
				}
			}
			continue
		}
		if targetLoaded.Context.AccessKind == domain.AccessRemote {
			continue
		}
		targets = append(targets, Target{Name: name, Loaded: targetLoaded})
	}
	return targets, addressOnly, domain.CollectRefusals(findings...)
}

func (service *Service) RefreshTargets(
	loaded config.Loaded,
	allLocal bool,
) ([]Target, error) {
	if allLocal {
		return service.LocalTargets(loaded, true)
	}
	refreshed, err := service.Load(loaded.Context.YardName, loaded)
	if err != nil {
		return nil, service.Finding(err, loaded.Context.YardName, "configuration", "config status", "inspect", loaded.Context.Paths.ConfigHome)
	}
	return []Target{{Name: loaded.Context.YardName, Loaded: refreshed}}, nil
}

func DesiredMaterialization(target Target, check bool, reader func(config.MaterializedAsset) ([]byte, error)) (config.MaterializationTarget, []Asset, [][]byte, error) {
	desired := config.MaterializationTarget{
		Name: target.Name, AccessKind: target.Loaded.Context.AccessKind, YardKind: target.Loaded.Context.YardKind,
		IncusProject: target.Loaded.Context.IncusProject, YardInstanceName: target.Loaded.Context.YardInstanceName,
		DevUser: target.Loaded.Context.DevUser, DevUID: target.Loaded.Context.DevUID,
	}
	if target.Loaded.Context.AccessKind == domain.AccessRemote {
		return desired, nil, nil, nil
	}
	var assets []Asset
	var preparedAssets []Asset
	var desiredPayloads [][]byte
	var findings []error
	if check {
		var err error
		assets, err = EffectiveAssets(target.Loaded)
		if err != nil {
			return desired, nil, nil, err
		}
		for _, asset := range assets {
			if reader == nil {
				reader = target.Loaded.ProspectiveFiles.ReadAsset
			}
			source := config.MaterializedAsset{Source: asset.Source, ApprovalSources: asset.ApprovalSources}
			payload, sourceErr := source.ReadContent(reader)
			if sourceErr != nil && !os.IsNotExist(sourceErr) {
				findings = append(findings, fmt.Errorf("%s: %w", asset.Name, sourceErr))
				continue
			}
			payload, _, err := config.PrepareMaterializationContent(config.MaterializationConfigAssets, config.MaterializationContent{Present: sourceErr == nil, Payload: payload})
			if err != nil {
				if sourceErr != nil {
					err = sourceErr
				}
				findings = append(findings, fmt.Errorf("%s: %w", asset.Name, err))
				continue
			}
			hostHash := fmt.Sprintf("%x", sha256.Sum256(payload))
			if asset.OwnedFormat != "" {
				hostHash, err = guestconfig.DesiredDigestFor(asset.OwnedFormat, payload)
			}
			if err != nil {
				findings = append(findings, fmt.Errorf("%s: %w", asset.Name, err))
				continue
			}
			desired.Assets = append(desired.Assets, config.DesiredMaterializedArtifact{
				Name: asset.Name, Destination: asset.Destination,
				Scope: asset.Scope, Role: asset.Role, DesiredHash: hostHash, OwnedFormat: asset.OwnedFormat,
			})
			preparedAssets = append(preparedAssets, asset)
			desiredPayloads = append(desiredPayloads, payload)
		}
	}
	return desired, preparedAssets, desiredPayloads, domain.CollectRefusals(findings...)
}

func (service *Service) Assess(
	ctx context.Context,
	target Target,
	check bool,
) (Assessment, error) {
	desired, assets, desiredPayloads, prepareErr := DesiredMaterialization(target, check, target.Loaded.ProspectiveFiles.ReadAsset)
	nativeOwner := ""
	facts := []config.MaterializedArtifactAssessment{}
	var differences []domain.ConfigurationDifference
	var equal []string
	finish := func(state string) (Assessment, error) {
		assessment, err := config.AssessMaterialization(desired, state, check, facts)
		if err != nil {
			return Assessment{}, err
		}
		return Assessment{NativeOwner: nativeOwner, Target: target, State: assessment.State, Changed: assessment.Changed,
			DesiredFingerprint: assessment.DesiredFingerprint, MaterializedFingerprint: assessment.MaterializedFingerprint, Differences: differences, equal: equal}, prepareErr
	}
	if target.Loaded.Context.AccessKind == domain.AccessRemote {
		return finish("remote (settings only; consumers not checked)")
	}
	incus, executor := service.Guests()
	info, err := incus.Instance(ctx, target.Loaded.Context.IncusProject,
		target.Loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return finish("absent")
	}
	if errors.Is(err, os.ErrNotExist) {
		return finish("absent")
	}
	if err != nil {
		return Assessment{}, domain.CollectRefusals(prepareErr, err)
	}
	nativeOwner = info.Config["user.subyard.name"]
	if err := domain.NativeYardTargetOwnership(target.Loaded.Context, yards.LocalID(target.Loaded.Context), info.Config); err != nil {
		return Assessment{NativeOwner: nativeOwner}, domain.CollectRefusals(prepareErr, err)
	}
	// Release work leaves a yard whose last init did not finish to that init,
	// like a stopped yard.
	if !strings.EqualFold(info.Status, "running") || service.NoteUninitialized(target, info) {
		assessment, err := finish("stopped")
		assessment.StoppedInstance = &info
		return assessment, err
	}
	if !check {
		return finish("running")
	}
	failures := []error{prepareErr}
	// One observation of each config file gives its convergence, its consent
	// token and the refusals that config apply, init, sync and status report.
	wanted := make([]guestconfig.Desired, len(assets))
	for index, asset := range assets {
		wanted[index] = guestconfig.Desired{Label: asset.Name, Destination: asset.Destination, Format: asset.OwnedFormat, Payload: desiredPayloads[index]}
	}
	files, err := service.ObserveFiles(ctx, executor, target.Loaded.Context, wanted)
	if err != nil {
		return Assessment{NativeOwner: nativeOwner, State: "running"}, domain.CollectRefusals(prepareErr, err)
	}
	for index, asset := range assets {
		fact, err := files[index].Assess(desired.Assets[index])
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", asset.Name, err))
			continue
		}
		facts = append(facts, fact)
		if fact.Converged && asset.Setting != "" {
			equal = append(equal, asset.Setting)
		}
		if !fact.Converged && asset.Setting != "" {
			known := files[index].Problem != guestconfig.ProblemUnassessed &&
				(fact.Snapshot.GuestOutput == "sha256" || strings.HasPrefix(fact.Snapshot.GuestOutput, "owned-"))
			kind := domain.ConfigurationContentUnknown
			if known {
				kind = domain.ConfigurationMaterializedChanged
			}
			differences = append(differences, domain.ConfigurationDifference{Name: asset.Setting, Kind: kind})
		}
	}
	if err := domain.CollectRefusals(failures...); err != nil {
		return Assessment{NativeOwner: nativeOwner, State: "running", Differences: differences, equal: equal}, err
	}
	assessment, err := finish("running")
	assessment.Files, assessment.Running, assessment.Instance = files, true, info.Config["volatile.uuid"]
	return assessment, err
}

// consent is the guest bytes a confirmed refresh of a running yard may
// replace; a file without a token is the writer's to observe.
func (assessment Assessment) Consent() *ports.ConfigConsent {
	if !assessment.Running {
		return nil
	}
	consent := &ports.ConfigConsent{InstanceUUID: assessment.Instance, Files: []ports.ConfigFileConsent{}}
	for _, file := range assessment.Files {
		if guestconfig.ValidToken(file.Token) {
			consent.Files = append(consent.Files, ports.ConfigFileConsent{Destination: file.Destination, Token: file.Token})
		}
	}
	return consent
}

func SameTargets(
	initial []Assessment,
	refreshed []Target,
) bool {
	if len(initial) != len(refreshed) {
		return false
	}
	names := make(map[string]struct{}, len(initial))
	for _, assessment := range initial {
		if _, duplicate := names[assessment.Target.Name]; duplicate {
			return false
		}
		names[assessment.Target.Name] = struct{}{}
	}
	for _, target := range refreshed {
		if _, exists := names[target.Name]; !exists {
			return false
		}
		delete(names, target.Name)
	}
	return len(names) == 0
}

func EffectiveAssets(loaded config.Loaded) ([]Asset, error) {
	assets, err := config.SelectMaterializationSources(loaded.Environment, loaded.Context.DevUser, config.MaterializationConfigAssets, loaded.Catalog.Integrations()...)
	if err != nil {
		return nil, err
	}
	var result []Asset
	for _, selected := range assets {
		materialized := selected.Asset
		asset := Asset{Name: materialized.Name, Setting: materialized.Setting, Source: materialized.Source, Destination: materialized.Destination, OwnedFormat: materialized.OwnedFormat, ApprovalSources: materialized.ApprovalSources}
		if trace, ok := loaded.Settings[materialized.Setting]; ok {
			if resolution, found := EffectiveResolution(trace); found {
				asset.Scope, asset.Role = resolution.Scope, resolution.Role
			}
		}
		result = append(result, asset)
	}

	sort.Slice(result, func(left, right int) bool { return result[left].Name < result[right].Name })
	return result, nil
}
