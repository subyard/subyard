package reconcileruntime

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// serviceRouteMounts returns the read-only route registry device of each
// infrastructure service that a selected profile declares in SERVICE_ROUTES,
// keyed by device name. The service's profile names the data-root-relative
// registry; the device and guest path are derived from it.
func (runtime Runtime) serviceRouteMounts() (map[string]map[string]string, error) {
	routes := map[string]map[string]string{}
	var refusals []error
	configDir := filepath.Join(runtime.RepositoryRoot, "config")
	for _, name := range strings.Fields(runtime.environmentValue("ENVIRONMENT_PROFILES")) {
		services, err := config.ProfileServiceRoutes(configDir, name)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		for _, service := range services {
			root := ""
			for _, definition := range runtime.Profiles {
				if definition.InfrastructureService != nil && definition.InfrastructureService.ID == service {
					root = definition.InfrastructureService.RouteRoot
				}
			}
			if root == "" {
				refusals = append(refusals, fmt.Errorf("profile %s uses unknown infrastructure service %s", name, service))
				continue
			}
			flat := strings.ReplaceAll(root, "/", "-")
			routes["subyard-"+flat] = map[string]string{
				"type": "disk", "source": filepath.Join(runtime.Yard.Paths.DataHome, root),
				"path": "/var/lib/subyard/" + flat, "readonly": "true",
			}
		}
	}
	return routes, domain.CollectRefusals(refusals...)
}

// serviceRouteDevice recognizes a route registry device that a profile
// selection may have declared earlier; the instance stage removes it.
func (runtime Runtime) serviceRouteDevice(name string, device map[string]string) bool {
	return strings.HasPrefix(name, "subyard-") && strings.HasSuffix(name, "-routes") &&
		device["type"] == "disk" && device["readonly"] == "true" &&
		strings.HasPrefix(device["source"], runtime.Yard.Paths.DataHome+"/")
}

// RouteMountsRemoved names the route mounts that the instance stage removes
// because no selected profile declares them, so the plan names each loss. A
// yard without a readable instance names none; the stage itself reports why.
func (runtime Runtime) RouteMountsRemoved(ctx context.Context) ([]string, error) {
	routes, err := runtime.serviceRouteMounts()
	if err != nil {
		return nil, err
	}
	state, err := runtime.reconcileState(readOnlyProbeContext(ctx))
	if err != nil || !state.InstanceFound {
		return nil, nil
	}
	var names []string
	for name, device := range state.Instance.LocalDevices {
		if _, declared := routes[name]; !declared && runtime.serviceRouteDevice(name, device) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// CoreKVMDetached reports whether the instance stage detaches the core "kvm"
// device: a container yard has it while NESTED_E2E_VMS is off. A profile's
// YARD_DEVICES=kvm keeps its own extras device. A yard without a readable
// instance reports none; the stage itself reports why.
func (runtime Runtime) CoreKVMDetached(ctx context.Context) bool {
	if runtime.Yard.NestedE2EVMs || runtime.Yard.YardKind != domain.YardContainer {
		return false
	}
	state, err := runtime.reconcileState(readOnlyProbeContext(ctx))
	if err != nil || !state.InstanceFound {
		return false
	}
	_, attached := state.Instance.LocalDevices["kvm"]
	return attached
}

// IntentionallyStopped reports a stopped yard that a pending instance stage
// starts and finalize stops again. An unreadable instance reports none.
func (runtime Runtime) IntentionallyStopped(ctx context.Context) bool {
	state, err := runtime.reconcileState(readOnlyProbeContext(ctx))
	return err == nil && state.InstanceFound && strings.EqualFold(state.Instance.Status, "stopped") &&
		instanceIntentionallyStopped(state.Instance)
}
