package ownerpublication

import (
	"maps"

	"github.com/Subyard/Subyard/internal/ownerroute"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// RetiredRoute is the owned state a removed component's route left on one instance.
type RetiredRoute struct {
	Keys   []string // receipt and deferred publication keys, in removal order
	Device string   // the owned listener device, empty when absent
	Listen string   // the listener the receipt owns
}

// PlanRetiredRoute recognizes only the shapes the removed owner wrote: its
// receipt with the exact device, an interrupted creation without the device,
// and a deferred publication of that device. Inherited, divergent and
// unreceipted state is not ours and stays untouched.
func PlanRetiredRoute(instance ports.InstanceInfo, route profile.RetiredComponentRoute) (RetiredRoute, bool) {
	receiptKey := Prefix + route.DeviceName
	for _, key := range []string{route.MarkerKey, receiptKey} {
		if instance.Config[key] != instance.LocalConfig[key] {
			return RetiredRoute{}, false
		}
	}
	if !maps.Equal(instance.Devices[route.DeviceName], instance.LocalDevices[route.DeviceName]) {
		return RetiredRoute{}, false
	}
	marker := instance.LocalConfig[route.MarkerKey]
	host, port, _, ok := ownerroute.Parse(marker)
	if !ok {
		return RetiredRoute{}, false
	}
	expected := ownerroute.Device(host, port, route.GuestPort)
	removal := RetiredRoute{Keys: []string{route.MarkerKey}, Listen: expected["listen"]}
	if device := instance.LocalDevices[route.DeviceName]; len(device) != 0 {
		if !maps.Equal(device, expected) {
			return RetiredRoute{}, false
		}
		removal.Device = route.DeviceName
	}
	if saved := instance.LocalConfig[receiptKey]; saved != "" {
		var receipt Receipt
		if strictJSON([]byte(saved), &receipt) != nil || receipt.Version != 1 || receipt.Ownership != marker || !maps.Equal(receipt.Device, expected) {
			return RetiredRoute{}, false
		}
		removal.Keys = append(removal.Keys, receiptKey)
	}
	return removal, true
}
