package resource

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

type Definition struct {
	Profile            string
	Name               string
	Command            string
	Handler            string
	BringUp            string
	Shutdown           string
	Verbs              []string
	Title              string
	Proxy              *ProxyContract
	Dashboard          *DashboardContract
	Management         *ManagementContract
	Endpoint           *EndpointDefaults
	Bootstrap          bool
	Startup            bool
	ControllerSessions []string
	ContextEnvironment []string `json:",omitempty"`
	Readiness          string   `json:",omitempty"` // ReadinessV1: the handler answers the silent readiness verb.
	// PlanVerbs are the verbs whose handler prepares a v2 plan. Without a
	// PLAN_VERBS record they are the verbs that only mutate or destroy without
	// external-system impact; a record may add the link verb of the client.
	PlanVerbs []string `json:",omitempty"`
	// Kinds are the yard kinds the resource runs in; empty means every kind.
	Kinds   []domain.YardKind `json:",omitempty"`
	Client  *ClientContract   `json:",omitempty"`
	path    string
	actions []actionDeclaration
}

type EndpointDefaults struct {
	HostMode      string
	PreferredPort int
	// Optional lets bring-up run without an endpoint on an owner that has no
	// provider for HostMode. A provider that fails is still a refusal.
	Optional bool `json:",omitempty"`
}

// ClientContract describes how an application on another computer connects.
type ClientContract struct {
	Kind string
	// NameLimit is the longest machine name of an SSH machine client.
	NameLimit int `json:",omitempty"`
	// Verb issues the link of a pairing link client over a protected stream.
	Verb string `json:",omitempty"`
}

const (
	// ClientSSHMachine adds the yard as a named machine it reaches over SSH.
	ClientSSHMachine = "ssh-machine"
	// ClientPairingLink opens a link from the resource's own pairing.
	ClientPairingLink = "pairing-link"
)

// DashboardContract describes an HTTP endpoint that is useful to a person.
// It is deliberately separate from ProxyContract because an arbitrary TCP
// proxy does not imply a browser-safe URL.
type DashboardContract struct {
	Scheme      string
	HostSetting string
	PortSetting string
	Path        string
}

// ManagementContract describes a native application connection hint.
type ManagementContract struct {
	Application string
	HostSetting string
	PortSetting string
	User        string
}

// ProxyContract describes one profile-owned owner-host proxy. The resource handler
// still owns lifecycle and address validation; the typed metadata lets the global
// security checker distinguish that exact route from an arbitrary public proxy.
type ProxyContract struct {
	Profile               string
	Resource              string
	Device                string
	AdvertiseHostSetting  string
	HostPortSetting       string
	OwnerInterfaceSetting string
	Connect               string
	AddressPolicy         ProxyAddressPolicy
	OwnershipMetadata     bool
	// Withdraw is the command and verb that remove the route.
	Withdraw string
}

type ProxyAddressPolicy string

const (
	ProxyAddressTailscaleOnly       ProxyAddressPolicy = "tailscale-only"
	ProxyAddressLoopbackOrTailscale ProxyAddressPolicy = "loopback-or-tailscale"
	ProxyAddressOwnerIPv4UDP        ProxyAddressPolicy = "owner-ipv4-udp"
	ProxyAddressOwnerIPv4TCP        ProxyAddressPolicy = "owner-ipv4-tcp"
)

// ExplicitOwnerIPv4 accepts only a unicast interface address, including a
// private address used by an allocated test owner. The caller must prove that
// the address belongs to the configured owner interface.
func ExplicitOwnerIPv4(address netip.Addr) bool {
	return address.Is4() && address.IsGlobalUnicast() && !address.IsLoopback() &&
		!address.IsLinkLocalUnicast()
}

func (contract ProxyContract) OwnershipKey() string {
	return "user.subyard.resource." + contract.Device
}

// GuestUDPPort is the fixed guest-side port declared by a public UDP proxy.
func (contract ProxyContract) GuestUDPPort() (int, bool) {
	text, ok := strings.CutPrefix(contract.Connect, "udp:guest:")
	port, err := strconv.Atoi(text)
	return port, ok && err == nil && port >= 1 && port <= 65535 && strconv.Itoa(port) == text
}

// IsOwnerIPv4Ingress reports whether the contract declares an owner IPv4 NAT route.
func (contract ProxyContract) IsOwnerIPv4Ingress() bool {
	return contract.AddressPolicy == ProxyAddressOwnerIPv4UDP || contract.AddressPolicy == ProxyAddressOwnerIPv4TCP
}

// GuestEndpoint resolves the declared guest port; host-port follows the owner port.
func (contract ProxyContract) GuestEndpoint(hostPort int) (string, int, bool) {
	protocol := "udp"
	if contract.AddressPolicy == ProxyAddressOwnerIPv4TCP {
		protocol = "tcp"
	}
	text, ok := strings.CutPrefix(contract.Connect, protocol+":guest:")
	if !contract.IsOwnerIPv4Ingress() || !ok {
		return "", 0, false
	}
	if text == "host-port" {
		return protocol, hostPort, hostPort >= 1 && hostPort <= 65535
	}
	port, err := strconv.Atoi(text)
	return protocol, port, err == nil && port >= 1 && port <= 65535 && strconv.Itoa(port) == text
}

func (contract ProxyContract) OwnershipValue(device map[string]string) string {
	keys := make([]string, 0, len(device))
	for key := range device {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var record strings.Builder
	record.WriteString("v1\n")
	for _, key := range keys {
		fmt.Fprintf(&record, "%s=%s\n", key, device[key])
	}
	return fmt.Sprintf("v1:%x", sha256.Sum256([]byte(record.String())))
}

func (definition Definition) HandlerPath() string { return definition.path }

// EndpointAssigned reports whether both endpoint settings have a value.
func (definition Definition) EndpointAssigned(settings map[string]string) bool {
	return settings[definition.Proxy.AdvertiseHostSetting] != "" && settings[definition.Proxy.HostPortSetting] != ""
}

// SetEndpointState tells the handler of an optional endpoint in its environment
// whether the endpoint is assigned. Every caller that runs a verb uses it.
func (definition Definition) SetEndpointState(environment map[string]string) {
	if definition.Endpoint == nil || !definition.Endpoint.Optional {
		return
	}
	environment["SUBYARD_RESOURCE_ENDPOINT"] = "none"
	if definition.EndpointAssigned(environment) {
		environment["SUBYARD_RESOURCE_ENDPOINT"] = "assigned"
	}
}

func (definition Definition) RemotePolicy(verb string) domain.RemotePolicy {
	if slices.Contains(definition.ControllerSessions, verb) {
		return domain.RemoteOnController
	}
	return domain.RemoteOnOwner
}

type Registry struct {
	definitions       []Definition
	actionDefinitions []domain.ActionDefinition
	byCommand         map[string]int
	byName            map[string]int
}

type actionDeclaration struct {
	localID string
	verb    string
	action  domain.ActionID
}

type descriptorValues struct {
	singletons map[string]string
	actions    []string
}

func Load(root string) (Registry, error) {
	packages, err := profile.Packages(root)
	if err != nil {
		return Registry{}, err
	}
	return LoadFrom(packages)
}

// LoadFrom is Load over profile packages the same operation already walked.
func LoadFrom(packages []profile.Package) (Registry, error) {
	specs := []ResourceSpec{}
	bindings := []string{}
	for _, pkg := range packages {
		for _, source := range pkg.Resources {
			data, err := source.Read()
			if err != nil {
				return Registry{}, err
			}
			file := source.Path
			spec, err := parseResource(pkg.Name, strings.TrimSuffix(filepath.Base(file), ".res"), strings.NewReader(string(data)), file)
			if err != nil {
				return Registry{}, err
			}
			binding, err := resolveResourceHandler(pkg.Root, file, spec.definition)
			if err != nil {
				return Registry{}, err
			}
			bindings = append(bindings, binding)
			specs = append(specs, spec)
		}
	}
	registry, err := BuildRegistry(specs)
	if err != nil {
		return Registry{}, err
	}
	for i := range registry.definitions {
		registry.definitions[i].path = bindings[i]
	}
	return registry, nil
}

// ResourceSpec contains semantic resource and action contracts without a handler binding.
type ResourceSpec struct {
	definition Definition
	actions    []domain.ActionDefinition
	valid      bool
}

func cloneActionDefinitions(actions []domain.ActionDefinition) []domain.ActionDefinition {
	actions = slices.Clone(actions)
	for i := range actions {
		actions[i].Impacts = slices.Clone(actions[i].Impacts)
	}
	return actions
}

// BuildRegistry indexes validated specifications without resolving handlers.
func BuildRegistry(specs []ResourceSpec) (Registry, error) {
	registry := Registry{byCommand: make(map[string]int), byName: make(map[string]int)}
	qualifiedActions := make(map[domain.ActionID]struct{})
	proxyDevices := make(map[string]struct{})
	for _, spec := range specs {
		if !spec.valid {
			return Registry{}, fmt.Errorf("missing validated resource specification")
		}
		definition := cloneDefinition(spec.definition)
		actionDefinitions := cloneActionDefinitions(spec.actions)
		if _, duplicate := registry.byCommand[definition.Command]; duplicate {
			return Registry{}, fmt.Errorf("duplicate resource command %q", definition.Command)
		}
		if _, duplicate := registry.byName[definition.Name]; duplicate {
			return Registry{}, fmt.Errorf("duplicate resource name %q", definition.Name)
		}
		for _, action := range actionDefinitions {
			if _, duplicate := qualifiedActions[action.Action]; duplicate {
				return Registry{}, fmt.Errorf("duplicate qualified resource action %q", action.Action)
			}
			qualifiedActions[action.Action] = struct{}{}
		}
		if definition.Proxy != nil {
			if _, duplicate := proxyDevices[definition.Proxy.Device]; duplicate {
				return Registry{}, fmt.Errorf("duplicate resource proxy device %q", definition.Proxy.Device)
			}
			proxyDevices[definition.Proxy.Device] = struct{}{}
			definition.Proxy.Withdraw = definition.Command + " " + definition.Shutdown
		}
		index := len(registry.definitions)
		registry.byCommand[definition.Command] = index
		registry.byName[definition.Name] = index
		registry.definitions = append(registry.definitions, definition)
		registry.actionDefinitions = append(registry.actionDefinitions, actionDefinitions...)
	}
	return registry, nil
}

func (registry Registry) ProxyContracts(profiles []string) []ProxyContract {
	var contracts []ProxyContract
	for _, definition := range registry.definitions {
		if definition.Proxy == nil || !slices.Contains(profiles, definition.Profile) {
			continue
		}
		contracts = append(contracts, *definition.Proxy)
	}
	return contracts
}

func (registry Registry) Definitions() []Definition {
	definitions := make([]Definition, len(registry.definitions))
	for index, definition := range registry.definitions {
		definitions[index] = cloneDefinition(definition)
	}
	return definitions
}

func (registry Registry) ActionDefinitions() []domain.ActionDefinition {
	definitions := make([]domain.ActionDefinition, len(registry.actionDefinitions))
	for index, definition := range registry.actionDefinitions {
		definition.Impacts = slices.Clone(definition.Impacts)
		definitions[index] = definition
	}
	return definitions
}

func (registry Registry) Lookup(value string) (Definition, bool) {
	if index, ok := registry.byCommand[value]; ok {
		return cloneDefinition(registry.definitions[index]), true
	}
	if index, ok := registry.byName[value]; ok {
		return cloneDefinition(registry.definitions[index]), true
	}
	return Definition{}, false
}

func (registry Registry) LookupAction(resource, verb, localID string) (domain.ActionID, bool) {
	definition, ok := registry.definition(resource)
	if !ok {
		return "", false
	}
	for _, action := range definition.actions {
		if action.verb == verb && action.localID == localID {
			return action.action, true
		}
	}
	return "", false
}

// VerbReadOnly reports whether a known resource verb can produce only read
// actions. Unknown verbs and incomplete action metadata fail closed.
func (registry Registry) VerbReadOnly(resource, verb string) bool {
	definition, ok := registry.definition(resource)
	if !ok {
		return false
	}
	found := false
	for _, declaration := range definition.actions {
		if declaration.verb != verb {
			continue
		}
		found = true
		readOnly := false
		for _, action := range registry.actionDefinitions {
			if action.Action == declaration.action {
				readOnly = action.Effect == domain.ActionRead
				break
			}
		}
		if !readOnly {
			return false
		}
	}
	return found
}

func (registry Registry) definition(value string) (Definition, bool) {
	if index, ok := registry.byCommand[value]; ok {
		return registry.definitions[index], true
	}
	if index, ok := registry.byName[value]; ok {
		return registry.definitions[index], true
	}
	return Definition{}, false
}

func cloneDefinition(definition Definition) Definition {
	definition.Verbs = slices.Clone(definition.Verbs)
	definition.ControllerSessions = slices.Clone(definition.ControllerSessions)
	definition.ContextEnvironment = slices.Clone(definition.ContextEnvironment)
	definition.PlanVerbs = slices.Clone(definition.PlanVerbs)
	definition.Kinds = slices.Clone(definition.Kinds)
	definition.actions = slices.Clone(definition.actions)
	if definition.Client != nil {
		client := *definition.Client
		definition.Client = &client
	}
	if definition.Proxy != nil {
		proxy := *definition.Proxy
		definition.Proxy = &proxy
	}
	if definition.Management != nil {
		management := *definition.Management
		definition.Management = &management
	}
	if definition.Dashboard != nil {
		dashboard := *definition.Dashboard
		definition.Dashboard = &dashboard
	}
	if definition.Endpoint != nil {
		endpoint := *definition.Endpoint
		definition.Endpoint = &endpoint
	}
	return definition
}

// ParseResource validates descriptor syntax and semantics from a reader. It does
// not require a package directory or an executable handler.
func ParseResource(profile, name string, reader io.Reader) (ResourceSpec, error) {
	return parseResource(profile, name, reader, profile+"/resources/"+name+".res")
}
func parseResource(profile, name string, reader io.Reader, path string) (ResourceSpec, error) {
	if !domain.SafeName(profile) || !domain.SafeName(name) {
		return ResourceSpec{}, fmt.Errorf("invalid resource identity in %s", path)
	}
	values, err := readDescriptor(reader, path)
	if err != nil {
		return ResourceSpec{}, err
	}
	command := defaultValue(values.singletons["COMMAND"], name)
	bringUp := defaultValue(values.singletons["BRINGUP"], "up")
	shutdown := defaultValue(values.singletons["SHUTDOWN"], "down")
	handler := values.singletons["HANDLER"]
	title := values.singletons["TITLE"]
	proxy, err := parseProxyContract(profile, name, values.singletons["PROXY"], path)
	if err != nil {
		return ResourceSpec{}, err
	}
	dashboard, err := parseDashboardContract(values.singletons["DASHBOARD"], path)
	if err != nil {
		return ResourceSpec{}, err
	}
	management, err := parseManagementContract(values.singletons["MANAGEMENT"], path)
	if err != nil {
		return ResourceSpec{}, err
	}
	endpoint, err := parseEndpointDefaults(values.singletons["ENDPOINT_DEFAULTS"], path)
	if err != nil {
		return ResourceSpec{}, err
	}
	bootstrap, err := parseBootstrap(values.singletons["BOOTSTRAP"], path)
	if err != nil {
		return ResourceSpec{}, err
	}
	if (endpoint != nil || bootstrap) && proxy == nil {
		return ResourceSpec{}, fmt.Errorf("endpoint defaults and profile bootstrap require PROXY in %s", path)
	}
	if proxy != nil && proxy.IsOwnerIPv4Ingress() && bootstrap {
		return ResourceSpec{}, fmt.Errorf("public ingress requires an already initialized yard in %s", path)
	}
	startup := values.singletons["STARTUP"]
	if startup != "" && startup != "bringup" {
		return ResourceSpec{}, fmt.Errorf("invalid STARTUP record %q in %s", startup, path)
	}
	if startup != "" && (proxy == nil || proxy.AddressPolicy != ProxyAddressOwnerIPv4UDP || bootstrap) {
		return ResourceSpec{}, fmt.Errorf("startup requires a public UDP resource without bootstrap in %s", path)
	}
	if !domain.SafeName(command) || !domain.SafeName(bringUp) || !domain.SafeName(shutdown) ||
		handler == "" || title == "" || len(values.actions) == 0 {
		return ResourceSpec{}, fmt.Errorf("resource descriptor is incomplete: %s", path)
	}
	declarations := make([]actionDeclaration, 0, len(values.actions))
	actionDefinitions := make([]domain.ActionDefinition, 0, len(values.actions))
	verbs := make([]string, 0, len(values.actions))
	localIDs := make(map[string]struct{}, len(values.actions))
	for _, record := range values.actions {
		fields := strings.Fields(record)
		if len(fields) != 4 {
			return ResourceSpec{}, fmt.Errorf("invalid ACTION record %q in %s", record, path)
		}
		localID, verb, class, recoveryName := fields[0], fields[1], fields[2], fields[3]
		if !domain.SafeName(localID) || !domain.SafeName(verb) {
			return ResourceSpec{}, fmt.Errorf("invalid resource action %q in %s", record, path)
		}
		if _, duplicate := localIDs[localID]; duplicate {
			return ResourceSpec{}, fmt.Errorf("duplicate resource action local ID %q in %s", localID, path)
		}
		localIDs[localID] = struct{}{}
		effect, impacts, ok := assessmentClass(class)
		if !ok {
			return ResourceSpec{}, fmt.Errorf("unknown resource assessment class %q in %s", class, path)
		}
		recovery, ok := recoveryClass(recoveryName)
		if !ok {
			return ResourceSpec{}, fmt.Errorf("unknown resource recovery class %q in %s", recoveryName, path)
		}
		qualified := domain.ActionID("resource." + profile + "." + name + "." + localID)
		actionDefinition := domain.ActionDefinition{
			Action: qualified, Summary: title + ": " + localID, Effect: effect,
			Impacts: slices.Clone(impacts), Recovery: recovery,
		}
		if _, err := domain.NewActionRegistry([]domain.ActionDefinition{actionDefinition}); err != nil {
			return ResourceSpec{}, fmt.Errorf("invalid resource action %q in %s: %w", localID, path, err)
		}
		declarations = append(declarations, actionDeclaration{localID: localID, verb: verb, action: qualified})
		actionDefinitions = append(actionDefinitions, actionDefinition)
		if !slices.Contains(verbs, verb) {
			verbs = append(verbs, verb)
		}
	}
	if !slices.Contains(verbs, bringUp) || !slices.Contains(verbs, shutdown) {
		return ResourceSpec{}, fmt.Errorf("resource lifecycle verbs are missing in %s", path)
	}
	if bootstrap && !bootstrapAction(actionDefinitions, declarations, bringUp) {
		return ResourceSpec{}, fmt.Errorf("profile bootstrap bring-up must use bootstrap-change with recoverable mutation in %s", path)
	}
	if proxy != nil && proxy.IsOwnerIPv4Ingress() && !ingressLifecycleActions(actionDefinitions, declarations, bringUp, shutdown) {
		return ResourceSpec{}, fmt.Errorf("public ingress bring-up and shutdown must be mutations without external-system impact in %s", path)
	}
	if startup != "" && !startupAction(actionDefinitions, declarations, bringUp) {
		return ResourceSpec{}, fmt.Errorf("startup bring-up must use public-ingress-change with reversible mutation in %s", path)
	}
	controllerSessions := strings.Fields(values.singletons["CONTROLLER_SESSION"])
	for index, verb := range controllerSessions {
		if !slices.Contains(verbs, verb) || slices.Contains(controllerSessions[:index], verb) {
			return ResourceSpec{}, fmt.Errorf("invalid CONTROLLER_SESSION verb %q in %s", verb, path)
		}
		for actionIndex, declaration := range declarations {
			if declaration.verb == verb && actionDefinitions[actionIndex].Effect != domain.ActionSession {
				return ResourceSpec{}, fmt.Errorf("CONTROLLER_SESSION requires session actions in %s", path)
			}
		}
	}
	contextEnvironment := strings.Fields(values.singletons["CONTEXT_ENV"])
	if len(contextEnvironment) > 16 {
		return ResourceSpec{}, fmt.Errorf("too many CONTEXT_ENV names in %s", path)
	}
	for index, name := range contextEnvironment {
		if !contextEnvironmentName(name) || slices.Contains(contextEnvironment[:index], name) {
			return ResourceSpec{}, fmt.Errorf("invalid CONTEXT_ENV name in %s", path)
		}
	}
	readiness := values.singletons["READINESS"]
	if _, declared := values.singletons["READINESS"]; declared && readiness != ReadinessV1 {
		return ResourceSpec{}, fmt.Errorf("invalid READINESS record %q in %s", readiness, path)
	}
	client, err := parseClientContract(values.singletons, proxy, path)
	if err != nil {
		return ResourceSpec{}, err
	}
	linkVerb := ""
	if client != nil {
		linkVerb = client.Verb
	}
	planVerbs, err := parsePlanVerbs(values.singletons, actionDefinitions, declarations, verbs, linkVerb, path)
	if err != nil {
		return ResourceSpec{}, err
	}
	if proxy != nil && proxy.IsOwnerIPv4Ingress() && (!slices.Contains(planVerbs, bringUp) || !slices.Contains(planVerbs, shutdown)) {
		return ResourceSpec{}, fmt.Errorf("public ingress requires bring-up and shutdown in PLAN_VERBS in %s", path)
	}
	kinds, err := parseYardKinds(values.singletons, path)
	if err != nil {
		return ResourceSpec{}, err
	}
	if linkVerb != "" && !slices.Contains(planVerbs, linkVerb) {
		return ResourceSpec{}, fmt.Errorf("the link verb %q of CLIENT requires a v2 plan in PLAN_VERBS in %s", linkVerb, path)
	}
	profileRoot := filepath.Join("/", "profiles", profile)
	handlerPath := filepath.Clean(filepath.Join(profileRoot, handler))
	relative, err := filepath.Rel(profileRoot, handlerPath)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return ResourceSpec{}, fmt.Errorf("resource handler escapes profile: %s", path)
	}
	return ResourceSpec{definition: Definition{
		Profile: profile, Name: name, Command: command, Handler: handler,
		BringUp: bringUp, Shutdown: shutdown, Verbs: verbs, Title: title,
		Proxy: proxy, Dashboard: dashboard, Management: management, Endpoint: endpoint, Bootstrap: bootstrap, Startup: startup != "", ControllerSessions: controllerSessions, ContextEnvironment: contextEnvironment, Readiness: readiness,
		PlanVerbs: planVerbs, Kinds: kinds, Client: client, actions: declarations,
	}, actions: actionDefinitions, valid: true}, nil
}

// parsePlanVerbs returns the verbs with a v2 plan. A record may add bounded
// writes and leave out verbs whose handler has no v2 plan. Only linkVerb may
// have external-system impact, and only in a record.
func parsePlanVerbs(singletons map[string]string, actions []domain.ActionDefinition, declarations []actionDeclaration, verbs []string, linkVerb, path string) ([]string, error) {
	record, declared := singletons["PLAN_VERBS"]
	allowed := make([]string, 0, len(verbs))
	for _, verb := range verbs {
		fits := true
		for index, declaration := range declarations {
			if declaration.verb != verb {
				continue
			}
			effect := actions[index].Effect
			if effect != domain.ActionMutation && effect != domain.ActionDestruction && (!declared || effect != domain.ActionBoundedWrite) ||
				slices.Contains(actions[index].Impacts, domain.ImpactExternalSystem) && (!declared || verb != linkVerb) {
				fits = false
			}
		}
		if fits {
			allowed = append(allowed, verb)
		}
	}
	if !declared {
		return allowed, nil
	}
	if record == "none" {
		return nil, nil
	}
	names := strings.Fields(record)
	if len(names) == 0 {
		return nil, fmt.Errorf("empty PLAN_VERBS record in %s", path)
	}
	for index, verb := range names {
		if !slices.Contains(allowed, verb) || slices.Contains(names[:index], verb) {
			return nil, fmt.Errorf("invalid PLAN_VERBS verb %q in %s: it must be a declared verb that only writes, without external-system impact unless CLIENT names it", verb, path)
		}
	}
	return names, nil
}

func parseYardKinds(singletons map[string]string, path string) ([]domain.YardKind, error) {
	record, declared := singletons["YARD_KINDS"]
	if !declared {
		return nil, nil
	}
	var kinds []domain.YardKind
	for _, name := range strings.Fields(record) {
		kind := domain.YardKind(name)
		if kind != domain.YardContainer && kind != domain.YardVM || slices.Contains(kinds, kind) {
			return nil, fmt.Errorf("invalid YARD_KINDS record %q in %s", record, path)
		}
		kinds = append(kinds, kind)
	}
	if len(kinds) == 0 {
		return nil, fmt.Errorf("empty YARD_KINDS record in %s", path)
	}
	return kinds, nil
}

func parseClientContract(singletons map[string]string, proxy *ProxyContract, path string) (*ClientContract, error) {
	record, declared := singletons["CLIENT"]
	if !declared {
		return nil, nil
	}
	fields := strings.Fields(record)
	switch {
	case len(fields) == 2 && fields[0] == ClientSSHMachine:
		limit, err := strconv.Atoi(fields[1])
		if err == nil && limit >= 1 && limit <= 64 && strconv.Itoa(limit) == fields[1] {
			return &ClientContract{Kind: ClientSSHMachine, NameLimit: limit}, nil
		}
	case len(fields) != 0 && len(fields) <= 2 && fields[0] == ClientPairingLink:
		if proxy == nil || proxy.IsOwnerIPv4Ingress() {
			return nil, fmt.Errorf("a %s client requires a private PROXY in %s", ClientPairingLink, path)
		}
		return &ClientContract{Kind: ClientPairingLink, Verb: strings.Join(fields[1:], "")}, nil
	}
	return nil, fmt.Errorf("invalid CLIENT record %q in %s", record, path)
}

// Context is explicit nonsecret metadata, never process setup or route authority.
func contextEnvironmentName(name string) bool {
	if name == "" || len(name) > 64 || name[0] >= '0' && name[0] <= '9' || strings.IndexFunc(name, func(r rune) bool {
		return !(r == '_' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) >= 0 {
		return false
	}
	for _, prefix := range []string{"LD_", "DYLD_", "PYTHON", "PERL", "RUBY", "NODE_", "BASH", "LC_", "SSH_",
		"YARD_", "INCUS_", "DEV_", "SUBYARD_RESOURCE_", "SUBYARD_ENGINE_", "SUBYARD_CONFIG_", "SUBYARD_INSTALLATION_",
		"SUBYARD_DISPATCH", "SUBYARD_OPERATOR_", "SUBYARD_STATE_", "SUBYARD_PREPARED_", "SUBYARD_NATIVE_", "SUBYARD_SUDO_",
		"SUBYARD_ELEVATED", "SUBYARD_POWER_", "SUBYARD_KEYS_", "SUBYARD_TEARDOWN_", "SUBYARD_PROFILE_", "SUBYARD_TEST_VMS_"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return !slices.Contains([]string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "COLORTERM", "DISPLAY",
		"WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XAUTHORITY", "IFS", "ENV", "SHELLOPTS",
		"CDPATH", "GLOBIGNORE", "LANG", "LANGUAGE", "TZ", "PWD", "OLDPWD", "SHLVL", "_", "SUBYARD_HOME", "SUBYARD_YARD",
		"GCONV_PATH", "GLIBC_TUNABLES", "LOCPATH", "NLSPATH", "JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS"}, name)
}

func resolveResourceHandler(profileRoot, path string, definition Definition) (string, error) {
	handlerPath := filepath.Clean(filepath.Join(profileRoot, definition.Handler))
	relative, err := filepath.Rel(profileRoot, handlerPath)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("resource handler escapes profile: %s", path)
	}
	info, err := os.Lstat(handlerPath)
	if err != nil {
		return "", fmt.Errorf("inspect resource handler %s: %w", handlerPath, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("resource handler is not an executable regular file: %s", handlerPath)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return "", fmt.Errorf("resource handler must have one link: %s", handlerPath)
	}
	resolvedProfileRoot, err := filepath.EvalSymlinks(profileRoot)
	if err != nil {
		return "", fmt.Errorf("resolve resource profile %s: %w", profileRoot, err)
	}
	resolvedHandlerPath, err := filepath.EvalSymlinks(handlerPath)
	if err != nil {
		return "", fmt.Errorf("resolve resource handler %s: %w", handlerPath, err)
	}
	resolvedRelative, err := filepath.Rel(resolvedProfileRoot, resolvedHandlerPath)
	if err != nil || resolvedRelative == ".." || strings.HasPrefix(resolvedRelative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("resource handler escapes resolved profile: %s", path)
	}
	// Keep retained repository descriptors in the binding after resolving the
	// handler's permitted in-profile intermediate links.
	return filepath.Join(profileRoot, resolvedRelative), nil
}

func parseEndpointDefaults(record, path string) (*EndpointDefaults, error) {
	if record == "" {
		return nil, nil
	}
	fields := strings.Fields(record)
	optional := len(fields) == 3 && fields[2] == "optional"
	if len(fields) != 2 && !optional || fields[0] != "tailscale-self" {
		return nil, fmt.Errorf("invalid ENDPOINT_DEFAULTS record %q in %s", record, path)
	}
	port, err := strconv.Atoi(fields[1])
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != fields[1] {
		return nil, fmt.Errorf("invalid ENDPOINT_DEFAULTS record %q in %s", record, path)
	}
	return &EndpointDefaults{HostMode: fields[0], PreferredPort: port, Optional: optional}, nil
}

func parseBootstrap(record, path string) (bool, error) {
	switch record {
	case "":
		return false, nil
	case "profile":
		return true, nil
	default:
		return false, fmt.Errorf("invalid BOOTSTRAP record %q in %s", record, path)
	}
}

func bootstrapAction(
	definitions []domain.ActionDefinition,
	declarations []actionDeclaration,
	bringUp string,
) bool {
	required := []domain.ActionImpact{
		domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactHostOS,
		domain.ImpactLocalMetadata, domain.ImpactPersistentData, domain.ImpactSecurity,
		domain.ImpactTrust, domain.ImpactYardRuntime,
	}
	var action domain.ActionID
	for _, declaration := range declarations {
		if declaration.verb == bringUp {
			action = declaration.action
			break
		}
	}
	for _, definition := range definitions {
		if definition.Action != action {
			continue
		}
		if definition.Effect != domain.ActionMutation || definition.Recovery == domain.RecoveryNotNeeded ||
			definition.Recovery == domain.RecoveryIrreversible {
			return false
		}
		for _, impact := range required {
			if !slices.Contains(definition.Impacts, impact) {
				return false
			}
		}
		return true
	}
	return false
}

// Public ingress changes only through the exact prepared resource path, which
// admits only mutations and destructions without external-system impact.
func ingressLifecycleActions(definitions []domain.ActionDefinition, declarations []actionDeclaration, bringUp, shutdown string) bool {
	for index, declaration := range declarations {
		if declaration.verb != bringUp && declaration.verb != shutdown {
			continue
		}
		definition := definitions[index]
		if (definition.Effect != domain.ActionMutation && definition.Effect != domain.ActionDestruction) ||
			slices.Contains(definition.Impacts, domain.ImpactExternalSystem) {
			return false
		}
	}
	return true
}

func startupAction(definitions []domain.ActionDefinition, declarations []actionDeclaration, bringUp string) bool {
	found := false
	for _, declaration := range declarations {
		if declaration.verb != bringUp {
			continue
		}
		found = true
		valid := false
		for _, definition := range definitions {
			if definition.Action != declaration.action {
				continue
			}
			valid = definition.Effect == domain.ActionMutation && definition.Recovery == domain.RecoveryReversible &&
				slices.Contains(definition.Impacts, domain.ImpactHostNetwork) &&
				slices.Contains(definition.Impacts, domain.ImpactHostIncus) &&
				slices.Contains(definition.Impacts, domain.ImpactSecurity)
			break
		}
		if !valid {
			return false
		}
	}
	return found
}

func safeManagementApplication(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') && !(character >= 'A' && character <= 'Z') &&
			!(character >= '0' && character <= '9') && character != '-' && character != '_' && character != '.' {
			return false
		}
	}
	return value[0] != '-' && value[0] != '.'
}

func parseManagementContract(record, path string) (*ManagementContract, error) {
	if record == "" {
		return nil, nil
	}
	fields := strings.Fields(record)
	if len(fields) != 4 || len(fields[0]) > 64 || !safeManagementApplication(fields[0]) || containsProtectedMaterial(record) ||
		!safeSettingName(fields[1]) || !safeSettingName(fields[2]) || !domain.SafeName(fields[3]) || len(fields[3]) > 32 {
		return nil, fmt.Errorf("invalid MANAGEMENT record in %s", path)
	}
	return &ManagementContract{Application: fields[0], HostSetting: fields[1], PortSetting: fields[2], User: fields[3]}, nil
}

func parseDashboardContract(record, path string) (*DashboardContract, error) {
	if record == "" {
		return nil, nil
	}
	fields := strings.Fields(record)
	if len(fields) != 4 {
		return nil, fmt.Errorf("invalid DASHBOARD record %q in %s", record, path)
	}
	scheme, hostSetting, portSetting, dashboardPath := fields[0], fields[1], fields[2], fields[3]
	if (scheme != "http" && scheme != "https") || !safeSettingName(hostSetting) ||
		!safeSettingName(portSetting) || !strings.HasPrefix(dashboardPath, "/") ||
		strings.HasPrefix(dashboardPath, "//") || strings.ContainsAny(dashboardPath, "?#") {
		return nil, fmt.Errorf("invalid DASHBOARD record %q in %s", record, path)
	}
	return &DashboardContract{
		Scheme: scheme, HostSetting: hostSetting, PortSetting: portSetting, Path: dashboardPath,
	}, nil
}

func parseProxyContract(profile, resourceName, record, path string) (*ProxyContract, error) {
	if record == "" {
		return nil, nil
	}
	fields := strings.Fields(record)
	if len(fields) == 7 && (fields[6] == string(ProxyAddressOwnerIPv4UDP) || fields[6] == string(ProxyAddressOwnerIPv4TCP)) {
		device, advertiseSetting, portSetting, interfaceSetting, connect := fields[0], fields[1], fields[2], fields[3], fields[4]
		contract := ProxyContract{Connect: connect, AddressPolicy: ProxyAddressPolicy(fields[6])}
		if !domain.SafeName(device) || !safeSettingName(advertiseSetting) || !safeSettingName(portSetting) ||
			!safeSettingName(interfaceSetting) || fields[5] != "owner-metadata-v1" {
			return nil, fmt.Errorf("invalid owner IPv4 PROXY record %q in %s", record, path)
		}
		if _, _, valid := contract.GuestEndpoint(1); !valid {
			return nil, fmt.Errorf("invalid owner IPv4 PROXY record %q in %s", record, path)
		}
		return &ProxyContract{
			Profile: profile, Resource: resourceName, Device: device,
			AdvertiseHostSetting: advertiseSetting, HostPortSetting: portSetting,
			OwnerInterfaceSetting: interfaceSetting, Connect: connect,
			AddressPolicy: contract.AddressPolicy, OwnershipMetadata: true,
		}, nil
	}
	if len(fields) < 5 || len(fields) > 6 {
		return nil, fmt.Errorf("invalid PROXY record %q in %s", record, path)
	}
	device, advertiseSetting, portSetting, connect := fields[0], fields[1], fields[2], fields[3]
	ownershipMetadata := false
	var addressPolicy ProxyAddressPolicy
	for _, option := range fields[4:] {
		switch ProxyAddressPolicy(option) {
		case ProxyAddressTailscaleOnly, ProxyAddressLoopbackOrTailscale:
			if addressPolicy != "" {
				return nil, fmt.Errorf("duplicate PROXY address policy in %s", path)
			}
			addressPolicy = ProxyAddressPolicy(option)
		case "owner-metadata-v1":
			if ownershipMetadata {
				return nil, fmt.Errorf("duplicate PROXY ownership mode in %s", path)
			}
			ownershipMetadata = true
		default:
			return nil, fmt.Errorf("invalid PROXY option %q in %s", option, path)
		}
	}
	if addressPolicy == "" {
		return nil, fmt.Errorf("PROXY address policy is required in %s", path)
	}
	if !domain.SafeName(device) || !safeSettingName(advertiseSetting) || !safeSettingName(portSetting) {
		return nil, fmt.Errorf("invalid PROXY identity %q in %s", record, path)
	}
	portText, ok := strings.CutPrefix(connect, "tcp:127.0.0.1:")
	port, err := strconv.Atoi(portText)
	if !ok || err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portText {
		return nil, fmt.Errorf("PROXY connect must be exact tcp loopback in %s: %s", path, connect)
	}
	return &ProxyContract{
		Profile: profile, Resource: resourceName, Device: device,
		AdvertiseHostSetting: advertiseSetting, HostPortSetting: portSetting, Connect: connect,
		AddressPolicy: addressPolicy, OwnershipMetadata: ownershipMetadata,
	}, nil
}

func safeSettingName(value string) bool {
	if value == "" || value[0] < 'A' || value[0] > 'Z' {
		return false
	}
	for _, character := range value {
		if (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9') || character == '_' {
			continue
		}
		return false
	}
	return true
}

func assessmentClass(value string) (domain.ActionEffect, []domain.ActionImpact, bool) {
	switch value {
	case "read-only":
		return domain.ActionRead, nil, true
	case "session":
		return domain.ActionSession, nil, true
	case "bounded-write":
		return domain.ActionBoundedWrite, nil, true
	case "yard-change":
		return domain.ActionMutation, []domain.ActionImpact{domain.ImpactYardRuntime}, true
	case "host-change":
		return domain.ActionMutation, []domain.ActionImpact{domain.ImpactHostOS}, true
	case "external-change":
		return domain.ActionMutation, []domain.ActionImpact{domain.ImpactExternalSystem}, true
	case "security-change":
		return domain.ActionMutation, []domain.ActionImpact{domain.ImpactAccess, domain.ImpactSecurity, domain.ImpactTrust}, true
	case "public-ingress-change":
		return domain.ActionMutation, []domain.ActionImpact{
			domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork,
			domain.ImpactSecurity, domain.ImpactSharedWorkload, domain.ImpactTrust,
		}, true
	case "shared-workload-change":
		return domain.ActionMutation, []domain.ActionImpact{domain.ImpactSharedWorkload}, true
	case "bootstrap-change":
		return domain.ActionMutation, []domain.ActionImpact{
			domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactHostOS,
			domain.ImpactLocalMetadata, domain.ImpactPersistentData, domain.ImpactSecurity,
			domain.ImpactTrust, domain.ImpactYardRuntime,
		}, true
	case "runtime-destruction":
		return domain.ActionDestruction, []domain.ActionImpact{domain.ImpactYardRuntime}, true
	case "persistent-data-destruction":
		return domain.ActionDestruction, []domain.ActionImpact{domain.ImpactPersistentData}, true
	default:
		return "", nil, false
	}
}

func recoveryClass(value string) (domain.RecoveryClass, bool) {
	switch domain.RecoveryClass(value) {
	case domain.RecoveryNotNeeded, domain.RecoveryReversible, domain.RecoveryRecreatable, domain.RecoveryIrreversible:
		return domain.RecoveryClass(value), true
	default:
		return "", false
	}
}

func readDescriptor(reader io.Reader, path string) (descriptorValues, error) {
	allowed := map[string]struct{}{
		"COMMAND": {}, "HANDLER": {}, "TITLE": {}, "ACTION": {}, "BRINGUP": {}, "SHUTDOWN": {},
		"PROXY": {}, "DASHBOARD": {}, "MANAGEMENT": {}, "ENDPOINT_DEFAULTS": {}, "BOOTSTRAP": {}, "STARTUP": {}, "CONTROLLER_SESSION": {}, "CONTEXT_ENV": {}, "READINESS": {},
		"PLAN_VERBS": {}, "YARD_KINDS": {}, "CLIENT": {},
	}
	values := descriptorValues{singletons: make(map[string]string)}
	scanner := bufio.NewScanner(reader)
	line := 0
	for scanner.Scan() {
		line++
		record := strings.TrimSpace(scanner.Text())
		if record == "" || strings.HasPrefix(record, "#") {
			continue
		}
		name, value, ok := strings.Cut(record, "=")
		if !ok {
			return descriptorValues{}, fmt.Errorf("%s:%d: descriptor assignments only", path, line)
		}
		if _, ok := allowed[name]; !ok {
			return descriptorValues{}, fmt.Errorf("%s:%d: unknown descriptor field %q", path, line, name)
		}
		if _, duplicate := values.singletons[name]; duplicate && name != "ACTION" {
			return descriptorValues{}, fmt.Errorf("%s:%d: duplicate descriptor field %q", path, line, name)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') ||
			(value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
		if strings.Contains(value, "$(") || strings.ContainsRune(value, '`') || strings.ContainsRune(value, 0) {
			return descriptorValues{}, fmt.Errorf("%s:%d: unsafe descriptor value", path, line)
		}
		if name == "ACTION" {
			values.actions = append(values.actions, value)
		} else {
			values.singletons[name] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return descriptorValues{}, err
	}
	return values, nil
}

func defaultValue(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// EndpointSettingNames is the finite compiled vocabulary for resource proxies.
// It carries no selection or mutation authority.
func (registry Registry) EndpointSettingNames() []string {
	names := []string{}
	for _, definition := range registry.Definitions() {
		if proxy := definition.Proxy; proxy != nil && proxy.OwnershipMetadata && !proxy.IsOwnerIPv4Ingress() {
			names = append(names, proxy.AdvertiseHostSetting, proxy.HostPortSetting)
		}
	}
	sort.Strings(names)
	return slices.Compact(names)
}
