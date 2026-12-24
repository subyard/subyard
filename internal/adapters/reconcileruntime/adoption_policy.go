package reconcileruntime

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/previewroute"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Historical retirement proofs remain inert native metadata.
const retiredIntegrationMarkerPrefix = "user.subyard.retired_integration."

// inspectUnmarkedYard admits a dedicated yard whose project carries no ownership
// marks yet, or, when registered, exactly the marks of an earlier adoption.
func (runtime Runtime) inspectUnmarkedYard(ctx context.Context, state ports.ReconcileState, registered bool) (ports.ReconcileState, []ports.TeardownResource, error) {
	if runtime.Yard.AccessKind != domain.AccessLocal || runtime.Yard.IncusProject == "default" ||
		!state.ProjectFound || !state.ProfileFound || !state.InstanceFound || !state.VolumeFound {
		return state, nil, runtime.adoptionRefusal("yard adoption requires an existing dedicated local project, profile, instance and volume")
	}
	var refusals []error
	for _, key := range []string{"installation", "operator_uid", "data_home", "config_home", "context", "yard_name", "instance_name", "host_base", "srv_pool", "srv_volume", "storage_pool", "storage_path", "bridge"} {
		if _, present := state.ProjectConfig["user.subyard."+key]; present {
			refusals = append(refusals, runtime.adoptionRefusal("yard adoption refuses partial or conflicting project ownership"))
		}
	}

	// Unknown permission keys cannot be approved merely because they exist.
	allowed := map[string]bool{"restricted": true, "restricted.containers.nesting": true, "restricted.containers.privilege": true, "restricted.containers.interception": true, "restricted.devices.disk": true, "restricted.devices.disk.paths": true, "restricted.devices.unix-char": true, "restricted.devices.proxy": true, "restricted.networks.access": true}
	if runtime.environmentValue("VM_FREE_PAGE_REPORTING") == "1" || runtime.Yard.YardKind == domain.YardVM {
		allowed["restricted.virtual-machines.lowlevel"] = true
	}
	for key := range state.ProjectConfig {
		if (key == "restricted" || strings.HasPrefix(key, "restricted.")) && !allowed[key] {
			refusals = append(refusals, runtime.adoptionRefusal("yard adoption refuses unknown project permissions"))
		}
	}
	if state.ProjectConfig["features.profiles"] == "false" || state.ProjectConfig["features.storage.volumes"] == "false" {
		refusals = append(refusals, runtime.adoptionRefusal("yard adoption requires dedicated project profiles and volumes"))
	}
	// The supported historical default profile has no privileged config. Do not
	// infer that arbitrary profile config was authorized by its resource name.
	if len(state.ProfileConfig) != 0 {
		refusals = append(refusals, runtime.adoptionRefusal("yard adoption refuses unsupported default-profile configuration"))
	}

	instance := state.Instance
	var identityDifferences, identityFields []string
	var identityParameters []domain.MigrationParameter
	for _, field := range []struct{ name, observed, required string }{
		{"project", instance.Project, runtime.Yard.IncusProject},
		{"instance", instance.Name, runtime.Yard.YardInstanceName},
		{"type", string(instance.Type), string(runtime.Yard.YardKind)},
		{"user.subyard.managed", instance.Config["user.subyard.managed"], "true"},
		{"user.subyard.name", instance.Config["user.subyard.name"], runtime.Yard.YardName},
		{"user.subyard.bridge", instance.Config["user.subyard.bridge"], runtime.Yard.IncusBridge},
		{"boot.autostart", instance.Config["boot.autostart"], "false"},
	} {
		if field.observed != field.required {
			identityFields = append(identityFields, field.name)
			identityDifferences = append(identityDifferences, field.name+": observed="+nativeIdentityValue(field.observed)+", required="+nativeIdentityValue(field.required))
			parameter := domain.MigrationParameter{Name: field.name, Installed: domain.MigrationDiagnosticValue(field.observed), Desired: domain.MigrationDiagnosticValue(field.required)}
			identityParameters = append(identityParameters, parameter)
		}
	}
	if instance.Config["volatile.uuid"] == "" {
		identityFields = append(identityFields, "volatile.uuid")
		identityDifferences = append(identityDifferences, "volatile.uuid: observed empty, required nonempty")
	}
	if !runtime.InitProven && !registered && instance.Config["user.subyard.initialized"] != "true" {
		identityFields = append(identityFields, "user.subyard.initialized")
		identityDifferences = append(identityDifferences, "user.subyard.initialized: observed="+nativeIdentityValue(instance.Config["user.subyard.initialized"])+", required=true")
	}
	if power := instance.Config["user.subyard.desired_power"]; power != "running" && power != "stopped" {
		identityFields = append(identityFields, "user.subyard.desired_power")
		identityDifferences = append(identityDifferences, "user.subyard.desired_power: observed="+nativeIdentityValue(power)+", required running or stopped")
	}
	if len(identityDifferences) != 0 {
		refusals = append(refusals, domain.WithMigrationParameters(domain.MigrationStateRefusal(runtime.Yard.YardName, config.OwnerMetadataError("", "yard adoption native identity", "requires a complete matching managed native identity and UUID", strings.Join(identityDifferences, "; "), nil), "yard adoption requires a complete matching managed native identity and UUID", identityFields...), identityParameters...))
	}

	// Policy findings about a different instance or kind would be meaningless.
	if instance.Project == runtime.Yard.IncusProject && instance.Name == runtime.Yard.YardInstanceName && instance.Type == runtime.Yard.YardKind {
		refusals = append(refusals, runtime.adoptionInstancePolicy(ctx, state))
	}
	reporting, err := runtime.vmPageReporting()
	refusals = append(refusals, err)
	pool, volume := runtime.volumeNames()
	if err == nil && (len(state.ProfileDevices) != 2 || state.ProfileDevices["root"]["type"] != "disk" || state.ProfileDevices["root"]["path"] != "/" || state.ProfileDevices["root"]["pool"] != pool || state.ProfileDevices["root"]["source"] != "" || state.ProfileDevices["eth0"]["parent"] != "" || state.ProfileDevices["eth0"]["type"] != "nic" || state.ProfileDevices["eth0"]["network"] != runtime.Yard.IncusBridge || !runtime.projectPolicyConverged(state, reporting)) {
		refusals = append(refusals, runtime.adoptionRefusal("existing project policy or profile is not already converged; adoption cannot create or repair project resources"))
	}
	refusals = append(refusals, runtime.adoptionNetworkPolicy(ctx))

	resources, err := runtime.Incus.TeardownInventory(ctx, runtime.Yard.IncusProject)
	if err != nil {
		return state, nil, domain.CollectRefusals(append(refusals, err)...)
	}
	expected := map[string]bool{"project//" + runtime.Yard.IncusProject: false, "profile//default": false, "instance//" + runtime.Yard.YardInstanceName: false, "volume/" + pool + "/" + volume: false}
	for _, entry := range resources {
		key := entry.Kind + "/" + entry.Pool + "/" + entry.Name
		// An isolated project may retain the exact native root image cache.
		// Association with the instance proves this one image, never neighbors.
		if state.ProjectConfig["features.images"] == "true" && entry.Kind == "image" && entry.Pool == "" && entry.Name == instance.Config["volatile.base_image"] && len(entry.Name) == 64 {
			if _, err := hex.DecodeString(entry.Name); err == nil {
				if _, exists := expected[key]; !exists {
					expected[key] = false
				}
			}
		}
		seen, ok := expected[key]
		if !ok || seen || entry.Binding == "" {
			refusals = append(refusals, domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("yard adoption refuses unknown or incomplete native inventory: %q", key), "yard adoption refuses unknown or incomplete native inventory"))
			continue
		}
		expected[key] = true
	}
	for key, seen := range expected {
		if !seen {
			refusals = append(refusals, domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("yard adoption native inventory is incomplete: %q", key), "yard adoption native inventory is incomplete"))
		}
	}
	return state, resources, domain.CollectRefusals(refusals...)
}

func (runtime Runtime) adoptionNetworkPolicy(ctx context.Context) error {
	planner, ok := runtime.NetworkPolicy.(interface {
		Prepare(context.Context, []yardnetwork.Yard, yardnetwork.Change) (yardnetwork.Plan, error)
	})
	if !ok {
		return errors.New("yard adoption requires read-only native network policy assessment")
	}
	if service, ok := runtime.NetworkPolicy.(*yardnetwork.Service); ok && service == nil {
		return errors.New("yard adoption requires native network policy assessment")
	}
	network, err := planner.Prepare(ctx, []yardnetwork.Yard{runtime.networkPolicyYard()}, yardnetwork.Change{})
	if err != nil {
		return err
	}
	if network.Physical && len(network.Updates) == 0 {
		return errors.New("network policy observation is incomplete")
	}
	for _, update := range network.Updates {
		if update.Yard.Project == runtime.Yard.IncusProject {
			return runtime.adoptionRefusal("existing project network policy must already be converged; run yard network reconcile for its separate assessed operation first")
		}
	}
	return nil
}

// Adoption cannot be rolled back, so it takes existing devices as found and
// ordinary init owns convergence. Here only srv refuses: reattaching it would
// change persistent data. The host access boundary, resource receipts and
// consistency check also apply.
func (runtime Runtime) adoptionInstancePolicy(ctx context.Context, state ports.ReconcileState) error {
	instance := state.Instance
	var refusals []error
	extras, extrasErr := runtime.extrasContext()
	refusals = append(refusals, extrasErr)
	extraConfig := map[string]string{}
	if extrasErr == nil {
		extraConfig = extrasCapabilityConfiguration(extras)
		var parameters []domain.MigrationParameter
		for key, value := range extraConfig {
			for _, observed := range []struct{ name, value string }{{key, instance.Config[key]}, {key + ".local", instance.LocalConfig[key]}} {
				if observed.value != value {
					parameter := domain.MigrationParameter{Name: observed.name, Installed: domain.MigrationDiagnosticValue(observed.value), Desired: domain.MigrationDiagnosticValue(value)}
					parameters = append(parameters, parameter)
				}
			}
		}
		if len(parameters) != 0 {
			refusals = append(refusals, domain.WithMigrationParameters(runtime.adoptionRefusal("yard adoption native capability configuration is not converged"), parameters...))
		}
	}
	refusals = append(refusals, runtime.adoptionKindPolicy(state, extraConfig))
	var limitParameters []domain.MigrationParameter
	for key, setting := range map[string]string{"limits.cpu": "LIMITS_CPU", "limits.memory": "LIMITS_MEMORY"} {
		if want := runtime.environmentValue(setting); want != "" && instance.Config[key] != want {
			parameter := domain.MigrationParameter{Name: setting, Installed: domain.MigrationDiagnosticValue(instance.Config[key]), Desired: domain.MigrationDiagnosticValue(want)}
			limitParameters = append(limitParameters, parameter)
		}
	}
	if len(limitParameters) != 0 {
		refusals = append(refusals, domain.WithMigrationParameters(runtime.adoptionRefusal("yard adoption requires already-converged configured instance limits"), limitParameters...))
	}
	if shift := runtime.environmentDefault("SHIFT_MODE", "shift"); shift != "shift" && shift != "acl" {
		refusals = append(refusals, runtime.adoptionRefusal("yard adoption requires a supported host mount policy"))
	}
	if !maps.Equal(instance.Config, instance.LocalConfig) {
		failure := runtime.adoptionRefusal("yard adoption refuses inconsistent local and expanded instance configuration")
		for _, key := range []string{"security.nesting", "security.privileged", "limits.cpu", "limits.memory", "user.subyard.managed", "user.subyard.name", "user.subyard.bridge", "user.subyard.desired_power", "user.subyard.disk_tmp"} {
			if instance.LocalConfig[key] != instance.Config[key] {
				parameter := domain.MigrationParameter{Name: fmt.Sprintf("%s.local", key), Installed: domain.MigrationDiagnosticValue(instance.LocalConfig[key]), Desired: domain.MigrationDiagnosticValue(instance.Config[key])}
				failure = domain.WithMigrationParameters(failure, parameter)
			}
		}
		refusals = append(refusals, failure)
	}
	publication, publicationErr := runtime.adoptionPublicationPolicy(instance)
	refusals = append(refusals, publicationErr)
	var retiredKeys []string
	retired, retiredErr := profile.LoadRetired(runtime.RepositoryRoot)
	refusals = append(refusals, retiredErr)
	// Owned leftovers of a removable retired route enter as found; the release
	// update removes them.
	for _, component := range retired {
		retiredKeys = append(retiredKeys, component.AdoptionKeys...)
		if route := component.Route; route != nil && route.Remove {
			if removal, owned := ownerpublication.PlanRetiredRoute(instance, *route); owned {
				retiredKeys = append(retiredKeys, removal.Keys...)
			}
		}
	}
	configurations := []map[string]string{instance.Config, instance.LocalConfig}
	if extrasErr != nil || publicationErr != nil || retiredErr != nil {
		configurations = nil // Without these inputs every allowed key would look foreign.
	}
	for _, values := range configurations {
		for key, value := range values {
			// Volatile state of an accepted device describes that device.
			if slices.ContainsFunc(slices.Collect(maps.Keys(instance.LocalDevices)), func(name string) bool { return strings.HasPrefix(key, "volatile."+name+".") }) {
				continue
			}
			// Incus records the resolved bus of a profile disk here too.
			if runtime.Yard.YardKind == domain.YardVM && strings.HasPrefix(key, "volatile.") && strings.HasSuffix(key, ".io.bus") {
				name := strings.TrimSuffix(strings.TrimPrefix(key, "volatile."), ".io.bus")
				if instance.Devices[name]["type"] == "disk" {
					switch value {
					case "9p", "virtiofs", "virtio-scsi", "virtio-blk", "nvme", "usb":
						continue
					}
				}
			}
			if expected, ok := extraConfig[key]; ok && expected != "" && value == expected {
				continue
			}
			if key == "user.subyard.host_memory" {
				continue
			}
			if slices.Contains(retiredKeys, key) {
				continue
			}
			switch key {
			case "security.nesting":
				if value == "true" {
					continue
				}
			case "user.subyard.disk_tmp":
				if value == "v1" {
					continue
				}
			case "limits.cpu", "limits.memory":
				setting := map[string]string{"limits.cpu": "LIMITS_CPU", "limits.memory": "LIMITS_MEMORY"}[key]
				if value != "" && value == runtime.environmentValue(setting) {
					continue
				}
			case "volatile.vsock_id", "volatile.vm.definition":
				if runtime.Yard.YardKind == domain.YardVM {
					continue
				}
			case "volatile.vm.rtc_adjustment", "volatile.vm.rtc_offset":
				if runtime.Yard.YardKind == domain.YardVM {
					parsed, err := strconv.ParseInt(value, 10, 64)
					if err == nil && strconv.FormatInt(parsed, 10) == value {
						continue
					}
				}
			case "volatile.vm.needs_reset":
				if runtime.Yard.YardKind == domain.YardVM && value == "true" {
					continue
				}
			case "boot.autostart", "user.subyard.managed", "user.subyard.initialized", "user.subyard.name", "user.subyard.bridge", "user.subyard.desired_power",
				"user.subyard.ccusage_version", "user.subyard.codex_version", "user.subyard.preview_sha256", "user.subyard.preview_endpoint_sha256",
				"volatile.uuid", "volatile.uuid.generation", "volatile.base_image", "volatile.cloud-init.instance-id", "volatile.idmap.base", "volatile.idmap.current", "volatile.idmap.next", "volatile.last_state.idmap", "volatile.apply_template", "volatile.last_state.power", "volatile.last_state.ready", "volatile.eth0.name", "volatile.eth0.hwaddr", "volatile.eth0.host_name", "volatile.eth0.last_state.ip_addresses":
				continue
			case domain.YardIDKey:
				// The additive stable yard ID marker.
				if domain.YardIDShape(value) {
					continue
				}
			case "user.subyard.ever_initialized":
				// The power owner's completion mark: only ever written as true.
				if value == "true" {
					continue
				}
			case previewroute.Key, ownerpublication.Prefix + previewroute.DeviceName:
				continue
			default:
				if _, owned := publication[key]; owned {
					continue
				}
				// Image descriptive metadata is generated by Incus, not instance policy.
				if strings.HasPrefix(key, "image.") || strings.HasPrefix(key, retiredIntegrationMarkerPrefix) {
					continue
				}
			}
			refusals = append(refusals, domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("yard adoption refuses unsupported instance configuration key %q", key), "yard adoption refuses unsupported instance configuration key", key))
		}
	}
	if runtime.Yard.YardKind == domain.YardContainer && instance.Config["security.nesting"] != "true" {
		reason := "yard adoption requires canonical local container configuration without inherited overrides"
		parameter := domain.MigrationParameter{Name: "security.nesting", Installed: domain.MigrationDiagnosticValue(instance.Config["security.nesting"]), Desired: "true"}
		refusals = append(refusals, domain.WithMigrationParameters(runtime.adoptionRefusal(reason), parameter))
	}
	if runtime.Yard.YardKind == domain.YardContainer {
		if instance.Config["volatile.idmap.base"] != "0" {
			reason := "yard adoption requires the unprivileged default ID-map base"
			parameter := domain.MigrationParameter{Name: "volatile.idmap.base", Installed: domain.MigrationDiagnosticValue(instance.Config["volatile.idmap.base"]), Desired: "0"}
			refusals = append(refusals, domain.WithMigrationParameters(runtime.adoptionRefusal(reason), parameter))
		}
		current, err := unprivilegedIDMap(instance.Config["volatile.idmap.current"])
		refusals = append(refusals, domain.MigrationStateRefusal(runtime.Yard.YardName, err, "yard adoption requires canonical unprivileged UID/GID maps"))
		if err == nil {
			next, err := unprivilegedIDMap(instance.Config["volatile.idmap.next"])
			if err != nil || !reflect.DeepEqual(current, next) {
				refusals = append(refusals, runtime.adoptionRefusal("yard adoption requires matching canonical current and next unprivileged ID maps"))
			}
		}
		if stored := instance.Config["volatile.last_state.idmap"]; stored != "" && stored != "[]" {
			_, err := unprivilegedIDMap(stored)
			refusals = append(refusals, domain.MigrationStateRefusal(runtime.Yard.YardName, err, "yard adoption requires canonical stored unprivileged UID/GID maps"))
		}
	}
	if initialized := instance.Config["user.subyard.initialized"]; initialized != "true" && initialized != "false" {
		refusals = append(refusals, runtime.adoptionRefusal("yard adoption refuses invalid lifecycle state"))
	}
	pool, volume := runtime.volumeNames()
	desired := map[string]string{"type": "disk", "pool": pool, "source": volume, "path": "/srv"}
	if runtime.environmentValue("SRV_VOLUME_TYPE") == "block" {
		delete(desired, "path")
		desired["io.bus"] = "virtio-scsi"
	}
	if !maps.Equal(instance.LocalDevices["srv"], desired) {
		failure := domain.MigrationStateRefusal(runtime.Yard.YardName, fmt.Errorf("yard adoption refuses srv device that is missing or differs from persistent volume %s/%s: reattaching it would change the data mounted in the yard", pool, volume), "yard adoption refuses a missing or different srv device: reattaching it would change persistent data")
		for _, key := range []string{"type", "pool", "source", "path", "io.bus"} {
			if instance.LocalDevices["srv"][key] != desired[key] {
				installed := domain.MigrationDiagnosticValue(instance.LocalDevices["srv"][key])
				if (key == "pool" || key == "source") && instance.LocalDevices["srv"][key] != "" {
					installed = "differs"
				}
				parameter := domain.MigrationParameter{Name: fmt.Sprintf("srv.%s", key), Installed: installed, Desired: domain.MigrationDiagnosticValue(desired[key])}
				failure = domain.WithMigrationParameters(failure, parameter)
			}
		}
		refusals = append(refusals, failure)
	}
	_, err := runtime.YardAdoptionProjects(ctx, instance)
	refusals = append(refusals, err)
	effective := make(map[string]map[string]string, len(instance.LocalDevices)+len(state.ProfileDevices))
	for name, device := range state.ProfileDevices {
		effective[name] = device
	}
	for name, device := range instance.LocalDevices {
		effective[name] = device
	}
	if !reflect.DeepEqual(effective, instance.Devices) {
		failure := runtime.adoptionRefusal("yard adoption refuses inconsistent expanded native devices")
		for _, name := range []string{"root", "eth0", "srv", "ssh", "subyard-e2e-routes"} {
			for _, key := range []string{"type", "pool", "source", "path", "bind", "listen", "connect", "readonly", "shift", "io.bus"} {
				observed, expected := instance.Devices[name][key], effective[name][key]
				if observed == expected {
					continue
				}
				installed, desired := domain.MigrationDiagnosticValue(observed), domain.MigrationDiagnosticValue(expected)
				if key == "source" || key == "pool" {
					if observed != "" {
						installed = "differs"
					}
					if expected != "" {
						desired = "differs"
					}
				}
				parameter := domain.MigrationParameter{Name: fmt.Sprintf("%s.%s", name, key), Installed: installed, Desired: desired}
				failure = domain.WithMigrationParameters(failure, parameter)
			}
		}
		refusals = append(refusals, failure)
	}
	return domain.CollectRefusals(refusals...)
}

// Incus authors these two contiguous unprivileged maps for its default
// non-isolated container. This validates supported shape, not historical creator
// identity or server-global subordinate-ID provenance. Every value stays bound.
func unprivilegedIDMap(value string) ([2]unprivilegedIDMapEntry, error) {
	var result [2]unprivilegedIDMapEntry
	var entries []unprivilegedIDMapEntry
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil || len(entries) != 2 {
		return result, errors.New("yard adoption requires canonical unprivileged UID/GID maps")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return result, errors.New("yard adoption refuses trailing ID-map data")
	}
	seen := map[bool]bool{}
	for _, entry := range entries {
		if entry.IsUID == entry.IsGID || seen[entry.IsUID] || entry.NSID != 0 || entry.HostID < 65536 || entry.MapRange < 65536 || entry.MapRange > 4294967295 || entry.HostID > 4294967295-entry.MapRange {
			return result, errors.New("yard adoption refuses noncanonical or privileged ID mapping")
		}
		seen[entry.IsUID] = true
		if entry.IsUID {
			result[0] = entry
		} else {
			result[1] = entry
		}
	}
	return result, nil
}

type unprivilegedIDMapEntry struct {
	IsUID    bool  `json:"Isuid"`
	IsGID    bool  `json:"Isgid"`
	HostID   int64 `json:"Hostid"`
	NSID     int64 `json:"Nsid"`
	MapRange int64 `json:"Maprange"`
}

func (runtime Runtime) adoptionPublicationPolicy(instance ports.InstanceInfo) (map[string]string, error) {
	definitions, err := runtime.profileDefinitions()
	if err != nil {
		return nil, err
	}
	result := map[string]string{}
	// Owner identity comes from the admitted context, never ambient YARD_NAME.
	environment := runtimeEnvironment(runtime.Environment)
	environment["YARD_NAME"] = runtime.Yard.YardName
	claimed := map[string]bool{}
	for _, definition := range definitions {
		if declaration := definition.InstancePublication; declaration != nil {
			for _, key := range []string{declaration.SchemaKey, declaration.RevisionKey} {
				if claimed[key] {
					return nil, errors.New("native publication ownership collision")
				}
				claimed[key] = true
			}
		}
		projection, err := definition.ProjectInstancePublication(instance.LocalConfig, instance.Config, environment)
		if err != nil {
			return nil, fmt.Errorf("yard adoption native publication: %w", err)
		}
		for key, value := range projection {
			result[key] = value
		}
	}
	return result, nil
}

func nativeIdentityValue(value string) string {
	if !domain.SafeID(value) {
		return "unavailable (empty or invalid native identifier)"
	}
	return config.QuoteMetadataPath(value)
}
