package config

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// knownSettings records which effective values one load can determine. A refused
// assignment leaves its setting unknown, never at the value of a lower layer,
// until a higher layer assigns it. A check that needs an unknown setting is
// skipped, so that one mistake causes no false refusal of another setting.
type knownSettings struct {
	catalog             Catalog
	unavailable         map[string]bool
	unreadScopes        []SettingScope // sources whose assignments could not be read
	unavailableProfiles map[string]bool
	profileLevelLost    bool // every level takes part in PROFILES_ADD and PROFILES_REMOVE; a higher one replaces nothing
}

func newKnownSettings(settings Catalog) *knownSettings {
	return &knownSettings{catalog: settings, unavailable: map[string]bool{}, unavailableProfiles: map[string]bool{}}
}

func (known *knownSettings) fork() *knownSettings {
	probe := *known
	probe.unavailable, probe.unreadScopes = maps.Clone(known.unavailable), slices.Clone(known.unreadScopes)
	return &probe
}

func (known *knownSettings) available(names ...string) bool {
	for _, name := range names {
		name = CanonicalSettingName(name)
		if unavailable, tracked := known.unavailable[name]; tracked {
			if unavailable {
				return false
			}
		} else if known.unread(name) {
			return false
		}
	}
	return true
}

func (known *knownSettings) unread(name string) bool {
	if len(known.unreadScopes) == 0 {
		return false
	}
	definition, found := known.catalog.LookupSetting(name)
	return found && slices.ContainsFunc(known.unreadScopes, definition.allows)
}

// setUnread makes every setting that a source of scope may assign unknown.
func (known *knownSettings) setUnread(scope SettingScope) {
	maps.DeleteFunc(known.unavailable, func(name string, _ bool) bool {
		definition, found := known.catalog.LookupSetting(name)
		return found && definition.allows(scope)
	})
	known.unreadScopes = append(known.unreadScopes, scope)
	known.profileLevelLost = known.profileLevelLost || known.unread(ProfileAddSetting)
}

func (known *knownSettings) setAvailable(name string, available bool) {
	name = CanonicalSettingName(name)
	known.unavailable[name] = !available
	if !available && (name == ProfileAddSetting || name == ProfileRemoveSetting) {
		known.profileLevelLost = true
	}
}

func (known *knownSettings) profileSelectionAvailable() bool {
	return !known.profileLevelLost && known.available(profileSelectionSettings...)
}

func (tracker *settingTracker) inputsAvailable(names ...string) bool {
	return tracker.known == nil || tracker.known.available(names...)
}

func (known *knownSettings) integrationMetadataKnown(values map[string]string, id string) bool {
	if knownIntegration(values, id) || !domain.SafeName(id) {
		return true
	}
	// An invalid declaration can make a custom name undecidable. A yard template
	// declares no integration.
	if slices.ContainsFunc(known.unreadScopes, func(scope SettingScope) bool { return scope != ScopeShipped }) {
		return false
	}
	for _, suffix := range integrationMetadataSuffixes {
		if known.unavailable["AGENT_"+id+"_"+suffix] {
			return false
		}
	}
	return true
}

func (known *knownSettings) profilePolicyAvailable(name string) bool {
	if !known.available("EXCLUSIVE_ENVIRONMENT_PROFILE") {
		return false
	}
	for _, definition := range known.catalog.Profiles() {
		if definition.Name == name {
			for setting := range definition.DisabledWhen {
				if !known.available(setting) {
					return false
				}
			}
		}
	}
	return true
}

// Context normalization is pure. Only keep findings whose source settings
// were available, including both sides of context-dependent checks.
func (known *knownSettings) contextRefusalAvailable(cause error) bool {
	var refusal *domain.ConfigRefusal
	if !errors.As(cause, &refusal) {
		return true
	}
	switch refusal.Code() {
	case domain.ConfigAccessKindInvalid:
		return known.available("ACCESS_KIND")
	case domain.ConfigYardKindInvalid:
		return known.available("YARD_KIND")
	case domain.ConfigNestedE2EVMsRequireContainer:
		return known.available("NESTED_E2E_VMS", "YARD_KIND")
	case domain.ConfigContextIdentityRequired:
		return known.available("YARD_INSTANCE_NAME", "INCUS_PROJECT", "SSH_HOST", "DEV_USER")
	case domain.ConfigShiftModeInvalid:
		return known.available("SHIFT_MODE")
	case domain.ConfigDevUIDNegative:
		return known.available("DEV_UID")
	case domain.ConfigSSHPortRange:
		return known.available("ACCESS_KIND", "SSH_PORT")
	case domain.ConfigOwnerEndpointRequired:
		return known.available("ACCESS_KIND", "OWNER_ENDPOINT")
	case domain.ConfigOwnerYardNameRequired:
		return known.available("ACCESS_KIND", "OWNER_YARD_NAME")
	case domain.ConfigPathNotAbsolute, domain.ConfigPathNotNormalized, domain.ConfigPathTooBroad:
		for name, setting := range map[string]string{"host base": "HOST_BASE", "data home": "SUBYARD_HOME", "storage path": "STORAGE_PATH", "state dir": "SUBYARD_STATE_DIR"} {
			if strings.HasPrefix(refusal.Error(), name+" ") {
				return known.available(setting)
			}
		}
	}
	return true
}
