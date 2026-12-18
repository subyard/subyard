package ownerpublication

import (
	"maps"

	"github.com/Subyard/Subyard/internal/ownerroute"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// RetiredRoute is the local state a removed component's route left on one instance.
type RetiredRoute struct {
	Keys   []string // receipt and deferred publication keys, in removal order
	Device string   // the listener device, empty when absent
	Listen string   // the listener address, empty when unknown
}

// PlanRetiredRoute finds the route entries a removed component left in its
// namespace on the instance itself. Subyard no longer manages the component,
// so any local value is removed; an entry inherited from a profile is not the
// instance's own and stays untouched.
func PlanRetiredRoute(instance ports.InstanceInfo, route profile.RetiredComponentRoute) (RetiredRoute, bool) {
	var removal RetiredRoute
	for _, key := range []string{route.MarkerKey, Prefix + route.DeviceName} {
		if value := instance.LocalConfig[key]; value != "" && instance.Config[key] == value {
			removal.Keys = append(removal.Keys, key)
		}
	}
	if device := instance.LocalDevices[route.DeviceName]; len(device) != 0 && maps.Equal(device, instance.Devices[route.DeviceName]) {
		removal.Device, removal.Listen = route.DeviceName, device["listen"]
	}
	if host, port, _, ok := ownerroute.Parse(instance.LocalConfig[route.MarkerKey]); ok && removal.Listen == "" {
		removal.Listen = ownerroute.Device(host, port, route.GuestPort)["listen"]
	}
	return removal, len(removal.Keys) != 0 || removal.Device != ""
}
