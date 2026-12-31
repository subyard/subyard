package config

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

type SettingKind string

const (
	SettingScalar SettingKind = "scalar"
	SettingFile   SettingKind = "file"
)

type SettingValueType string

const (
	SettingString          SettingValueType = "string"
	SettingBoolean         SettingValueType = "boolean"
	SettingInteger         SettingValueType = "integer"
	SettingPort            SettingValueType = "port"
	SettingSize            SettingValueType = "size"
	SettingName            SettingValueType = "name"
	SettingNameList        SettingValueType = "name-list"
	SettingAbsolutePath    SettingValueType = "absolute-path"
	SettingRelativePath    SettingValueType = "relative-path"
	SettingImageReference  SettingValueType = "image-reference"
	SettingMultiline       SettingValueType = "multiline"
	SettingMountList       SettingValueType = "mount-list"
	SettingLinkList        SettingValueType = "link-list"
	SettingExecutable      SettingValueType = "executable"
	SettingRegularFilePath SettingValueType = "regular-file"
	SettingSHA256          SettingValueType = "sha256"
	SettingVersion         SettingValueType = "version"
	SettingIPv4            SettingValueType = "ipv4"
	SettingInterface       SettingValueType = "interface"
)

type SettingScope string

const (
	ScopeShipped SettingScope = "shipped"
	ScopeShared  SettingScope = "shared"
	ScopeHost    SettingScope = "host"
	ScopeYard    SettingScope = "yard"
	ScopeCommand SettingScope = "command"
)

type SettingDefinition struct {
	Name string
	// Summary is one English line that says what the setting does.
	Summary     string
	Kind        SettingKind
	Type        SettingValueType
	Aliases     []string
	Scopes      []SettingScope
	Syncable    bool
	Sensitive   bool
	Merge       string
	Application SettingApplication
	Owner       string
	Enum        []string
	// ValueAliases maps deprecated values to the canonical Enum values they read as.
	ValueAliases map[string]string
	Minimum      int
	Maximum      int
	Optional     bool
	Default      string
	DefaultFrom  *profile.PortDefault
	HostListener bool
	HasDefault   bool
}

var catalog = map[string]SettingDefinition{
	"ALLOWS_HOST_ACCESS": scalar("Whether the yard's preset permits host mounts, host links and other host access",
		"yard-security", SettingBoolean, SettingYardInit, false,
		scopes(ScopeShipped), enum("true", "false")),
	"ALLOWS_PROJECTS": scalar("Whether the yard's preset permits registered projects",
		"yard-security", SettingBoolean, SettingYardInit, false,
		scopes(ScopeShipped), enum("true", "false")),
	"EXCLUSIVE_ENVIRONMENT_PROFILE": scalar("The only environment profile that the yard's preset permits",
		"yard-security", SettingName, SettingYardInit, false,
		scopes(ScopeShipped)),
	"REQUIRED_YARD_KIND": scalar("Yard kind that the yard's preset requires",
		"yard-runtime", SettingString, SettingYardInit, false,
		scopes(ScopeShipped), enum("container", "vm")),
	"VM_FREE_PAGE_REPORTING": scalar("Whether a VM yard returns unused memory to the host",
		"yard-runtime", SettingBoolean, SettingYardInit, true,
		scopes(ScopeShipped, ScopeYard, ScopeCommand), enum("0", "1")),
	"VM_PIN_IPV4": scalar("Whether a VM yard keeps its first private IPv4 address across restarts",
		"yard-runtime", SettingBoolean, SettingYardInit, true,
		scopes(ScopeShipped, ScopeYard, ScopeCommand), enum("0", "1")),
	"VM_CPU_WEIGHT": scalar("Relative CPU share of a VM yard when the host is busy",
		"yard-resources", SettingInteger, SettingYardInit, true,
		scopes(ScopeShipped, ScopeYard, ScopeCommand), optionalRange(1, 10000)),
	"ROOT_DISK_SIZE": scalar("Size of the yard's root disk",
		"yard-storage", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeYard, ScopeCommand)),
	"SRV_VOLUME_SIZE": scalar("Size of the persistent /srv volume",
		"yard-storage", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeYard, ScopeCommand)),
	"SRV_VOLUME_TYPE": scalar("Storage type of the persistent /srv volume",
		"yard-storage", SettingString, SettingYardInit, true,
		scopes(ScopeShipped, ScopeYard, ScopeCommand), enum("filesystem", "block")),
	"ALLOWS_CODING_TOOLS": scalar("Whether the yard's preset permits coding tool integrations",
		"yard-security", SettingBoolean, SettingYardInit, false,
		scopes(ScopeShipped), enum("true", "false")),
	"ACCESS_KIND": scalar("Whether the yard runs on this host or on a remote owner",
		"remote-connection", SettingString, SettingNextCommand, false,
		scopes(ScopeHost, ScopeYard, ScopeCommand), enum("local", "remote")),
	"WEB_PREVIEW_HOST_PORT": scalar("Host port for web previews; empty derives it from SSH_PORT",
		"web-preview", SettingPort, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optionalRange(1024, 65535), hostListener()),
	"CODING_TOOL_INTEGRATIONS": scalar("Coding tools to install and configure in the yard",
		"coding-tool-integration", SettingNameList, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	// Off removes the managed Claude and Codex commit/push approval rules.
	"CODING_TOOL_GIT_APPROVAL": scalar("Whether coding tools ask before they commit or push",
		"coding-tool-integration", SettingString, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand), enum("prompt", "off")),
	"BWRAP_APPARMOR": scalar("Whether the yard installs the AppArmor rule for the Codex sandbox",
		"coding-tool-integration", SettingString, SettingYardInit, true,
		scopes(ScopeYard, ScopeCommand), enum("on", "off")),
	"YARD_IMAGE": scalar("Operating system image for a new yard",
		"yard-runtime", SettingImageReference, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"YARD_IMAGE_FALLBACK": scalar("Image to use when YARD_IMAGE is unavailable",
		"yard-runtime", SettingImageReference, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"CCUSAGE_PROVISION": scalar("Script that installs the usage reporter in the yard",
		"agent-integration", SettingRegularFilePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"CCUSAGE_SHA256_AMD64": scalar("Checksum of the usage reporter for amd64",
		"agent-integration", SettingSHA256, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"CCUSAGE_SHA256_ARM64": scalar("Checksum of the usage reporter for arm64",
		"agent-integration", SettingSHA256, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"CCUSAGE_VERSION": scalar("Version of the usage reporter",
		"agent-integration", SettingVersion, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	// Yes and prompt grant passwordless sudo; prompt, the default, also makes coding agents ask first.
	"DEV_SUDO": scalar("Whether sudo works in the yard: yes, no, or prompt so coding agents ask first",
		"yard-security", SettingString, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand), withDefault("prompt"), enum("yes", "no", "prompt"), valueAliases("1", "yes", "0", "no")),
	"DEV_UID": scalar("User ID of the developer account in the yard",
		"yard-runtime", SettingInteger, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), numberRange(0, 1<<31-1)),
	"DEV_USER": scalar("Name of the developer account in the yard",
		"yard-runtime", SettingName, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_DISK_BUDGET": scalar("Disk space all test VMs may use together; 0GiB means no limit",
		"test-vms", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_CACHE_BUDGET": scalar("Disk space for cached test VM images",
		"test-vms", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_DISK_RESERVE": scalar("Free disk space that test VMs must leave on the host",
		"test-vms", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_MEMORY_RESERVE": scalar("Free memory that test VMs must leave on the host",
		"test-vms", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_VM_OVERHEAD": scalar("Extra memory counted for each test VM",
		"test-vms", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_VM_BOOT_TIMEOUT": scalar("Seconds to wait for a test VM to start",
		"test-vms", SettingInteger, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand), numberRange(30, 1800)),
	"E2E_VM_CPU": scalar("Default CPU count of a test VM",
		"test-vms", SettingInteger, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand), numberRange(1, 1<<20-1)),
	"E2E_VM_DISK": scalar("Default disk size of a test VM",
		"test-vms", SettingSize, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_VM_IMAGE": scalar("Image for test VMs",
		"test-vms", SettingImageReference, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_VM_MEMORY": scalar("Default memory of a test VM",
		"test-vms", SettingSize, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_VM_MAX_CPU": scalar("Largest CPU count a test VM may request",
		"test-vms", SettingInteger, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand), numberRange(1, 1<<20-1)),
	"E2E_VM_MAX_DISK": scalar("Largest disk a test VM may request",
		"test-vms", SettingSize, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_VM_MAX_MEMORY": scalar("Largest memory a test VM may request",
		"test-vms", SettingSize, SettingNextCommand, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"E2E_VM_SLOT_COUNT": scalar("Number of test VMs that may exist at the same time",
		"test-vms", SettingInteger, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand), numberRange(1, 1<<20-1)),
	"FORWARD_SSH_AGENT": scalar("Whether the yard can use the keys in your SSH agent",
		"yard-security", SettingBoolean, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"GIT_USER_NAME": scalar("Author name for Git commits made in the yard",
		"yard-runtime", SettingString, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"GIT_USER_EMAIL": scalar("Author email for Git commits made in the yard",
		"yard-runtime", SettingString, SettingYardInit, true,
		scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand)),
	"HOST_BASE": scalar("Host directory that holds the managed host mounts",
		"host-storage", SettingAbsolutePath, SettingNextCommand, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"HOST_LINKS": scalar("Links from the developer's home in the yard to mounted host data",
		"yard-storage", SettingLinkList, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optional()),
	"HOST_MOUNTS": scalar("Host directories to mount in the yard",
		"host-storage", SettingMountList, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optional()),
	"INCUS_BRIDGE": scalar("Host network bridge that the yard uses",
		"host-network", SettingName, SettingYardInit, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"INCUS_PROJECT": scalar("Incus project that holds the yard",
		"yard-identity", SettingName, SettingNextCommand, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"LIMITS_CPU": scalar("Number of CPUs the yard may use",
		"yard-resources", SettingInteger, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optionalRange(1, 1<<20-1)),
	"LIMITS_MEMORY": scalar("Memory the yard may use",
		"yard-resources", SettingSize, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optional()),
	// The defaults live in agent-processes.py, which also serves a yard without these values.
	"SESSION_MEMORY_PERCENT": scalar("Percent of the yard's memory for one agent session; off removes the limit, empty means 75",
		"yard-resources", SettingInteger, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optionalRange(10, 100)),
	"SESSION_SWAP_PERCENT": scalar("Percent of the yard's swap for one agent session; empty means 25",
		"yard-resources", SettingInteger, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optionalRange(0, 100)),
	"NESTED_E2E_VMS": scalar("Whether the yard may run disposable test VMs",
		"yard-security", SettingBoolean, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"REMOTE_DEV_USER": scalar("Developer account name in the remote yard",
		"remote-connection", SettingName, SettingNextCommand, false,
		scopes(ScopeHost, ScopeYard, ScopeCommand), optional()),
	"REMOTE_SSH_PORT": scalar("SSH port of the remote yard on its owner",
		"remote-connection", SettingPort, SettingNextCommand, false,
		scopes(ScopeHost, ScopeYard, ScopeCommand), optionalRange(1, 65535)),
	"RESTRICTED_DISK_PATHS": scalar("Host path prefix that managed host mounts must stay under",
		"host-security", SettingAbsolutePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"SHIFT_MODE": scalar("How file ownership is mapped between host mounts and the yard",
		"host-storage", SettingString, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), enum("shift", "acl")),
	"SRV_POOL": scalar("Incus storage pool for the persistent /srv volume",
		"host-storage", SettingName, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"SRV_VOLUME": scalar("Name of the persistent /srv volume",
		"yard-storage", SettingName, SettingYardInit, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"SSH_HOST": scalar("SSH host alias of the yard",
		"yard-identity", SettingName, SettingNextCommand, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"SSH_PORT": scalar("Host port for SSH connections to the yard",
		"host-network", SettingPort, SettingNextCommand, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), numberRange(1, 65535), hostListener()),
	"STORAGE_PATH": scalar("Host directory that backs the Incus storage pool",
		"host-storage", SettingAbsolutePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_AGE_SHA256_AMD64": scalar("Checksum of the age encryption tool for amd64",
		"credential-tools", SettingSHA256, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_AGE_SHA256_ARM64": scalar("Checksum of the age encryption tool for arm64",
		"credential-tools", SettingSHA256, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_AGE_VERSION": scalar("Version of the age encryption tool",
		"credential-tools", SettingVersion, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_KEYS_CONSUMER_ROOT": scalar("Host directory for credentials written for host-side services",
		"credential-materialization", SettingAbsolutePath, SettingNextCommand, false,
		scopes(ScopeHost, ScopeYard, ScopeCommand)),
	"SUBYARD_KEYS_ROOT": scalar("Host directory of the encrypted credential store",
		"credential-ledger", SettingAbsolutePath, SettingNextCommand, false,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"SUBYARD_KEYS_SYSTEMD_DIR": scalar("Host directory for the credential store's systemd user units",
		"credential-ledger", SettingAbsolutePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeCommand)),
	"SUBYARD_KEYS_TOOLS_DIR": scalar("Host directory for the credential encryption tools",
		"credential-tools", SettingAbsolutePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeCommand)),
	"SUBYARD_POWER_LIBEXEC_DIR": scalar("Host directory for the boot recovery program",
		"boot-power", SettingAbsolutePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeCommand)),
	"SUBYARD_POWER_RECONCILER_PATH": scalar("Host path of the boot recovery program",
		"boot-power", SettingAbsolutePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_POWER_UNIT_PATH": scalar("Host path of the boot recovery systemd unit",
		"boot-power", SettingAbsolutePath, SettingYardInit, false,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_SOPS_SHA256_AMD64": scalar("Checksum of the SOPS encryption tool for amd64",
		"credential-tools", SettingSHA256, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_SOPS_SHA256_ARM64": scalar("Checksum of the SOPS encryption tool for arm64",
		"credential-tools", SettingSHA256, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"SUBYARD_SOPS_VERSION": scalar("Version of the SOPS encryption tool",
		"credential-tools", SettingVersion, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeCommand)),
	"YARD_CAPABILITIES": scalar("Extra capabilities requested for the yard",
		"environment-profile", SettingNameList, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optional()),
	"YARD_CAPS": scalar("Instance capabilities that an environment profile requires",
		"environment-profile", SettingNameList, SettingYardInit, true,
		scopes(ScopeShipped), optional()),
	"YARD_DEVICES": scalar("Host devices that an environment profile requires",
		"environment-profile", SettingNameList, SettingYardInit, true,
		scopes(ScopeShipped), optional()),
	"YARD_MOUNTS": scalar("Host mounts that an environment profile requires",
		"environment-profile", SettingMountList, SettingYardInit, true,
		scopes(ScopeShipped), optional()),
	"ENVIRONMENT_PROFILES": scalar("Environment profiles to install in the yard",
		"environment-profile", SettingNameList, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), optional()),
	ProfileAddSetting: scalar("Environment profiles that one level adds to the yard's set",
		"environment-profile", SettingNameList, SettingYardInit, true,
		scopes(ScopeShared, ScopeHost, ScopeYard), optional(), union()),
	ProfileRemoveSetting: scalar("Environment profiles that one level removes from the yard's set",
		"environment-profile", SettingNameList, SettingYardInit, true,
		scopes(ScopeShared, ScopeHost, ScopeYard), optional(), union()),
	"YARD_TEMPLATE": scalar("Preset that supplies the yard's defaults and restrictions",
		"environment-profile", SettingName, SettingYardInit, true,
		scopes(ScopeYard, ScopeCommand), optional()),
	"YARD_KIND": scalar("Whether the yard is a system container or a virtual machine",
		"yard-runtime", SettingString, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand), enum("container", "vm")),
	"YARD_INSTANCE_NAME": scalar("Name of the yard's Incus instance",
		"yard-runtime", SettingName, SettingYardInit, true,
		scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand)),
	"OWNER_ENDPOINT": scalar("SSH destination of the owner host for a remote yard",
		"remote-connection", SettingString, SettingNextCommand, false,
		scopes(ScopeHost, ScopeYard, ScopeCommand), optional()),
	"OWNER_YARD_NAME": scalar("Name of the yard on its remote owner host",
		"remote-connection", SettingName, SettingNextCommand, false,
		scopes(ScopeHost, ScopeYard, ScopeCommand), optional()),
}

type definitionOption func(*SettingDefinition)

// scalar takes the summary as a parameter so that no core setting lacks one.
func scalar(
	summary string,
	owner string,
	valueType SettingValueType,
	application SettingApplication,
	syncable bool,
	allowed []SettingScope,
	options ...definitionOption,
) SettingDefinition {
	definition := SettingDefinition{
		Summary: summary, Kind: SettingScalar, Type: valueType, Application: application,
		Syncable: syncable, Merge: "replace", Owner: owner, Scopes: allowed,
	}
	for _, apply := range options {
		apply(&definition)
	}
	return definition
}

func scopes(values ...SettingScope) []SettingScope {
	return values
}

func withDefault(value string) definitionOption {
	return func(definition *SettingDefinition) {
		definition.Default, definition.HasDefault = value, true
	}
}

func optional() definitionOption {
	return func(definition *SettingDefinition) {
		definition.Optional = true
	}
}

// union marks a setting whose levels combine instead of replacing each other.
func union() definitionOption {
	return func(definition *SettingDefinition) { definition.Merge = "union" }
}

func numberRange(minimum, maximum int) definitionOption {
	return func(definition *SettingDefinition) {
		definition.Minimum = minimum
		definition.Maximum = maximum
	}
}

func optionalRange(minimum, maximum int) definitionOption {
	return func(definition *SettingDefinition) {
		definition.Minimum = minimum
		definition.Maximum = maximum
		definition.Optional = true
	}
}

// valueAliases takes deprecated, canonical pairs.
func valueAliases(pairs ...string) definitionOption {
	return func(definition *SettingDefinition) {
		definition.ValueAliases = make(map[string]string, len(pairs)/2)
		for index := 0; index+1 < len(pairs); index += 2 {
			definition.ValueAliases[pairs[index]] = pairs[index+1]
		}
	}
}

func enum(values ...string) definitionOption {
	return func(definition *SettingDefinition) {
		definition.Enum = append([]string(nil), values...)
	}
}

func (settings Catalog) LookupSetting(name string) (SettingDefinition, bool) {
	if definition, ok := settings.profiles[name]; ok {
		return definition.Clone(), true
	}
	if definition, ok := catalog[name]; ok {
		definition = definition.Clone()
		definition.Name = name
		for alias, canonical := range legacySettingNames {
			if canonical == name {
				definition.Aliases = append(definition.Aliases, alias)
			}
		}
		sort.Strings(definition.Aliases)
		return definition, true
	}
	definition, ok := agentSettingDefinition(name)
	if !ok {
		definition, ok = resourceSettingDefinition(name)
	}
	if ok {
		definition.Name = name
	}
	return definition, ok
}

// Resource endpoint names follow the same scoped namespace pattern as agent
// settings. Descriptors choose the resource ID; core never registers profile names.
func resourceSettingDefinition(name string) (SettingDefinition, bool) {
	rest, ok := strings.CutPrefix(name, "RESOURCE_")
	if !ok {
		return SettingDefinition{}, false
	}
	for _, suffix := range []string{"_IPV4", "_INTERFACE", "_PORT"} {
		id, found := strings.CutSuffix(rest, suffix)
		if !found || id != strings.ToUpper(id) || !domain.SafeName(strings.ToLower(id)) {
			continue
		}
		definition := scalar("Host network interface that publishes this resource", "resource-endpoint", SettingString, SettingNextCommand, false,
			scopes(ScopeShipped, ScopeYard, ScopeCommand))
		if suffix == "_PORT" {
			definition.Summary = "Host port that publishes this resource"
			definition.Type, definition.Minimum, definition.Maximum = SettingPort, 1, 65535
		} else if suffix == "_IPV4" {
			definition.Summary = "Host IPv4 address that publishes this resource"
			definition.Type, definition.Optional = SettingIPv4, true
		} else {
			definition.Type, definition.Optional = SettingInterface, true
		}
		return definition, true
	}
	return SettingDefinition{}, false
}

func (settings Catalog) SettingCatalog() []SettingDefinition {
	result := make([]SettingDefinition, 0, len(catalog))
	for name := range catalog {
		definition, _ := settings.LookupSetting(name)
		result = append(result, definition)
	}
	for _, definition := range settings.profiles {
		result = append(result, definition.Clone())
	}
	sort.Slice(result, func(left, right int) bool {
		return result[left].Name < result[right].Name
	})
	return result
}

func agentSettingDefinition(name string) (SettingDefinition, bool) {
	if !strings.HasPrefix(name, "AGENT_") {
		return SettingDefinition{}, false
	}
	for _, pattern := range []struct{ suffix, summary string }{
		{"_CONFIG_DEST", "Path in the developer's home for the integration's configuration file"},
		{"_RULES_DEST", "Path in the developer's home for the integration's rules file"},
		{"_COMMAND", "Command that the integration provides in the yard"},
		{"_CONFIG", "Host file to install as the integration's configuration"},
		{"_PERSIST", "Integration data kept on the host when the yard is rebuilt"},
		{"_PROJECTS_CHANGED", "Command run in the yard after its projects change"},
		{"_PROVISION", "Script that installs the integration in the yard"},
		{"_DEPENDS", "Integrations to install before this one"},
		{"_RULES", "Host file to install as the integration's rules"},
		{"_CHECK", "Command that checks the integration's installation"},
		{"_HEALTH", "Command that reports the integration's service health"},
	} {
		agent, found := strings.CutSuffix(strings.TrimPrefix(name, "AGENT_"), pattern.suffix)
		if !found || !domain.SafeName(agent) {
			continue
		}
		switch pattern.suffix {
		case "_CONFIG", "_RULES":
			return SettingDefinition{
				Summary: pattern.summary, Kind: SettingFile, Type: SettingRegularFilePath,
				Scopes:   scopes(ScopeShipped, ScopeShared, ScopeHost, ScopeYard, ScopeCommand),
				Syncable: true, Merge: "replace", Application: SettingConfigApply, Owner: "agent-integration",
			}, true
		case "_CONFIG_DEST", "_RULES_DEST":
			return SettingDefinition{
				Summary: pattern.summary, Kind: SettingScalar, Type: SettingRelativePath,
				Scopes:   scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand),
				Syncable: false, Merge: "replace", Application: SettingConfigApply, Owner: "agent-integration",
			}, true
		case "_PROVISION":
			return SettingDefinition{
				Summary: pattern.summary, Kind: SettingFile, Type: SettingRegularFilePath,
				Scopes:   scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand),
				Syncable: false, Merge: "replace", Application: SettingYardInit, Owner: "agent-integration",
			}, true
		case "_COMMAND", "_CHECK", "_HEALTH", "_PROJECTS_CHANGED":
			return SettingDefinition{
				Summary: pattern.summary, Kind: SettingScalar, Type: SettingExecutable,
				Scopes:   scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand),
				Syncable: false, Merge: "replace", Application: SettingYardInit, Owner: "agent-integration",
			}, true
		case "_DEPENDS":
			return SettingDefinition{
				Summary: pattern.summary, Kind: SettingScalar, Type: SettingNameList,
				Scopes:   scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand),
				Syncable: false, Merge: "replace", Application: SettingYardInit, Owner: "agent-integration",
			}, true
		case "_PERSIST":
			return SettingDefinition{
				Summary: pattern.summary, Kind: SettingScalar, Type: SettingMultiline,
				Scopes:   scopes(ScopeShipped, ScopeHost, ScopeYard, ScopeCommand),
				Syncable: false, Merge: "replace", Application: SettingYardInit, Owner: "agent-integration",
			}, true
		}
	}
	return SettingDefinition{}, false
}

func (settings Catalog) ValidateSetting(scope SettingScope, name, value string, requireSyncable bool) error {
	definition, err := settings.ValidateSettingName(scope, name, requireSyncable)
	if err != nil {
		return err
	}
	if definition.Sensitive {
		return sourceError("", 0, recognizedSettingKey(settings, name), "scalar settings", "appears to contain secret material; use the secret or credential store", nil)
	}
	if err := ValidateNonSecretContent(name, value); err != nil {
		return sourceError("", 0, recognizedSettingKey(settings, name), "scalar settings", "appears to contain secret material; use the secret or credential store", err)
	}
	if err := validateSettingValue(definition, value); err != nil {
		return sourceError("", 0, recognizedSettingKey(settings, name), "scalar settings", settingValueReason(definition), err)
	}
	return nil
}

func ValidateNonSecretContent(name, value string) error {
	if secretLike(name, value) {
		return fmt.Errorf(
			"setting %s appears to contain secret material; use the secret or credential store",
			name,
		)
	}
	return nil
}

func (settings Catalog) ValidateSettingName(
	scope SettingScope,
	name string,
	requireSyncable bool,
) (SettingDefinition, error) {
	definition, ok := settings.LookupSetting(name)
	if !ok {
		return SettingDefinition{}, sourceError("", 0, "", "scalar settings", "unknown setting", nil)
	}
	if !definition.allows(scope) {
		return SettingDefinition{}, sourceError("", 0, recognizedSettingKey(settings, name), "scalar settings", "setting is not allowed in "+string(scope)+" scope", nil)
	}
	if requireSyncable && !definition.Syncable {
		return SettingDefinition{}, sourceError("", 0, recognizedSettingKey(settings, name), "scalar settings", "setting is local-only and cannot be imported from versioned configuration", nil)
	}
	return definition, nil
}

func (definition SettingDefinition) allows(scope SettingScope) bool {
	for _, allowed := range definition.Scopes {
		if allowed == scope {
			return true
		}
	}
	return false
}

func validateSettingValue(definition SettingDefinition, value string) error {
	if value == "" && definition.Optional {
		return nil
	}
	if strings.ContainsRune(value, '\x00') {
		return errors.New("contains a NUL byte")
	}
	for _, allowed := range definition.Enum {
		if value == allowed {
			return nil
		}
	}
	if _, ok := definition.ValueAliases[value]; ok {
		return nil
	}
	if len(definition.Enum) != 0 {
		return fmt.Errorf("must be one of %s", strings.Join(definition.Enum, ", "))
	}
	switch definition.Type {
	case SettingIPv4:
		address, err := netip.ParseAddr(value)
		if err != nil || !address.Is4() || !address.IsGlobalUnicast() || address.IsLoopback() || address.IsLinkLocalUnicast() {
			return errors.New("must be one explicit unicast IPv4 address")
		}
	case SettingInterface:
		if len(value) > 15 || value == "." || value == ".." || value == "" {
			return errors.New("must be one network interface name")
		}
		for _, character := range value {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
				character >= '0' && character <= '9' || strings.ContainsRune("_.-", character)) {
				return errors.New("must be one network interface name")
			}
		}
	case SettingString, SettingMultiline:
		if controlCharacter(value, definition.Type == SettingMultiline) {
			return errors.New("contains unsafe control characters")
		}
	case SettingMountList:
		if err := validateMountList(value); err != nil {
			return err
		}
	case SettingLinkList:
		if err := validateLinkList(value); err != nil {
			return err
		}
	case SettingBoolean:
		if value != "0" && value != "1" {
			return errors.New("must be 0 or 1")
		}
	case SettingInteger, SettingPort:
		if (definition.Name == "E2E_VM_CPU" || definition.Name == "E2E_VM_MAX_CPU") && value == "auto" {
			return nil
		}
		if definition.Name == "SESSION_MEMORY_PERCENT" && value == "off" {
			return nil
		}
		number, err := strconv.Atoi(value)
		if err != nil {
			return errors.New("must be an integer")
		}
		if definition.Name == "VM_CPU_WEIGHT" && strconv.Itoa(number) != value {
			return errors.New("must be a canonical positive integer")
		}
		if (definition.Name == "SESSION_MEMORY_PERCENT" || definition.Name == "SESSION_SWAP_PERCENT") && strconv.Itoa(number) != value {
			return errors.New("must be an integer without sign or leading zeros")
		}
		if number < definition.Minimum ||
			(definition.Maximum != 0 && number > definition.Maximum) {
			return fmt.Errorf("must be in range %d..%d", definition.Minimum, definition.Maximum)
		}
	case SettingSize:
		if definition.Name == "E2E_DISK_BUDGET" && value == "0GiB" {
			return nil
		}
		if err := validateSize(value); err != nil {
			return err
		}
	case SettingName:
		if !domain.SafeName(value) {
			return errors.New("must be a safe lowercase name")
		}
	case SettingNameList:
		for _, name := range strings.Fields(value) {
			if !domain.SafeName(name) {
				return fmt.Errorf("contains unsafe name %q", name)
			}
		}
	case SettingAbsolutePath:
		if !filepath.IsAbs(value) {
			return errors.New("must be an absolute path")
		}
	case SettingRelativePath:
		clean := filepath.Clean(value)
		if value == "" || filepath.IsAbs(value) || clean == ".." ||
			strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return errors.New("must be a safe relative path")
		}
	case SettingImageReference:
		if value == "" || strings.HasPrefix(value, "-") ||
			strings.ContainsFunc(value, func(char rune) bool {
				return !strings.ContainsRune(
					"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._:/@+-", char,
				)
			}) {
			return errors.New("contains unsafe image-reference characters")
		}
	case SettingExecutable:
		if value == "" || strings.ContainsAny(value, "\x00\n\r\t ") {
			return errors.New("must be one executable name or path")
		}
	case SettingRegularFilePath:
		if value == "" || !filepath.IsAbs(value) {
			return errors.New("must be an absolute path")
		}
	case SettingSHA256:
		if len(value) != 64 || strings.ContainsFunc(value, func(char rune) bool {
			return (char < '0' || char > '9') && (char < 'a' || char > 'f')
		}) {
			return errors.New("must be a lowercase SHA-256 digest")
		}
	case SettingVersion:
		if value == "" || strings.HasPrefix(value, "-") ||
			strings.ContainsFunc(value, func(char rune) bool {
				return (char < '0' || char > '9') && char != '.' && char != '-' &&
					(char < 'a' || char > 'z')
			}) {
			return errors.New("must be a safe version")
		}
	default:
		return fmt.Errorf("has unsupported catalog type %q", definition.Type)
	}
	return nil
}

func validateSize(value string) error {
	raw := strings.TrimSuffix(value, "MiB")
	if raw == value {
		raw = strings.TrimSuffix(value, "GiB")
		if raw == value {
			return errors.New("must be a positive MiB or GiB value")
		}
	}
	number, err := strconv.Atoi(raw)
	if err != nil || number < 1 {
		return errors.New("must be a positive MiB or GiB value")
	}
	return nil
}

func validateMountList(value string) error {
	for _, entry := range strings.Fields(value) {
		parts := strings.Split(entry, ":")
		if len(parts) != 4 || !safeRelativeValue(parts[0]) ||
			!filepath.IsAbs(parts[1]) || filepath.Clean(parts[1]) != parts[1] ||
			(parts[2] != "ro" && parts[2] != "rw") {
			return fmt.Errorf("contains invalid mount entry %q", entry)
		}
		mode, err := strconv.ParseUint(parts[3], 8, 12)
		if err != nil || mode > 0o777 {
			return fmt.Errorf("contains invalid mount mode in %q", entry)
		}
	}
	return nil
}

func validateLinkList(value string) error {
	for _, entry := range strings.Fields(value) {
		parts := strings.Split(entry, ":")
		if (len(parts) != 2 && len(parts) != 3) ||
			!safeRelativeValue(parts[0]) || !filepath.IsAbs(parts[1]) ||
			filepath.Clean(parts[1]) != parts[1] ||
			(len(parts) == 3 && parts[2] != "file") {
			return fmt.Errorf("contains invalid persistent-link entry %q", entry)
		}
	}
	return nil
}

func safeRelativeValue(value string) bool {
	clean := filepath.Clean(value)
	return value != "" && !filepath.IsAbs(value) && clean == value &&
		clean != "." && clean != ".." &&
		!strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

func controlCharacter(value string, allowNewline bool) bool {
	return strings.ContainsFunc(value, func(char rune) bool {
		if allowNewline && char == '\n' {
			return false
		}
		return unicode.IsControl(char)
	})
}

func secretLike(name, value string) bool {
	upperName := strings.ToUpper(name)
	for _, marker := range []string{"PASSWORD", "PASSPHRASE", "PRIVATE_KEY", "ACCESS_TOKEN", "API_KEY", "SECRET"} {
		if strings.Contains(upperName, marker) {
			return true
		}
	}
	lower := strings.ToLower(value)
	for _, marker := range []string{
		"-----begin private key-----",
		"-----begin openssh private key-----",
		"password=",
		`"password":`,
		"passwd=",
		"access_token=",
		`"access_token":`,
		"api_key=",
		`"api_key":`,
		`"apikey":`,
		"client_secret=",
		`"client_secret":`,
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// ValidateSetting validates against the core settings alone. Operations use their loaded catalog.
func ValidateSetting(scope SettingScope, name, value string, syncable bool) error {
	return (Catalog{}).ValidateSetting(scope, name, value, syncable)
}

// CanonicalSettingValue returns the canonical value a deprecated alias reads as,
// and whether value was such an alias. Other values are returned unchanged.
func (settings Catalog) CanonicalSettingValue(name, value string) (string, bool) {
	definition, ok := settings.LookupSetting(CanonicalSettingName(name))
	if !ok {
		return value, false
	}
	if canonical, alias := definition.ValueAliases[value]; alias {
		return canonical, true
	}
	return value, false
}
func hostListener() definitionOption {
	return func(definition *SettingDefinition) { definition.HostListener = true }
}

// Clone returns an independent setting definition.
func (definition SettingDefinition) Clone() SettingDefinition {
	definition.Aliases = slices.Clone(definition.Aliases)
	definition.Scopes = slices.Clone(definition.Scopes)
	definition.Enum = slices.Clone(definition.Enum)
	definition.ValueAliases = maps.Clone(definition.ValueAliases)
	if definition.DefaultFrom != nil {
		value := *definition.DefaultFrom
		definition.DefaultFrom = &value
	}
	return definition
}
