package config

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
)

const savedResourceEndpointDetail = "saved endpoint allocation for "

// applySavedResourceEndpoints fills unset endpoint settings from saved state. It
// returns the refusals and which listener settings stay unchecked because their
// saved endpoint could not be read; every other endpoint is still applied.
func applySavedResourceEndpoints(
	root string,
	options LoadOptions,
	ctx domain.Context,
	values environment,
	tracker *settingTracker,
) (unchecked func(string) bool, err error) {
	unchecked = func(string) bool { return false }
	if ctx.AccessKind != domain.AccessLocal || options.SyncSource || options.LayerPaths != nil {
		return unchecked, nil
	}
	selected := make(map[string]struct{})
	for _, profile := range strings.Fields(values["ENVIRONMENT_PROFILES"]) {
		selected[profile] = struct{}{}
	}
	if len(selected) == 0 {
		return unchecked, nil
	}
	loadResources := options.Resources
	if loadResources == nil {
		loadResources = resource.Load
	}
	registry, err := loadResources(root)
	if err != nil {
		// Without metadata any unset profile listener may be an unread endpoint;
		// an explicit port is the value collisions must check.
		unset := map[string]bool{}
		for _, definition := range tracker.catalog.SettingCatalog() {
			if definition.HostListener && strings.HasPrefix(definition.Owner, "profile:") && values[definition.Name] == "" {
				unset[definition.Name] = true
			}
		}
		return func(name string) bool { return unset[name] }, fmt.Errorf("load resource endpoint metadata: %w", err)
	}
	var refusals []error
	unread := map[string]bool{}

	for _, definition := range registry.Definitions() {
		if definition.Endpoint == nil || definition.Proxy == nil {
			continue
		}
		if _, ok := selected[definition.Profile]; !ok {
			continue
		}
		identity := definition.Profile + "." + definition.Name
		layer := tracker.addLayer(
			"derived", "derived",
			fmt.Sprintf("resource %s default %s:%d", identity,
				definition.Endpoint.HostMode, definition.Endpoint.PreferredPort),
			true, settingScalar,
			definition.Proxy.AdvertiseHostSetting, definition.Proxy.HostPortSetting,
		)
		hostSetting, portSetting := definition.Proxy.AdvertiseHostSetting, definition.Proxy.HostPortSetting
		needsHost := tracker.inputsAvailable(hostSetting) && values[hostSetting] == ""
		needsPort := tracker.inputsAvailable(portSetting) && values[portSetting] == ""
		if !needsHost && !needsPort {
			continue
		}
		source := "resource-endpoints/state.json in SUBYARD_HOME"
		host, port, exists, err := resourceendpoint.ReadSaved(
			filepath.Join(ctx.Paths.DataHome, "resource-endpoints"),
			ctx.YardName, func() (string, error) {
				id, err := savedEndpointYardID(ctx)
				if err != nil {
					source = "yards/" + cmp.Or(ctx.YardName, "default") + "/identity.json"
				}
				return id, err
			}, identity,
		)
		if err != nil {
			refusals = append(refusals, savedEndpointError{identity, source, err})
			// Only a port the saved endpoint would provide stays unchecked.
			unread[portSetting] = needsPort
			continue
		}
		if !exists {
			continue
		}
		detail := savedResourceEndpointDetail + identity
		if needsHost {
			values[hostSetting] = host
			tracker.record(layer, hostSetting, host, "", 0, detail)
		}
		if needsPort {
			portValue := strconv.Itoa(port)
			values[portSetting] = portValue
			tracker.record(layer, portSetting, portValue, "", 0, detail)
		}
	}
	return func(name string) bool { return unread[name] }, domain.CollectRefusals(refusals...)
}

// ResourceEndpointOverrides returns only operator-provided endpoint values.
// Values derived from resource endpoint state are intentionally omitted so an
// allocator can distinguish persisted choices from explicit settings.
func ResourceEndpointOverrides(
	loaded Loaded,
	definition resource.Definition,
) (host string, port string) {
	if definition.Proxy == nil {
		return "", ""
	}
	return explicitResourceEndpointValue(loaded, definition.Proxy.AdvertiseHostSetting),
		explicitResourceEndpointValue(loaded, definition.Proxy.HostPortSetting)
}

func explicitResourceEndpointValue(loaded Loaded, name string) string {
	value := loaded.Environment[name]
	if value == "" {
		return ""
	}
	trace, ok := loaded.Settings[name]
	if !ok {
		return value
	}
	for _, resolution := range trace.Resolutions {
		if resolution.Status != "effective" {
			continue
		}
		if resolution.Scope == "derived" &&
			strings.HasPrefix(resolution.Detail, savedResourceEndpointDetail) {
			return ""
		}
		return value
	}
	return value
}

// savedEndpointYardID is the yard's stable ID, which only an endpoint state
// keyed by ID needs. An ID that another yard records too keys nothing.
func savedEndpointYardID(yard domain.Context) (string, error) {
	if yard.Paths.ConfigHome == "" {
		return "", nil
	}
	name := yard.YardName
	if name == "" {
		name = "default"
	}
	id, err := ReadYardID(yard.Paths.ConfigHome, name)
	if err != nil || id == "" || YardIDShared(YardIDRecords(yard.Paths.ConfigHome), name, id) {
		return "", err
	}
	return id, nil
}

// savedEndpointError names the shipped resource whose saved endpoint is
// unusable; its cause can hold paths of the data home.
type savedEndpointError struct {
	identity, source string // source is relative to its root
	cause            error
}

func (err savedEndpointError) Error() string {
	return err.PublicConfigDiagnostic() + ": " + err.cause.Error()
}
func (err savedEndpointError) Unwrap() error { return err.cause }
func (err savedEndpointError) PublicConfigDiagnostic() string {
	text := "cannot read saved endpoint for " + err.identity
	if source := (*SourceError)(nil); errors.As(err.cause, &source) && source.ownerLocal {
		return text + ": " + source.Error()
	}
	return text + " from " + err.source
}
