package ownerpublication

import (
	"maps"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// Every local route entry of a removed component goes; inherited entries and
// other names stay.
func TestRetiredRouteRemovesLocalEntriesOnly(t *testing.T) {
	route := profile.RetiredComponentRoute{MarkerKey: "user.subyard.old_dashboard", DeviceName: "old-dashboard", GuestPort: 3000, Remove: true}
	receiptKey := Prefix + "old-dashboard"
	tailscale := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}
	divergent := maps.Clone(tailscale)
	divergent["connect"] = "tcp:127.0.0.1:8080"
	type shape struct {
		config  map[string]string
		inherit map[string]string // expanded-only configuration
		device  map[string]string
		profile bool // the device comes from a profile
		keys    []string
		removed bool
		listen  string
	}
	for name, test := range map[string]shape{
		"published route":      {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222"}, device: tailscale, keys: []string{route.MarkerKey}, removed: true, listen: "tcp:100.101.102.103:22222"},
		"interrupted creation": {config: map[string]string{route.MarkerKey: "v1:pending:22222"}, keys: []string{route.MarkerKey}, listen: "tcp:127.0.0.1:22222"},
		"deferred publication": {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222", receiptKey: "{}"}, keys: []string{route.MarkerKey, receiptKey}, listen: "tcp:100.101.102.103:22222"},
		"divergent device":     {device: divergent, removed: true, listen: "tcp:100.101.102.103:22222"},
		"receipt only":         {config: map[string]string{receiptKey: "{}"}, keys: []string{receiptKey}},
		"nothing left":         {config: map[string]string{"user.subyard.other_dashboard": "v1:22222"}},
		"inherited route":      {inherit: map[string]string{route.MarkerKey: "v1:22222"}, device: tailscale, profile: true},
	} {
		t.Run(name, func(t *testing.T) {
			instance := ports.InstanceInfo{Config: maps.Clone(test.config), LocalConfig: maps.Clone(test.config), Devices: map[string]map[string]string{"root": {"type": "disk", "path": "/"}, "other-dashboard": tailscale}, LocalDevices: map[string]map[string]string{"other-dashboard": tailscale}}
			if instance.Config == nil {
				instance.Config, instance.LocalConfig = map[string]string{}, map[string]string{}
			}
			maps.Copy(instance.Config, test.inherit)
			if test.device != nil {
				instance.Devices["old-dashboard"] = test.device
				if !test.profile {
					instance.LocalDevices["old-dashboard"] = test.device
				}
			}
			removal, owned := PlanRetiredRoute(instance, route)
			if owned != (len(test.keys) != 0 || test.removed) || !slices.Equal(removal.Keys, test.keys) || (removal.Device != "") != test.removed || removal.Listen != test.listen {
				t.Fatalf("removal=%+v owned=%v", removal, owned)
			}
		})
	}
}
