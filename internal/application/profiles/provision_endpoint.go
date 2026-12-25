package profiles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
)

// ProvisionEndpoint saves the owner address of a public resource in the yard's
// settings; nil without one to save.
type ProvisionEndpoint struct {
	Initial       config.Loaded
	Path          string
	Before        config.PersistentFileSnapshot
	Content       []byte
	Values        map[string]string
	contracts     []resource.ProxyContract
	ReadAddresses func() ([]resource.OwnerIPv4, error)
	Draft         *SettingsDraft
}

// SettingsDraft is the settings file of a yard that is not registered yet.
type SettingsDraft struct {
	SourcePath string
	Content    []byte
}

func selectProvisionEndpoint(addresses []resource.OwnerIPv4, address, iface string) (resource.OwnerIPv4, bool) {
	var candidates []resource.OwnerIPv4
	for _, candidate := range addresses {
		if (address != "" && candidate.Address.String() != address) || (iface != "" && candidate.Interface != iface) {
			continue
		}
		if address == "" && !resource.PublicEndpointIPv4(candidate.Address) {
			continue
		}
		if resource.ExplicitOwnerIPv4(candidate.Address) && !slices.Contains(candidates, candidate) {
			candidates = append(candidates, candidate)
		}
	}
	if len(candidates) != 1 {
		return resource.OwnerIPv4{}, false
	}
	return candidates[0], true
}

// PrepareProvisionEndpoint plans the endpoint settings that profiles still need.
// The notes name choices left to the operator.
func (service *Service) PrepareProvisionEndpoint(loaded config.Loaded, profiles []string, readAddresses func() ([]resource.OwnerIPv4, error), draft *SettingsDraft) (*ProvisionEndpoint, []string, error) {
	if loaded.Context.AccessKind != domain.AccessLocal || loaded.Context.YardKind != domain.YardVM || loaded.Context.YardName == "" || loaded.Context.YardName == "default" {
		return nil, nil, nil
	}
	plan := &ProvisionEndpoint{Draft: draft, Initial: loaded, Values: map[string]string{}, ReadAddresses: readAddresses}
	var addresses []resource.OwnerIPv4
	var notes []string
	observed := false
	for _, contract := range service.Registry.ProxyContracts(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])) {
		if !contract.IsOwnerIPv4Ingress() || !slices.Contains(profiles, contract.Profile) {
			continue
		}
		address, iface := loaded.Environment[contract.AdvertiseHostSetting], loaded.Environment[contract.OwnerInterfaceSetting]
		if address != "" && iface != "" {
			continue
		}
		if !observed {
			var err error
			addresses, err = readAddresses()
			if err != nil {
				return nil, nil, fmt.Errorf("inspect owner IPv4 addresses: %w", err)
			}
			observed = true
		}
		candidate, ok := selectProvisionEndpoint(addresses, address, iface)
		if !ok {
			notes = append(notes, fmt.Sprintf("%s endpoint needs an explicit choice: set %s and %s in yard settings before enabling it (no unique public owner IPv4/interface)", contract.Resource, contract.AdvertiseHostSetting, contract.OwnerInterfaceSetting))
			continue
		}
		if address == "" {
			plan.Values[contract.AdvertiseHostSetting] = candidate.Address.String()
		}
		if iface == "" {
			plan.Values[contract.OwnerInterfaceSetting] = candidate.Interface
		}
		plan.contracts = append(plan.contracts, contract)
	}
	if len(plan.Values) == 0 {
		return nil, notes, nil
	}
	var err error
	plan.Path, err = config.LocalYardSettingsFile(filepath.Join(loaded.Context.Paths.ConfigHome, "yards"), loaded.Context.YardName)
	if err != nil {
		return nil, nil, err
	}
	plan.Before, err = config.ReadOptionalFileSnapshot(loaded.Context.Paths.ConfigHome, plan.Path)
	if err != nil {
		return nil, nil, err
	}
	plan.Content = plan.Before.Content
	if draft != nil {
		plan.Content = draft.Content
	}
	for _, name := range slices.Sorted(maps.Keys(plan.Values)) {
		value := plan.Values[name]
		if err := loaded.Catalog.ValidateSetting(config.ScopeYard, name, value, false); err != nil {
			return nil, nil, err
		}
		plan.Content, err = service.Catalog.EditPersistentAssignmentContent(plan.Path, plan.Content, name, &value)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := plan.checkSource(); err != nil {
		return nil, nil, err
	}
	return plan, notes, nil
}

func (plan *ProvisionEndpoint) checkSource() error {
	return config.CheckLocalSettingsWritable(plan.Initial.Context.Paths.ConfigHome)
}

// Check refuses an endpoint whose settings, address or instance changed.
func (plan *ProvisionEndpoint) Check(ctx context.Context, service *Service) error {
	return plan.CheckWithInstance(ctx, service, true)
}

// CheckWithInstance is Check, for a yard without its instance yet if inspectInstance is false.
func (plan *ProvisionEndpoint) CheckWithInstance(ctx context.Context, service *Service, inspectInstance bool) error {
	if plan == nil {
		return nil
	}
	if err := plan.checkSource(); err != nil {
		return err
	}
	options := config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot, OperatorHome: plan.Initial.Context.Paths.OperatorHome, YardName: plan.Initial.Context.YardName, Environment: service.BaseEnvironment}
	if plan.Draft != nil {
		options.YardSettingsFile = plan.Draft.SourcePath
	}
	fresh, err := config.Load(options)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(fresh.Context, plan.Initial.Context) {
		return domain.ErrPlanStale
	}
	for name, trace := range plan.Initial.Settings {
		if fresh.Settings[name].EffectiveValue != trace.EffectiveValue {
			return domain.ErrPlanStale
		}
	}
	current, err := config.ReadOptionalFileSnapshot(plan.Initial.Context.Paths.ConfigHome, plan.Path)
	if err != nil {
		return err
	}
	if current.Exists != plan.Before.Exists || !bytes.Equal(current.Content, plan.Before.Content) {
		return domain.ErrPlanStale
	}
	addresses, err := plan.ReadAddresses()
	if err != nil {
		return err
	}
	var instance ports.InstanceInfo
	if inspectInstance && plan.Draft == nil {
		instance, err = service.Incus.Instance(ctx, fresh.Context.IncusProject, fresh.Context.YardInstanceName)
		if err != nil && !errors.Is(err, ports.ErrInstanceNotFound) {
			return err
		}
	}
	for _, contract := range plan.contracts {
		candidate, ok := selectProvisionEndpoint(addresses, fresh.Environment[contract.AdvertiseHostSetting], fresh.Environment[contract.OwnerInterfaceSetting])
		if !ok || (plan.Values[contract.AdvertiseHostSetting] != "" && plan.Values[contract.AdvertiseHostSetting] != candidate.Address.String()) || (plan.Values[contract.OwnerInterfaceSetting] != "" && plan.Values[contract.OwnerInterfaceSetting] != candidate.Interface) {
			return domain.ErrPlanStale
		}
		if instance.Config[contract.OwnershipKey()] != "" || instance.LocalConfig[contract.OwnershipKey()] != "" || instance.Devices[contract.Device] != nil || instance.LocalDevices[contract.Device] != nil {
			return fmt.Errorf("stop resource %s before configuring its owner endpoint", contract.Resource)
		}
	}
	return nil
}

// Consequences are the settings the plan saves.
func (plan *ProvisionEndpoint) Consequences() []string {
	if plan == nil {
		return nil
	}
	var result []string
	for _, name := range slices.Sorted(maps.Keys(plan.Values)) {
		result = append(result, fmt.Sprintf("save %s=%s in yard settings (service enablement unchanged)", name, plan.Values[name]))
	}
	return result
}

// Apply saves the settings.
func (plan *ProvisionEndpoint) Apply(ctx context.Context, service *Service) error {
	if plan == nil {
		return nil
	}
	unlock, err := service.Hold(ctx, plan.Initial)
	if err != nil {
		return err
	}
	defer unlock()
	if err := plan.Check(ctx, service); err != nil {
		return err
	}
	if !plan.Before.Exists {
		return config.CreatePersistentFile(plan.Initial.Context.Paths.ConfigHome, plan.Path, plan.Content)
	}
	return config.CompareAndSwapPersistentFile(plan.Initial.Context.Paths.ConfigHome, plan.Path, plan.Before, plan.Content)
}
