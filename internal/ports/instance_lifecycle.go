package ports

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// LifecycleBinding returns a copy with lifecycle-generated config normalized.
// Status and device definitions remain available to bind the approved effects.
func (instance InstanceInfo) LifecycleBinding() InstanceInfo {
	devices := slices.Collect(maps.Keys(instance.Devices))
	normalize := func(config map[string]string) map[string]string {
		values := make(map[string]string, len(config))
		maps.Copy(values, config)
		NormalizeInstanceLifecycleConfig(values, devices, instance.Type == domain.YardVM)
		if len(values) == 0 {
			return nil
		}
		return values
	}
	instance.Config = normalize(instance.Config)
	instance.LocalConfig = normalize(instance.LocalConfig)
	return instance
}

// NormalizeInstanceLifecycleConfig normalizes configuration across an approved
// stop or start: it removes Incus lifecycle outputs and rewrites an owner
// raw.qemu.conf as its admitted-start value. Preserving starts may keep the
// earlier owner value; both forms have the same binding. A foreign value stays bound.
func NormalizeInstanceLifecycleConfig(values map[string]string, devices []string, virtualMachine bool) {
	for _, key := range []string{"volatile.last_state.power", "volatile.last_state.ready"} {
		delete(values, key)
	}
	for _, device := range devices {
		prefix := "volatile." + device + "."
		maps.DeleteFunc(values, func(key, _ string) bool {
			return key == prefix+"host_name" || strings.HasPrefix(key, prefix+"last_state.")
		})
	}
	if virtualMachine {
		for _, key := range []string{"volatile.vm.rtc_adjustment", "volatile.vm.rtc_offset"} {
			if parsed, err := strconv.ParseInt(values[key], 10, 64); err == nil && strconv.FormatInt(parsed, 10) == values[key] {
				delete(values, key)
			}
		}
		// Incus records a pending VM reset with exactly this value; any other value stays bound.
		if values["volatile.vm.needs_reset"] == "true" {
			delete(values, "volatile.vm.needs_reset")
		}
		if target, owner := domain.VMRawQEMUTarget(values["raw.qemu.conf"], false); owner {
			values["raw.qemu.conf"] = target
		}
	}
}
