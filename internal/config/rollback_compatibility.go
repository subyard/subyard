package config

import (
	"maps"
	"slices"
	"strings"

	"github.com/blang/semver/v4"
)

// Frozen core catalog from v0.32.0. Remove this table when the update anchor
// passes v0.33.0. Profiles and integrations come from the retained release.
var rollbackCoreSettings = strings.Fields(`
ALLOWS_HOST_ACCESS ALLOWS_PROJECTS EXCLUSIVE_ENVIRONMENT_PROFILE REQUIRED_YARD_KIND VM_FREE_PAGE_REPORTING VM_PIN_IPV4 VM_CPU_WEIGHT
ROOT_DISK_SIZE SRV_VOLUME_SIZE SRV_VOLUME_TYPE ALLOWS_CODING_TOOLS ACCESS_KIND WEB_PREVIEW_HOST_PORT CODING_TOOL_INTEGRATIONS
CODING_TOOL_GIT_APPROVAL BWRAP_APPARMOR YARD_IMAGE YARD_IMAGE_FALLBACK CCUSAGE_PROVISION CCUSAGE_SHA256_AMD64 CCUSAGE_SHA256_ARM64
CCUSAGE_VERSION DEV_SUDO DEV_UID DEV_USER E2E_DISK_BUDGET E2E_CACHE_BUDGET E2E_DISK_RESERVE
E2E_MEMORY_RESERVE E2E_VM_OVERHEAD E2E_VM_BOOT_TIMEOUT E2E_VM_CPU E2E_VM_DISK E2E_VM_IMAGE E2E_VM_MEMORY
E2E_VM_SLOT_COUNT FORWARD_SSH_AGENT GIT_USER_NAME GIT_USER_EMAIL HOST_BASE HOST_CLAUDE_MD HOST_CODEX_AGENTS_MD
HOST_LINKS HOST_MOUNTS HOST_OPENCODE_AGENTS_MD INCUS_BRIDGE INCUS_PROJECT LIMITS_CPU LIMITS_MEMORY
NESTED_E2E_VMS REMOTE_DEV_USER REMOTE_SSH_PORT RESTRICTED_DISK_PATHS SHIFT_MODE SRV_POOL SRV_VOLUME
SSH_HOST SSH_PORT STORAGE_PATH SUBYARD_AGE_SHA256_AMD64 SUBYARD_AGE_SHA256_ARM64 SUBYARD_AGE_VERSION SUBYARD_KEYS_CONSUMER_ROOT
SUBYARD_KEYS_ROOT SUBYARD_KEYS_SYSTEMD_DIR SUBYARD_KEYS_TOOLS_DIR SUBYARD_POWER_LIBEXEC_DIR SUBYARD_POWER_RECONCILER_PATH SUBYARD_POWER_UNIT_PATH SUBYARD_SOPS_SHA256_AMD64
SUBYARD_SOPS_SHA256_ARM64 SUBYARD_SOPS_VERSION YARD_CAPABILITIES YARD_CAPS YARD_DEVICES YARD_MOUNTS ENVIRONMENT_PROFILES
YARD_TEMPLATE YARD_KIND YARD_INSTANCE_NAME OWNER_ENDPOINT OWNER_YARD_NAME
`)

// RollbackAssignments reports operator-file inputs refused by a strict
// historical reader, using settings loaded with that release's declarations.
func (loaded Loaded) RollbackAssignments(version semver.Version) []IgnoredAssignment {
	var findings []IgnoredAssignment
	for _, assignment := range loaded.IgnoredAssignments() {
		if assignment.Line > 0 && (assignment.Scope == "shared" || assignment.Scope == "host" || assignment.Scope == "yard") {
			switch assignment.Unknown {
			case UnknownProfileInput, UnknownIntegrationInput:
				items := loaded.EnvironmentProfiles.Unknown
				if assignment.Unknown == UnknownIntegrationInput {
					items = loaded.Integrations.Unknown
				}
				for _, item := range items {
					assignment.Item = item
					findings = append(findings, assignment)
				}
			case UnknownSettingInput:
				if !slices.Contains(rollbackCoreSettings, assignment.Name) || !rollbackCoreSettingAvailable(version, assignment.Name) {
					findings = append(findings, assignment)
				}
			}
		}
	}
	legacySudo := version.LT(semver.MustParse("0.31.0"))
	for _, name := range slices.Sorted(maps.Keys(loaded.Settings)) {
		_, core := catalog[name]
		if !core || (slices.Contains(rollbackCoreSettings, name) && rollbackCoreSettingAvailable(version, name) && (name != "DEV_SUDO" || !legacySudo)) {
			continue
		}
		for _, source := range loaded.Settings[name].Resolutions {
			if source.Line == 0 || (source.Role != "scalar settings" && source.Role != "Git scalar settings") {
				continue
			}
			if name == "DEV_SUDO" && source.Scope != "shared" && slices.ContainsFunc(loaded.deprecated, func(alias DeprecatedAssignment) bool {
				return alias.Name == name && alias.Path == source.Path && alias.Line == source.Line &&
					(alias.Value == "0" || alias.Value == "1")
			}) {
				continue
			}
			git := source.Role == "Git scalar settings"
			yard, home := loaded.Context.YardName, loaded.Context.Paths.ConfigHome
			findings = append(findings, IgnoredAssignment{Yard: yard, Name: name, Scope: source.Scope, Path: source.Path,
				Line: source.Line, Git: git, authored: isAuthoredSettingsPath(home, yard, source.Scope, git, source.Path)})
		}
	}
	return findings
}

// RollbackIgnoresUnknownSettings reports that a release of version ignores a
// yard registration assignment it has no declaration for; earlier releases
// refuse the registration.
func RollbackIgnoresUnknownSettings(version semver.Version) bool {
	return version.GTE(semver.MustParse("0.33.0"))
}

// RollbackReadableSetting reports that a release of version reads an assignment
// of name added to a yard registration without that release's own profile
// declarations: it ignores unknown names, or name is a namespaced pattern or a
// core setting that release declares.
func RollbackReadableSetting(version semver.Version, name string) bool {
	if _, pattern := resourceSettingDefinition(name); pattern || RollbackIgnoresUnknownSettings(version) {
		return true
	}
	if _, pattern := agentSettingDefinition(name); pattern {
		return true
	}
	return slices.Contains(rollbackCoreSettings, name) && rollbackCoreSettingAvailable(version, name)
}

func rollbackCoreSettingAvailable(version semver.Version, name string) bool {
	switch name {
	case "CODING_TOOL_GIT_APPROVAL":
		return version.GTE(semver.MustParse("0.29.0"))
	case "BWRAP_APPARMOR":
		return version.GTE(semver.MustParse("0.31.0"))
	default:
		return true
	}
}
