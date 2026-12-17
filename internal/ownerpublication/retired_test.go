package ownerpublication

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// Every shape a removed dashboard owner ever wrote, and the states it never wrote.
func TestRetiredRouteRemovesOnlyOwnedShapes(t *testing.T) {
	route := profile.RetiredComponentRoute{MarkerKey: "user.subyard.old_dashboard", DeviceName: "old-dashboard", GuestPort: 3000, Remove: true}
	receiptKey := Prefix + "old-dashboard"
	tailscale := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}
	loopback := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:127.0.0.1:22222", "connect": "tcp:127.0.0.1:3000"}
	receipt := func(marker string, device map[string]string) string {
		payload, _ := json.Marshal(Receipt{Version: 1, Ownership: marker, Device: device})
		return string(payload)
	}
	divergent := maps.Clone(tailscale)
	divergent["connect"] = "tcp:127.0.0.1:8080"
	type shape struct {
		config  map[string]string
		device  map[string]string
		inherit bool
		keys    []string
		removed bool
	}
	for name, test := range map[string]shape{
		"loopback route":               {config: map[string]string{route.MarkerKey: "v1:22222"}, device: loopback, keys: []string{route.MarkerKey}, removed: true},
		"tailscale route":              {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222"}, device: tailscale, keys: []string{route.MarkerKey}, removed: true},
		"interrupted creation":         {config: map[string]string{route.MarkerKey: "v2:pending:100.101.102.103:22222"}, device: tailscale, keys: []string{route.MarkerKey}, removed: true},
		"receipt before device":        {config: map[string]string{route.MarkerKey: "v1:pending:22222"}, keys: []string{route.MarkerKey}},
		"deferred publication":         {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222", receiptKey: receipt("v2:100.101.102.103:22222", tailscale)}, keys: []string{route.MarkerKey, receiptKey}},
		"nothing left":                 {},
		"device without receipt":       {device: tailscale},
		"divergent device":             {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222"}, device: divergent},
		"foreign receipt value":        {config: map[string]string{route.MarkerKey: "v3:22222"}},
		"non-tailscale receipt":        {config: map[string]string{route.MarkerKey: "v2:192.0.2.1:22222"}, device: map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:192.0.2.1:22222", "connect": "tcp:127.0.0.1:3000"}},
		"deferred receipt mismatch":    {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222", receiptKey: receipt("v2:100.101.102.103:22223", tailscale)}},
		"deferred receipt unparseable": {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222", receiptKey: "{"}},
		"receipt without marker":       {config: map[string]string{receiptKey: receipt("v2:100.101.102.103:22222", tailscale)}},
		"inherited route":              {config: map[string]string{route.MarkerKey: "v2:100.101.102.103:22222"}, device: tailscale, inherit: true},
	} {
		t.Run(name, func(t *testing.T) {
			instance := ports.InstanceInfo{Config: maps.Clone(test.config), LocalConfig: maps.Clone(test.config), Devices: map[string]map[string]string{"root": {"type": "disk", "path": "/"}}, LocalDevices: map[string]map[string]string{}}
			if test.device != nil {
				instance.Devices["old-dashboard"] = test.device
				if !test.inherit {
					instance.LocalDevices["old-dashboard"] = test.device
				}
			}
			removal, owned := PlanRetiredRoute(instance, route)
			if owned != (len(test.keys) != 0) || !slices.Equal(removal.Keys, test.keys) || (removal.Device != "") != test.removed {
				t.Fatalf("removal=%+v owned=%v", removal, owned)
			}
		})
	}
}
