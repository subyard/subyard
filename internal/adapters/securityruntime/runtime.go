package securityruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerroute"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/previewroute"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
)

var ErrContract = errors.New("security contract failed")

type Runtime struct {
	RepositoryRoot       string
	Environment          map[string]string
	Yard                 domain.Context
	Incus                ports.Incus
	Stdout               io.Writer
	Stderr               io.Writer
	State                func(context.Context, Runtime) (ports.ReconcileState, bool, error)
	ProxyContracts       []resource.ProxyContract
	Integrations         []profile.IntegrationDefinition
	ResolveOwnerAddress  func(context.Context, string) (string, error)
	OwnerIPv4OnInterface func(string, string) bool
	// Network audits the yard network policy of this yard: failures and
	// warnings. It runs only when Incus is reachable.
	Network func(context.Context) (failures, warnings []string)
}

type finding struct {
	level   string
	message string
}

func (runtime Runtime) CheckSecurity(
	ctx context.Context,
	requireLive bool,
	quiet bool,
) (string, error) {
	verdict, _, err := runtime.CheckSecurityFailures(ctx, requireLive, quiet)
	return verdict, err
}

// CheckSecurityFailures runs CheckSecurity and also returns the message of
// each failure it reported.
func (runtime Runtime) CheckSecurityFailures(
	ctx context.Context,
	requireLive bool,
	quiet bool,
) (string, []string, error) {
	findings := runtime.staticFindings()
	findings = append(findings, runtime.sshAgentFindings(ctx)...)
	state, live, reachable, err := runtime.liveState(ctx)
	// The network audit reads Incus: a static-only check, without Incus,
	// skips it.
	audited := runtime.Network != nil && reachable
	if audited {
		failures, warnings := runtime.Network(ctx)
		for _, message := range failures {
			findings = append(findings, finding{"fail", message})
		}
		for _, message := range warnings {
			findings = append(findings, finding{"warn", message})
		}
	}
	if err != nil {
		// The findings collected so far do not depend on the live state.
		render(runtime.Stdout, runtime.Stderr, findings, quiet)
		return "FAIL", failureMessages(findings), err
	}
	if !live {
		if requireLive {
			findings = append(findings, finding{"fail",
				fmt.Sprintf("live Incus project %q is not reachable", runtime.Yard.IncusProject)})
		}
		if reachable {
			message := fmt.Sprintf("live Incus project %q not found; the yard contract was checked statically only", runtime.Yard.IncusProject)
			if audited {
				message += "; the host network policy was checked"
			}
			findings = append(findings, finding{"warn", message})
		} else {
			findings = append(findings, finding{"warn", "live Incus state unavailable; static contract checked only"})
		}
	} else {
		findings = append(findings, runtime.liveFindings(ctx, state, requireLive)...)
	}
	failures, warnings := render(runtime.Stdout, runtime.Stderr, findings, quiet)
	if failures != 0 {
		return "FAIL", failureMessages(findings), fmt.Errorf("%w: %d failure(s), %d warning(s)",
			ErrContract, failures, warnings)
	}
	if !quiet {
		fmt.Fprintf(writer(runtime.Stdout), "Subyard security contract passed (%d warning(s))\n", warnings)
	}
	if live {
		return "live", nil, nil
	}
	return "static-only", nil, nil
}

func failureMessages(findings []finding) []string {
	var result []string
	for _, item := range findings {
		if item.level == "fail" {
			result = append(result, item.message)
		}
	}
	return result
}

func (runtime Runtime) staticFindings() []finding {
	var result []finding
	for _, entry := range strings.Fields(runtime.Environment["HOST_MOUNTS"]) {
		result = append(result, mountFindings("HOST_MOUNTS", entry)...)
	}
	var packages []profile.Package
	var err error
	if configured := runtime.Environment["SUBYARD_PROFILES_DIR"]; configured != "" {
		packages, err = profile.PackagesIn(configured)
	} else {
		packages, err = profile.Packages(runtime.RepositoryRoot)
	}
	if err != nil {
		result = append(result, finding{"fail", "read profiles: " + err.Error()})
	}
	for _, pkg := range packages {
		if pkg.Config == nil {
			continue
		}
		values, err := config.ProfileValues(pkg.Config, nil)
		if err != nil {
			result = append(result, finding{"fail", fmt.Sprintf("read profile %s: %v", pkg.Name, err)})
			continue
		}
		for _, value := range strings.Fields(values["YARD_MOUNTS"]) {
			result = append(result, mountFindings(pkg.Name+" YARD_MOUNTS", value)...)
		}
		for _, value := range strings.Fields(values["CACHES"]) {
			if err := domain.ValidateProjectCachePath(value); err != nil {
				result = append(result, finding{"fail",
					fmt.Sprintf("%s: %s", pkg.Name, err)})
			}
		}
		for _, value := range strings.Fields(values["ENV_MOUNTS"]) {
			if err := domain.ValidateProjectEnvironmentMount(value); err != nil {
				result = append(result, finding{"fail",
					fmt.Sprintf("%s: %s", pkg.Name, err)})
			}
		}
	}
	if runtime.Yard.ForwardSSHAgent {
		result = append(result, finding{"warn",
			"SSH agent forwarding is enabled: git push and other host access from inside the yard can use " +
				"the forwarded, write-enabled credential while the SSH session is active. No private key is " +
				"copied into the yard, but any process that can reach the forwarded agent can exercise it; " +
				"agent ask-rules are a UX safeguard, not a security boundary"})
	}
	return append(result, runtime.keyFindings()...)
}

func (runtime Runtime) keyFindings() []finding {
	root := runtime.Environment["SUBYARD_KEYS_ROOT"]
	if root == "" {
		root = filepath.Join(runtime.Yard.Paths.ConfigHome, "keys")
	}
	root = filepath.Clean(root)
	repository := filepath.Clean(runtime.RepositoryRoot)
	hostBase := filepath.Clean(runtime.Yard.Paths.HostBase)
	var result []finding
	if pathWithin(root, repository) {
		result = append(result, finding{"fail",
			"SUBYARD_KEYS_ROOT is inside the public/private checkout: " + root})
	}
	if pathWithin(root, hostBase) {
		result = append(result, finding{"fail",
			"SUBYARD_KEYS_ROOT is beneath HOST_BASE and could become a yard mount: " + root})
	}
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return result
	}
	if err != nil {
		return append(result, finding{"fail", "inspect credential ledger root: " + err.Error()})
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		result = append(result, finding{"fail",
			fmt.Sprintf("credential ledger root must not be accessible by group or others: %s (mode %04o)",
				root, info.Mode().Perm())})
	}
	for _, name := range []string{"age.txt", "age-pq.txt", "signing_ed25519"} {
		path := filepath.Join(root, "identity", name)
		identity, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			result = append(result, finding{"fail", "inspect key identity: " + err.Error()})
			continue
		}
		if identity.Mode()&os.ModeSymlink != 0 {
			result = append(result, finding{"fail", "key identity must not be a symlink: " + path})
			continue
		}
		if identity.Mode().Perm()&0o077 != 0 {
			result = append(result, finding{"fail", "key identity must not be accessible by group or others: " + path})
		}
	}
	return result
}

// liveState reads the yard's live Incus state. Live reports the yard's
// project found; reachable reports that the Incus server answered, also when
// the project is missing or the read failed.
func (runtime Runtime) liveState(ctx context.Context) (state ports.ReconcileState, live, reachable bool, err error) {
	if runtime.State != nil {
		state, live, err = runtime.State(ctx, runtime)
		return state, live, live || err != nil, err
	}
	if runtime.Environment["SUBYARD_SECURITY_SKIP_LIVE"] == "1" || runtime.Incus == nil {
		return ports.ReconcileState{}, false, false, nil
	}
	if _, err := runtime.Incus.Server(ctx); err != nil {
		if incusUnreachable(err) {
			return ports.ReconcileState{}, false, false, nil
		}
		// A server that answered but failed validation, such as a missing
		// API extension, is a failed live read.
		return ports.ReconcileState{}, false, true, fmt.Errorf("inspect live Incus policy: %w", err)
	}
	pool := environmentDefault(runtime.Environment, "SRV_POOL", "default")
	volume := environmentDefault(runtime.Environment, "SRV_VOLUME", "yard-srv")
	state, err = runtime.Incus.ReconcileState(ctx, runtime.Yard.IncusProject,
		runtime.Yard.YardInstanceName, pool, volume, runtime.Yard.IncusBridge)
	if err != nil {
		return ports.ReconcileState{}, false, true, fmt.Errorf("inspect live Incus policy: %w", err)
	}
	return state, state.ProjectFound, true, nil
}

// incusUnreachable reports a failed connection to Incus: no socket, no
// access to it, or a refused or failed dial. A server that answered, even
// with an error status, is reachable.
func incusUnreachable(err error) bool {
	var dial *net.OpError
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, domain.ErrIncusAccessDenied) ||
		errors.As(err, &dial) && dial.Op == "dial"
}

func (runtime Runtime) liveFindings(ctx context.Context, state ports.ReconcileState, requireLive bool) []finding {
	var result []finding
	project := state.ProjectConfig
	if project["restricted"] != "true" {
		result = append(result, finding{"fail",
			fmt.Sprintf("Incus project %q is not restricted", runtime.Yard.IncusProject)})
	}
	if project["restricted.containers.privilege"] != "unprivileged" {
		result = append(result, finding{"fail",
			fmt.Sprintf("Incus project %q does not require unprivileged containers",
				runtime.Yard.IncusProject)})
	}
	interception := "block"
	if runtime.Yard.NestedE2EVMs {
		interception = "allow"
	}
	if project["restricted.containers.interception"] != interception {
		result = append(result, finding{"fail",
			fmt.Sprintf("Incus project %q syscall interception policy does not match NESTED_E2E_VMS",
				runtime.Yard.IncusProject)})
	}
	if !state.InstanceFound {
		if requireLive {
			result = append(result, finding{"fail",
				fmt.Sprintf("instance %q is missing from project %q",
					runtime.Yard.YardInstanceName, runtime.Yard.IncusProject)})
		}
		return append(result, finding{"warn",
			fmt.Sprintf("instance %q is absent; project policy checked only", runtime.Yard.YardInstanceName)})
	}
	instance := state.Instance
	if instance.Config["security.privileged"] == "true" {
		result = append(result, finding{"fail",
			fmt.Sprintf("instance %q is privileged", runtime.Yard.YardInstanceName)})
	}
	for _, name := range slices.Sorted(maps.Keys(instance.Devices)) {
		device := instance.Devices[name]
		deviceType := device["type"]
		source := device["source"]
		path := device["path"]
		if hostSocket(source + " " + path) {
			result = append(result, finding{"fail",
				fmt.Sprintf("device %q exposes a host-control socket", name)})
		}
		if deviceType == "disk" && filepath.IsAbs(source) && !pathWithin(source, runtime.Yard.Paths.HostBase) {
			if strings.HasPrefix(name, "host-") || strings.HasPrefix(name, "yx-") {
				result = append(result, finding{"fail",
					fmt.Sprintf("managed disk device %q is outside HOST_BASE: %s", name, source)})
			} else {
				result = append(result, finding{"warn",
					fmt.Sprintf("explicit disk device %q exposes host path %q; encapsulation is reduced",
						name, source)})
			}
		}
		if deviceType == "unix-char" {
			switch {
			case source == "/dev/kvm":
				if kvm := runtime.kvmFinding(name, instance.LocalDevices[name] != nil); kvm != nil {
					result = append(result, *kvm)
				}
			case source == "/dev/fuse", renderDevice.MatchString(source):
			case source == "/dev/vsock", source == "/dev/vhost-vsock", source == "/dev/net/tun":
				if !runtime.Yard.NestedE2EVMs {
					result = append(result, finding{"fail",
						fmt.Sprintf("nested VM device %q is attached while NESTED_E2E_VMS is disabled", name)})
				}
			default:
				result = append(result, finding{"fail",
					fmt.Sprintf("unix-char device %q is outside the supported allowlist: %s", name, source)})
			}
		}
		if name == previewroute.DeviceName {
			if err := runtime.checkPreviewProxy(ctx, device, instance.LocalDevices[name], instance.LocalConfig, instance.Devices["eth0"]); err != nil {
				result = append(result, finding{"fail", err.Error()})
			}
		} else if runtime.integrationProxy(name) != nil && deviceType == "proxy" && !loopbackProxy(device["listen"]) {
			if err := runtime.checkIntegrationProxy(ctx, *runtime.integrationProxy(name), device, instance.LocalConfig); err != nil {
				result = append(result, finding{"fail", err.Error()})
			}
		} else if runtime.proxyContract(name) != nil {
			if err := runtime.checkOwnedProxy(ctx, name, device, instance.LocalConfig, instance.Devices["eth0"], instance.LocalDevices[name]); err != nil {
				result = append(result, finding{"fail", err.Error()})
			}
		} else if deviceType == "proxy" && !loopbackProxy(device["listen"]) {
			result = append(result, finding{"fail",
				fmt.Sprintf("proxy device %q is not loopback-only or declared by an active resource: %s", name, device["listen"])})
		}
	}
	bpf := instance.LocalConfig["security.syscalls.intercept.bpf"]
	bpfDevices := instance.LocalConfig["security.syscalls.intercept.bpf.devices"]
	if runtime.Yard.NestedE2EVMs {
		if bpf != "true" || bpfDevices != "true" {
			result = append(result, finding{"fail",
				"nested E2E VMs require both device-cgroup BPF interception flags"})
		}
	} else if bpf != "" || bpfDevices != "" {
		result = append(result, finding{"fail",
			"device-cgroup BPF interception is enabled while NESTED_E2E_VMS is disabled"})
	}
	return result
}

func (runtime Runtime) checkPreviewProxy(ctx context.Context, device, localDevice, instanceConfig, guestNIC map[string]string) error {
	host, port, ready := previewroute.Owned(instanceConfig[previewroute.Key], device)
	guest := ""
	if runtime.Yard.YardKind == domain.YardVM {
		guest = guestNIC["ipv4.address"]
	}
	if !ready || port != runtime.Environment["WEB_PREVIEW_HOST_PORT"] ||
		(runtime.Yard.YardKind != domain.YardContainer && runtime.Yard.YardKind != domain.YardVM) ||
		(runtime.Yard.YardKind == domain.YardVM && guest == "") ||
		!maps.Equal(device, localDevice) || !maps.Equal(device, previewroute.Device(host, port, guest)) {
		return errors.New("static preview proxy does not match its owned route")
	}
	resolver := runtime.ResolveOwnerAddress
	if resolver == nil {
		resolver = func(_ context.Context, host string) (string, error) {
			active, err := activeIPv4Addresses()
			if err != nil {
				return "", err
			}
			return selectPreviewOwnerAddress(host, active)
		}
	}
	address, err := resolver(ctx, host)
	if err != nil || address != host {
		return errors.New("static preview proxy is not bound to the active private owner address")
	}
	return nil
}

// Preview reconciliation retains the exact owned endpoint across discovery
// changes. Security validates its permitted address and actual availability;
// choosing a new preferred address would contradict that durable ownership.
func selectPreviewOwnerAddress(host string, active map[string]struct{}) (string, error) {
	if !previewroute.Address(host) {
		return "", errors.New("preview owner address must be a canonical private IPv4")
	}
	if _, present := active[host]; !present {
		return "", errors.New("preview owner address is not active")
	}
	return host, nil
}

// kvmDeviceName is the extras device that a selected profile's
// YARD_DEVICES=kvm attaches.
const kvmDeviceName = "yx-dev-kvm"

// kvmFinding checks a /dev/kvm device against its owner. The core "kvm"
// device belongs to the nested-VM boundary; a profile's YARD_DEVICES=kvm
// attaches yx-dev-kvm. A local core device that an earlier release attached to
// every container yard is expected drift: yard init detaches it. A failed
// declaration read is the finding for yx-dev-kvm.
func (runtime Runtime) kvmFinding(name string, local bool) *finding {
	switch name {
	case "kvm":
		if runtime.Yard.NestedE2EVMs {
			return nil
		}
		if local {
			return &finding{"info", fmt.Sprintf("device %q (/dev/kvm) is pending removal: no selected profile declares YARD_DEVICES=kvm and NESTED_E2E_VMS is off; yard init detaches it", name)}
		}
		return &finding{"fail", fmt.Sprintf("device %q attaches /dev/kvm from an Incus profile, outside its owners (NESTED_E2E_VMS or a profile's YARD_DEVICES=kvm)", name)}
	case kvmDeviceName:
		declared, err := runtime.kvmDeclared()
		if err != nil {
			return &finding{"fail", err.Error()}
		}
		if !declared {
			return &finding{"fail", fmt.Sprintf("device %q attaches /dev/kvm but no selected profile declares YARD_DEVICES=kvm", name)}
		}
		return nil
	default:
		return &finding{"fail", fmt.Sprintf("device %q attaches /dev/kvm outside its owners (NESTED_E2E_VMS or a profile's YARD_DEVICES=kvm)", name)}
	}
}

// kvmDeclared reports whether a selected environment profile declares
// YARD_DEVICES=kvm. Only a profile's own profile.conf declares it, evaluated
// as the extras stage evaluates it, without operator YARD_* values.
func (runtime Runtime) kvmDeclared() (bool, error) {
	base := maps.Clone(runtime.Environment)
	for _, name := range []string{"YARD_MOUNTS", "YARD_CAPS", "YARD_DEVICES"} {
		delete(base, name)
	}
	var refusals []error
	declared := false
	for _, name := range strings.Fields(runtime.Environment["ENVIRONMENT_PROFILES"]) {
		var pkg profile.Package
		var err error
		if configured := runtime.Environment["SUBYARD_PROFILES_DIR"]; configured != "" {
			pkg, err = profile.ResolvePackageIn(configured, name)
		} else {
			pkg, err = profile.ResolvePackage(runtime.RepositoryRoot, name)
		}
		if err == nil && pkg.Config == nil {
			continue
		}
		var values map[string]string
		if err == nil {
			values, err = config.ProfileValues(pkg.Config, base)
		}
		if err != nil {
			refusals = append(refusals, fmt.Errorf("read selected profile %s device declarations: %w", name, err))
			continue
		}
		declared = declared || slices.Contains(strings.Fields(values["YARD_DEVICES"]), "kvm")
	}
	return declared, domain.CollectRefusals(refusals...)
}

func (runtime Runtime) integrationProxy(name string) *profile.IntegrationDefinition {
	retired, _ := profile.LoadRetired(runtime.RepositoryRoot)
	for _, component := range retired {
		if route := component.Route; route != nil && route.Guard && route.DeviceName == name {
			return &profile.IntegrationDefinition{Name: component.ID, Retired: true, Dashboard: &profile.IntegrationDashboard{GuestPort: route.GuestPort, ContainerRoute: &profile.IntegrationRoute{MarkerKey: route.MarkerKey, DeviceName: route.DeviceName}}}
		}
	}
	definitions := runtime.Integrations
	if definitions == nil {
		definitions, _ = profile.LoadIntegrations(runtime.RepositoryRoot)
	}
	profiles, _ := profile.Load(runtime.RepositoryRoot)
	for _, owner := range profiles {
		if owner.Dashboard != nil && owner.Selected(runtime.Yard.YardName, runtime.Environment) {
			definitions = append(definitions, profile.IntegrationDefinition{Name: owner.Name, Dashboard: owner.Dashboard})
		}
	}
	for _, definition := range definitions {
		if definition.Dashboard != nil && definition.Dashboard.ContainerRoute != nil && definition.Dashboard.ContainerRoute.DeviceName == name {
			return &definition
		}
	}
	return nil
}
func (runtime Runtime) checkIntegrationProxy(ctx context.Context, definition profile.IntegrationDefinition, device, instanceConfig map[string]string) error {
	dashboard := definition.Dashboard
	host, port, ready := ownerroute.Owned(instanceConfig[dashboard.ContainerRoute.MarkerKey], device, dashboard.GuestPort)
	if definition.Retired {
		if host == "" || port == "" {
			return errors.New("retired proxy is outside proven cleanup ownership")
		}
		return nil
	}
	if !ready || !ownerroute.TailscaleAddress(host) || port != runtime.Environment[dashboard.PortSetting] || !(slices.Contains(strings.Fields(runtime.Environment["CODING_TOOL_INTEGRATIONS"]), definition.Name) || slices.Contains(strings.Fields(runtime.Environment["ENVIRONMENT_PROFILES"]), definition.Name)) || runtime.Yard.YardKind == domain.YardVM {
		return errors.New("integration proxy does not match its selected, owned Tailscale route")
	}
	resolver := runtime.ResolveOwnerAddress
	if resolver == nil {
		resolver = resolveOwnerAddress
	}
	address, err := resolver(ctx, host)
	if err != nil || address != host {
		return errors.New("integration proxy is not bound to an active owner Tailscale address")
	}
	return nil
}

// CheckResourceProxy applies the same owning resource policy used by security
// readiness to an explicit native observation.
func (runtime Runtime) CheckResourceProxy(ctx context.Context, contract resource.ProxyContract, instance ports.InstanceInfo) error {
	runtime.ProxyContracts = []resource.ProxyContract{contract}
	return runtime.checkOwnedProxy(ctx, contract.Device, instance.Devices[contract.Device], instance.Config, instance.Devices["eth0"], instance.LocalDevices[contract.Device])
}

func (runtime Runtime) checkOwnedProxy(
	ctx context.Context,
	name string,
	device map[string]string,
	instanceConfig map[string]string,
	guestNIC map[string]string,
	localDevice map[string]string,
) error {
	contract := runtime.proxyContract(name)
	if contract == nil {
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q is not loopback-only or declared by an active resource: %s", name, device["listen"]), "proxy device is not loopback-only or declared by an active resource", name)
	}
	if contract.IsOwnerIPv4Ingress() {
		return runtime.checkOwnedPublicIngressProxy(name, device, instanceConfig, guestNIC, localDevice, *contract)
	}
	if device["type"] != "proxy" {
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("device %q does not have the proxy type required by its typed resource contract", name), "device does not have the proxy type required by its typed resource contract", name)
	}
	if !exactProxyOptions(device) {
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q contains options outside its typed resource contract", name), "resource proxy contains options outside its typed resource contract", name)
	}
	if contract.OwnershipMetadata &&
		instanceConfig[contract.OwnershipKey()] != contract.OwnershipValue(device) {
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q is missing matching owner-side resource metadata", name), "resource proxy is missing matching owner-side resource metadata", name)
	}
	host := runtime.Environment[contract.AdvertiseHostSetting]
	portText := runtime.Environment[contract.HostPortSetting]
	port, err := strconv.Atoi(portText)
	if host == "" || err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portText {
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q has incomplete typed owner endpoint settings", name), "resource proxy has incomplete typed owner endpoint settings", name)
	}
	resolver := runtime.ResolveOwnerAddress
	if resolver == nil {
		resolver = resolveOwnerAddress
	}
	address, err := resolver(ctx, host)
	if err != nil {
		return fmt.Errorf("proxy device %q owner address is not trusted: %v", name, err)
	}
	parsed := net.ParseIP(address)
	if parsed == nil || parsed.To4() == nil || parsed.IsUnspecified() || parsed.IsMulticast() {
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q resolved to an unsafe owner address", name), "resource proxy resolved to an unsafe owner address", name)
	}
	switch contract.AddressPolicy {
	case resource.ProxyAddressTailscaleOnly:
		if parsed.IsLoopback() {
			return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q requires a non-loopback Tailscale owner address", name), "resource proxy requires a non-loopback Tailscale owner address", name)
		}
	case resource.ProxyAddressLoopbackOrTailscale:
	default:
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q has no valid typed owner-address policy", name), "resource proxy has no valid typed owner-address policy", name)
	}
	wantListen := "tcp:" + address + ":" + portText
	if device["listen"] != wantListen || device["connect"] != contract.Connect || device["bind"] != "host" {
		return domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("proxy device %q does not match its typed resource contract", name), "resource proxy does not match its typed resource contract", name)
	}
	return nil
}

func (runtime Runtime) checkOwnedPublicIngressProxy(name string, device, instanceConfig, guestNIC, localDevice map[string]string, contract resource.ProxyContract) error {
	portText := runtime.Environment[contract.HostPortSetting]
	port, portErr := strconv.Atoi(portText)
	invalidPort := portErr != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portText
	if invalidPort && contract.IsOwnerIPv4Ingress() && contract.HostPortSetting != "" {
		state := "is not set"
		if portText != "" {
			state = "is not a valid port"
		}
		return fmt.Errorf("proxy device %q has no valid owner ingress port: %s %s", name, contract.HostPortSetting, state)
	}
	protocol, guestPort, validGuestPort := contract.GuestEndpoint(port)
	if !validGuestPort || !contract.IsOwnerIPv4Ingress() ||
		contract.Profile == "" || contract.Resource == "" || contract.Device != name || !contract.OwnershipMetadata ||
		runtime.Yard.YardKind != domain.YardVM || runtime.Yard.YardName == "" || runtime.Yard.YardName == "default" ||
		!slices.Contains(strings.Fields(runtime.Environment["ENVIRONMENT_PROFILES"]), contract.Profile) {
		return fmt.Errorf("proxy device %q has no valid public ingress VM contract", name)
	}
	if len(device) != 5 || !maps.Equal(device, localDevice) || device["type"] != "proxy" || device["bind"] != "host" || device["nat"] != "true" {
		return fmt.Errorf("proxy device %q has invalid ingress NAT options", name)
	}
	for key := range device {
		switch key {
		case "type", "bind", "nat", "listen", "connect":
		default:
			return fmt.Errorf("proxy device %q contains options outside its ingress contract", name)
		}
	}
	if instanceConfig[contract.OwnershipKey()] != contract.OwnershipValue(device) {
		return fmt.Errorf("proxy device %q is missing matching owner-side resource metadata", name)
	}
	address, err := netip.ParseAddr(runtime.Environment[contract.AdvertiseHostSetting])
	if err != nil || !resource.ExplicitOwnerIPv4(address) {
		return fmt.Errorf("proxy device %q requires one explicit owner IPv4 address", name)
	}
	interfaceName := runtime.Environment[contract.OwnerInterfaceSetting]
	validInterface := runtime.OwnerIPv4OnInterface
	if validInterface == nil {
		validInterface = ownerIPv4OnInterface
	}
	if interfaceName == "" || !validInterface(interfaceName, address.String()) {
		return fmt.Errorf("proxy device %q owner IPv4 is not active on its configured interface", name)
	}
	guestIP := guestNIC["ipv4.address"]
	guest, err := netip.ParseAddr(guestIP)
	if err != nil || !guest.Is4() || !guest.IsPrivate() || guestNIC["type"] != "nic" ||
		device["listen"] != protocol+":"+address.String()+":"+portText ||
		device["connect"] != protocol+":"+guest.String()+":"+strconv.Itoa(guestPort) {
		return fmt.Errorf("proxy device %q does not match its pinned guest IPv4 ingress route", name)
	}
	return nil
}

func ownerIPv4OnInterface(name, address string) bool {
	iface, err := net.InterfaceByName(name)
	if err != nil || iface.Flags&net.FlagUp == 0 {
		return false
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return false
	}
	for _, assigned := range addrs {
		prefix, err := netip.ParsePrefix(assigned.String())
		if err == nil && prefix.Addr().String() == address {
			return true
		}
	}
	return false
}

func exactProxyOptions(device map[string]string) bool {
	if len(device) != 4 {
		return false
	}
	for _, key := range []string{"type", "listen", "connect", "bind"} {
		if _, ok := device[key]; !ok {
			return false
		}
	}
	return true
}

func (runtime Runtime) proxyContract(name string) *resource.ProxyContract {
	for index := range runtime.ProxyContracts {
		if runtime.ProxyContracts[index].Device == name {
			return &runtime.ProxyContracts[index]
		}
	}
	return nil
}

func resolveOwnerAddress(ctx context.Context, host string) (string, error) {
	if host == "127.0.0.1" || host == "localhost" {
		return "127.0.0.1", nil
	}
	if !safeOwnerHost(host) {
		return "", errors.New("advertise host must be a hostname or IPv4 address without scheme, path, or port")
	}
	command := exec.CommandContext(ctx, "tailscale", "ip", "-4")
	output, err := command.Output()
	if err != nil {
		return "", errors.New("tailscale CLI did not report an active IPv4 address")
	}
	tailscale := make(map[string]struct{})
	for _, value := range strings.Fields(string(output)) {
		ip := net.ParseIP(value)
		if ip != nil && ip.To4() != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
			tailscale[ip.String()] = struct{}{}
		}
	}
	if len(tailscale) == 0 {
		return "", errors.New("owner host has no active Tailscale IPv4 address")
	}
	resolved, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return "", errors.New("advertise host did not resolve")
	}
	active, err := activeIPv4Addresses()
	if err != nil {
		return "", err
	}
	return selectOwnerAddress(resolved, tailscale, active)
}

func selectOwnerAddress(
	resolved []string,
	tailscale map[string]struct{},
	active map[string]struct{},
) (string, error) {
	unique := make(map[string]struct{})
	for _, value := range resolved {
		ip := net.ParseIP(value)
		if ip == nil || ip.To4() == nil {
			continue
		}
		unique[ip.String()] = struct{}{}
	}
	addresses := make([]string, 0, len(unique))
	for address := range unique {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	if len(addresses) != 1 {
		return "", errors.New("advertise host must have exactly one IPv4 DNS answer")
	}
	candidate := addresses[0]
	if _, ok := tailscale[candidate]; !ok {
		return "", errors.New("advertise host is not an active Tailscale IPv4 address")
	}
	if _, ok := active[candidate]; !ok {
		return "", errors.New("advertise host is not active on the owner host")
	}
	return candidate, nil
}

func activeIPv4Addresses() (map[string]struct{}, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, errors.New("could not inspect active owner-host addresses")
	}
	result := make(map[string]struct{})
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			value := address.String()
			if host, _, ok := strings.Cut(value, "/"); ok {
				value = host
			}
			ip := net.ParseIP(value)
			if ip != nil && ip.To4() != nil {
				result[ip.String()] = struct{}{}
			}
		}
	}
	return result, nil
}

func safeOwnerHost(value string) bool {
	if value == "" || len(value) > 253 {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '.' || character == '-' {
			continue
		}
		return false
	}
	return value[0] != '-' && value[len(value)-1] != '-'
}

func mountFindings(kind, entry string) []finding {
	parts := strings.Split(entry, ":")
	if len(parts) != 4 {
		return []finding{{"fail", fmt.Sprintf("%s mount must use name:path:ro|rw:mode: %s", kind, entry)}}
	}
	name, path, access, mode := parts[0], parts[1], parts[2], parts[3]
	var result []finding
	if !safeMountName(name) {
		result = append(result, finding{"fail", fmt.Sprintf("%s mount has unsafe name: %s", kind, name)})
	}
	if !filepath.IsAbs(path) {
		result = append(result, finding{"fail", fmt.Sprintf("%s mount target must be absolute: %s", kind, path)})
	}
	if access != "" && access != "ro" && access != "rw" {
		result = append(result, finding{"fail",
			fmt.Sprintf("%s mount access must be ro or rw: %s", kind, entry)})
	}
	if mode != "" && !octalMode.MatchString(mode) {
		result = append(result, finding{"fail", fmt.Sprintf("%s mount mode must be octal: %s", kind, entry)})
	}
	if path == "/" || hostSocket(path) {
		result = append(result, finding{"fail",
			fmt.Sprintf("%s mount targets a forbidden host-control path: %s", kind, path)})
	}
	return result
}

var (
	octalMode    = regexp.MustCompile(`^0[0-7]{3}$`)
	renderDevice = regexp.MustCompile(`^/dev/dri/renderD[0-9]+$`)
)

func safeMountName(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("._-", character) {
			continue
		}
		return false
	}
	return true
}

func hostSocket(value string) bool {
	value = strings.ToLower(value)
	return strings.Contains(value, "docker.sock") ||
		strings.Contains(value, "incus.sock") ||
		strings.Contains(value, "lxd.sock")
}

func pathWithin(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

func loopbackProxy(value string) bool {
	for _, prefix := range []string{
		"tcp:127.0.0.1:", "udp:127.0.0.1:", "tcp:[::1]:", "udp:[::1]:",
	} {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

func environmentDefault(environment map[string]string, name, fallback string) string {
	if environment[name] != "" {
		return environment[name]
	}
	return fallback
}

func render(stdout, stderr io.Writer, findings []finding, quiet bool) (int, int) {
	failures := 0
	warnings := 0
	for _, item := range findings {
		switch item.level {
		case "fail":
			failures++
			fmt.Fprintf(writer(stderr), "  [fail] %s\n", item.message)
		case "warn":
			warnings++
			if !quiet {
				fmt.Fprintf(writer(stderr), "  [warn] %s\n", item.message)
			}
		case "info":
			// Expected drift that a named command converges: neither a
			// failure nor a warning.
			if !quiet {
				fmt.Fprintf(writer(stdout), "  [info] %s\n", item.message)
			}
		}
	}
	return failures, warnings
}

func writer(value io.Writer) io.Writer {
	if value == nil {
		return io.Discard
	}
	return value
}

func (runtime Runtime) sshAgentFindings(ctx context.Context) []finding {
	if runtime.Yard.Paths.DataHome == "" {
		return nil
	}
	manager := sshagentruntime.Manager{Config: sshagentruntime.Config{
		Directory: sshagentruntime.Directory(runtime.Yard.Paths.DataHome, runtime.Yard.YardName),
	}}
	status, err := manager.Status(ctx)
	if err != nil {
		return []finding{{"warn", "Temporary SSH-agent state could not be inspected"}}
	}
	if status.State == "pending" || status.State == "unlocked" || status.State == "reconnecting" {
		return []finding{{"warn", "Temporary SSH-agent access is granted to this yard: every dev process can use the selected key's upstream permissions until expiry or owner revocation"}}
	}
	return nil
}
