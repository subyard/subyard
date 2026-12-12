package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// ProfileProvisionScope is metadata on the existing environment profile, not a
// second registry. Dedicated hooks require the corresponding exclusive yard role.
func ProfileProvisionScope(configDir, name string) (string, error) {
	declaration, err := profileDeclaration(configDir, name)
	return declaration.scope, err
}

type profileConstraintDeclaration struct {
	scope              string
	requiresHostAccess bool
	peers              []ProfilePeer
	serviceRoutes      []string
	egressServices     []ProfileEgressService
}

// ProfileEgressService is a host or LAN service that each yard selecting a
// profile may reach under yard isolation: Destination is "gateway", the
// host's bridge gateway address, or a canonical IPv4 prefix beyond the host.
type ProfileEgressService struct {
	Protocol    string
	Port        int
	Destination string
}

// ProfileEgressServices reads the YARD_EGRESS_SERVICES declaration of a
// profile, entries of the form tcp/PORT@gateway or udp/PORT@IPV4[/BITS].
func ProfileEgressServices(configDir, name string) ([]ProfileEgressService, error) {
	declaration, err := profileDeclaration(configDir, name)
	return declaration.egressServices, err
}

func parseProfileEgressServices(value string) ([]ProfileEgressService, bool) {
	var services []ProfileEgressService
	for _, entry := range strings.Fields(value) {
		port, destination, found := strings.Cut(entry, "@")
		protocol, number, slash := strings.Cut(port, "/")
		parsed, err := strconv.Atoi(number)
		if !found || !slash || (protocol != "tcp" && protocol != "udp") ||
			err != nil || parsed < 1 || parsed > 65535 || strconv.Itoa(parsed) != number {
			return nil, false
		}
		if destination != "gateway" {
			prefix, err := netip.ParsePrefix(destination)
			if address, addressErr := netip.ParseAddr(destination); addressErr == nil {
				prefix, err = address.Prefix(32)
			}
			// Only a canonical IPv4 network narrower than the whole Internet.
			if err != nil || !prefix.Addr().Is4() || prefix.Bits() < 8 || prefix.Masked() != prefix ||
				(prefix.String() != destination && prefix.Addr().String() != destination) {
				return nil, false
			}
			destination = prefix.String()
		}
		services = append(services, ProfileEgressService{Protocol: protocol, Port: parsed, Destination: destination})
	}
	return services, true
}

// ProfileServiceRoutes reads the SERVICE_ROUTES declaration of a profile: the
// infrastructure services whose read-only route registry each yard selecting
// it mounts.
func ProfileServiceRoutes(configDir, name string) ([]string, error) {
	declaration, err := profileDeclaration(configDir, name)
	return declaration.serviceRoutes, err
}

// ProfilePeer is a network pair that a profile declares from each yard
// selecting it to each yard registered for the named infrastructure service.
type ProfilePeer struct {
	Protocol string
	Port     int
	Service  string
}

// ProfilePeers reads the YARD_PEERS declaration of a profile, entries of the
// form tcp/PORT@service:ID or udp/PORT@service:ID.
func ProfilePeers(configDir, name string) ([]ProfilePeer, error) {
	declaration, err := profileDeclaration(configDir, name)
	return declaration.peers, err
}

func parseProfilePeers(value string) ([]ProfilePeer, bool) {
	var peers []ProfilePeer
	for _, entry := range strings.Fields(value) {
		port, target, found := strings.Cut(entry, "@")
		protocol, number, slash := strings.Cut(port, "/")
		service, isService := strings.CutPrefix(target, "service:")
		parsed, err := strconv.Atoi(number)
		if !found || !slash || !isService || !domain.SafeName(service) || (protocol != "tcp" && protocol != "udp") ||
			err != nil || parsed < 1 || parsed > 65535 || strconv.Itoa(parsed) != number {
			return nil, false
		}
		peers = append(peers, ProfilePeer{Protocol: protocol, Port: parsed, Service: service})
	}
	return peers, true
}

// profileDeclaration reads a profile's shipped placement metadata from profile.conf.
func profileDeclaration(configDir, name string) (profileConstraintDeclaration, error) {
	declaration := profileConstraintDeclaration{scope: "shared"}
	if !domain.SafeName(name) {
		return declaration, fmt.Errorf("%w %q", domain.NewConfigRefusal(domain.ConfigProfileNameInvalid), name)
	}
	pkg, err := profile.ResolvePackageInConfig(configDir, name)
	if errors.Is(err, os.ErrNotExist) {
		return declaration, nil
	}
	if err != nil {
		return declaration, err
	}
	values, err := ProfileValues(pkg.Config, nil)
	if err != nil {
		return declaration, err
	}
	var problems []error
	switch values["PROVISION_SCOPE"] {
	case "", "shared":
	case "dedicated":
		declaration.scope = "dedicated"
	default:
		problems = append(problems, namedRefusal(domain.ConfigProfileUnsupportedScope, domain.ConfigProfileName, name))
	}
	// A profile whose runtime needs an owner-host route declares it, so a yard role
	// without host access refuses the selection instead of provisioning a dead client.
	switch values["REQUIRES_HOST_ACCESS"] {
	case "", "0":
	case "1":
		declaration.requiresHostAccess = true
	default:
		problems = append(problems, namedRefusal(domain.ConfigProfileUnsupportedHostAccess, domain.ConfigProfileName, name))
	}
	var valid bool
	if declaration.peers, valid = parseProfilePeers(values["YARD_PEERS"]); !valid {
		problems = append(problems, namedRefusal(domain.ConfigProfileUnsupportedPeers, domain.ConfigProfileName, name))
	}
	if declaration.egressServices, valid = parseProfileEgressServices(values["YARD_EGRESS_SERVICES"]); !valid {
		problems = append(problems, namedRefusal(domain.ConfigProfileUnsupportedEgressServices, domain.ConfigProfileName, name))
	}
	for _, service := range strings.Fields(values["SERVICE_ROUTES"]) {
		if !domain.SafeName(service) {
			problems = append(problems, namedRefusal(domain.ConfigProfileUnsupportedRoutes, domain.ConfigProfileName, name))
			break
		}
		declaration.serviceRoutes = append(declaration.serviceRoutes, service)
	}
	return declaration, domain.CollectRefusals(problems...)
}

// namedRefusal types a refusal when its name validates; otherwise the same text
// stays unclassified, so an operation boundary does not render the value.
func namedRefusal(code domain.ConfigRefusalCode, validate func(string) (domain.ConfigName, bool), value string) error {
	if name, ok := validate(value); ok {
		return domain.NewConfigRefusal(code, name)
	}
	return domain.UnclassifiedConfigRefusal(code, value)
}

// validateProfileConstraints returns every role and profile placement refusal;
// prior lists refusals found earlier in the same load.
func validateProfileConstraints(configDir, yard string, values environment, prior ...error) error {
	return domain.CollectRefusals(append(slices.Clone(prior), refusalCauses(checkProfileConstraints(configDir, yard, values, func(...string) bool { return true }, true))...)...)
}

func checkProfileConstraints(configDir, yard string, values environment, available func(...string) bool, profilesAvailable bool) error {
	var refusals []error
	if required := values["REQUIRED_YARD_KIND"]; available("REQUIRED_YARD_KIND", "YARD_KIND") && required != "" && values["YARD_KIND"] != required {
		refusals = append(refusals, namedRefusal(domain.ConfigRoleRequiresYardKind, domain.ConfigYardKindName, required))
	}
	exclusive := values["EXCLUSIVE_ENVIRONMENT_PROFILE"]
	if available("EXCLUSIVE_ENVIRONMENT_PROFILE") && exclusive != "" && yard == "default" {
		refusals = append(refusals, domain.NewConfigRefusal(domain.ConfigExclusiveRequiresNamedYard))
	}
	noHostAccess := available("ALLOWS_HOST_ACCESS") && values["ALLOWS_HOST_ACCESS"] == "false"
	var profiles []string
	if profilesAvailable {
		profiles = strings.Fields(values["ENVIRONMENT_PROFILES"])
	}
	for _, profile := range profiles {
		if available("EXCLUSIVE_ENVIRONMENT_PROFILE") && exclusive != "" && profile != exclusive {
			refusals = append(refusals, namedRefusal(domain.ConfigRolePermitsOnlyProfile, domain.ConfigProfileName, exclusive))
		}
		declaration, err := profileDeclaration(configDir, profile)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		if declaration.scope == "dedicated" && available("EXCLUSIVE_ENVIRONMENT_PROFILE") && exclusive != profile {
			refusals = append(refusals, namedRefusal(domain.ConfigProfileRequiresDedicatedPreset, domain.ConfigProfileName, profile))
		}
		if declaration.requiresHostAccess && noHostAccess {
			refusals = append(refusals, namedRefusal(domain.ConfigProfileRequiresHostAccess, domain.ConfigProfileName, profile))
		}
	}
	if noHostAccess {
		for _, name := range []string{
			"HOST_MOUNTS", "HOST_LINKS", "YARD_CAPABILITIES",
		} {
			if available(name) && strings.TrimSpace(values[name]) != "" {
				refusals = append(refusals, namedRefusal(domain.ConfigRoleForbidsSetting, domain.ConfigSettingName, name))
			}
		}
		for _, name := range []string{"FORWARD_SSH_AGENT", "NESTED_E2E_VMS"} {
			if value := values[name]; available(name) && value != "" && value != "0" {
				refusals = append(refusals, namedRefusal(domain.ConfigRoleRequiresDisabled, domain.ConfigSettingName, name))
			}
		}
	}
	vmFeatures := (available("VM_FREE_PAGE_REPORTING") && values["VM_FREE_PAGE_REPORTING"] == "1") ||
		(available("VM_PIN_IPV4") && values["VM_PIN_IPV4"] == "1") ||
		(available("SRV_VOLUME_TYPE") && values["SRV_VOLUME_TYPE"] == "block") ||
		(available("VM_CPU_WEIGHT") && values["VM_CPU_WEIGHT"] != "")
	if vmFeatures && available("YARD_KIND") && values["YARD_KIND"] != "vm" {
		refusals = append(refusals, domain.NewConfigRefusal(domain.ConfigVMFeaturesRequireVM))
	}
	if available("SRV_VOLUME_TYPE", "SRV_VOLUME_SIZE") && values["SRV_VOLUME_TYPE"] == "block" && values["SRV_VOLUME_SIZE"] == "" {
		refusals = append(refusals, domain.NewConfigRefusal(domain.ConfigBlockStorageRequiresSize))
	}
	return domain.CollectRefusals(refusals...)
}

// WithEnvironmentProfiles validates a planned selection without writing settings.
func WithEnvironmentProfiles(loaded Loaded, profiles []string) (Loaded, error) {
	loaded.Environment = cloneEnvironment(loaded.Environment)
	loaded.Environment["ENVIRONMENT_PROFILES"] = strings.Join(profiles, " ")
	if err := validateProfileConstraints(loaded.Context.Paths.ConfigDir, loaded.Context.YardName, loaded.Environment); err != nil {
		return Loaded{}, err
	}
	selection, err := resolveEnvironmentProfiles(loaded.Context.Paths.ConfigDir, loaded.Context.YardName, loaded.Environment, loaded.Catalog)
	if err != nil {
		return Loaded{}, err
	}
	loaded.EnvironmentProfiles = selection
	loaded.Environment["ENVIRONMENT_PROFILES"] = strings.Join(selection.Effective, " ")
	if err := validateHostListenerCollisions(loaded.Environment, loaded.Catalog); err != nil {
		return Loaded{}, err
	}
	return loaded, nil
}
