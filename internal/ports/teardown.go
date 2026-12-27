package ports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// teardownBindingFields are the native fields one teardown resource binding
// covers. Assessment and the apply-time live recheck share them; instances and
// volumes also bind their snapshot names; an image binds its bare fingerprint
// and a bucket its bare name.
var teardownBindingFields = map[string][]string{
	"instance":     {"name", "type", "created_at", "config", "devices", "profiles"},
	"profile":      {"name", "config", "devices", "description"},
	"host-profile": {"name", "config", "devices", "description"},
	"volume":       {"name", "type", "content_type", "config", "description"},
	"project":      {"name", "config", "description"},
	"network":      {"name", "type", "managed", "config", "description"},
	"pool":         {"name", "driver", "config", "description"},
	"image":        {"fingerprint"},
	"bucket":       {"name"},
}

// TeardownBindingFields returns the shared binding fields of a resource kind.
func TeardownBindingFields(kind string) []string { return teardownBindingFields[kind] }

// TeardownMissingField names an observed binding field that is absent.
type TeardownMissingField string

func (field TeardownMissingField) Error() string {
	return "missing teardown resource field " + string(field)
}

// TeardownBinding hashes exactly the shared binding fields of an observation.
func TeardownBinding(kind string, observed map[string]any) (string, error) {
	fields, known := teardownBindingFields[kind]
	if !known {
		return "", fmt.Errorf("unknown teardown resource kind %s", kind)
	}
	if kind == "instance" || kind == "volume" {
		fields = append(fields[:len(fields):len(fields)], "snapshots")
	}
	selected := make(map[string]any, len(fields))
	for _, field := range fields {
		value, present := observed[field]
		if !present {
			return "", TeardownMissingField(field)
		}
		selected[field] = value
	}
	var value any = selected
	if kind == "image" || kind == "bucket" {
		value = selected[fields[0]]
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

// teardownRestartKeys are the instance keys Incus itself rewrites whenever an
// instance stops or starts or the host boots. They describe the last run; the
// UUID, creation time and everything else that identifies an instance or its
// contents is not listed. Keys that change only with the host's own setup
// (idmap, vsock ID, NUMA nodes, SELinux context) are not listed either.
var teardownRestartKeys = []string{
	"volatile.last_state.power",      // set at start and stop; a host shutdown restores the running value
	"volatile.last_state.ready",      // removed when the daemon starts, false at stop
	"volatile.last_state.agent",      // VM agent connected or not
	"volatile.last_state.agent.once", // VM agent seen since the last start
	"volatile.vm.needs_reset",        // cleared at start
	"volatile.vm.hotplug.memory",     // memory added to the running VM, cleared at start
	"volatile.vm.rtc_adjustment",     // start folds the guest clock offset into it
	"volatile.vm.rtc_offset",         // cleared at start, follows the guest clock
}

// TeardownRestartBinding is the instance binding without the keys a restart
// rewrites, including the host interface name of each of its network devices.
func TeardownRestartBinding(observed map[string]any, config map[string]string, networkDevices []string) (string, error) {
	stable := maps.Clone(config)
	for _, key := range teardownRestartKeys {
		delete(stable, key)
	}
	for _, device := range networkDevices {
		delete(stable, "volatile."+device+".host_name")
	}
	observed = maps.Clone(observed)
	observed["config"] = stable
	return TeardownBinding("instance", observed)
}

// CapturedGrant is the SSH signing grant a plan showed. Revoke ends only that
// grant: one that replaced it makes the plan stale, and an ended one needs nothing.
type CapturedGrant struct {
	// Directory is the control directory of the yard's grants.
	Directory, State, Binding string
	Revoke                    func(context.Context) error
}

// Check refuses fresh unless it is the same grant or none is left.
func (grant *CapturedGrant) Check(fresh *CapturedGrant) error {
	if fresh == nil || grant.Directory != fresh.Directory || fresh.State != "locked" && grant.Binding != fresh.Binding {
		return domain.ErrPlanStale
	}
	return nil
}

// TeardownInventoryReader provides read-only identities at the physical owner.
// It is optional so generic Incus consumers need not implement deletion policy.
type TeardownInventoryReader interface {
	TeardownInventory(context.Context, string) ([]TeardownResource, error)
}

type TeardownResource struct {
	Kind          string                     `json:"kind"`
	Name          string                     `json:"name"`
	Pool          string                     `json:"pool,omitempty"`
	Binding       string                     `json:"binding"`
	SnapshotCount int                        `json:"snapshotCount,omitempty"`
	Path          string                     `json:"path,omitempty"`
	UsedBy        []string                   `json:"usedBy,omitempty"`
	Bindings      []string                   `json:"bindings,omitempty"`
	Owner         *InstallationResourceOwner `json:"owner,omitempty"`
	// RestartBinding is an instance's TeardownRestartBinding. Only a full
	// uninstall saves it, outside the resource.
	RestartBinding string `json:"-"`
	// Snapshots names the counted snapshots for diagnostics; Binding covers them.
	Snapshots []string `json:"-"`
	// Observed holds the bound fields of a project or profile, so that the
	// binding after an approved change to them can be computed. It may hold
	// private settings and is never saved or shown.
	Observed map[string]any `json:"-"`
}

type InstallationResourceOwner struct {
	UID        string
	DataHome   string
	ConfigHome string
	Context    *domain.Context
}

type InstallationSharedReader interface {
	InstallationSharedInventory(context.Context, string, string) ([]TeardownResource, error)
}

// TeardownArtifact binds an approved path to metadata only, never file contents.
type TeardownArtifact struct {
	Path       string
	Binding    string
	Entries    []ArtifactEntry
	Opaque     bool              `json:",omitempty"`
	Exclusions []string          `json:",omitempty"`
	Category   string            `json:",omitempty"`
	Preserved  []string          `json:",omitempty"`
	Resource   *TeardownResource `json:",omitempty"`
	Scoped     bool              `json:",omitempty"`
	OwnedPaths []string          `json:",omitempty"`
	Namespaces []ArtifactEntry   `json:",omitempty"`
	Mutable    bool              `json:",omitempty"`
}

// ArtifactEntry is the original metadata observed by the native exact guard.
type ArtifactEntry struct {
	Path     string
	Mode     uint32
	Size     int64
	Modified int64
	Device   uint64
	Inode    uint64
	UID      uint32
	GID      uint32
	Changed  int64
	Link     string
}

// ArtifactBindings keeps the existing bounded environment transport metadata-
// independent. Full cleanup resolves original entries from its protected plan.
type TeardownArtifactBinding struct {
	Path    string
	Binding string
}

func ArtifactBindings(artifacts []TeardownArtifact) []TeardownArtifactBinding {
	bindings := make([]TeardownArtifactBinding, len(artifacts))
	for i, artifact := range artifacts {
		bindings[i] = TeardownArtifactBinding{Path: artifact.Path, Binding: artifact.Binding}
	}
	return bindings
}

// TeardownPlanStaleExitCode carries the physical guard's typed refusal through
// shell and profile-service subprocesses without parsing their diagnostics.
const TeardownPlanStaleExitCode = 75

// Accepts reports whether current is the approved resource. The host profile may lack
// the devices that removing the shared bridge or pool takes out of it first.
func (approved TeardownResource) Accepts(current TeardownResource) bool {
	return current.Binding == approved.Binding || slices.Contains(approved.Bindings, current.Binding)
}

// CheckTeardownResources permits disappearing approved resources, never added
// identities or altered ownership/content metadata before destructive apply.
func CheckTeardownResources(approved, current []TeardownResource) error {
	original := make(map[string]TeardownResource, len(approved))
	for _, resource := range approved {
		original[resource.Kind+"/"+resource.Pool+"/"+resource.Name] = resource
	}
	for _, resource := range current {
		if !original[resource.Kind+"/"+resource.Pool+"/"+resource.Name].Accepts(resource) {
			return fmt.Errorf("%w: teardown resource identities or binding changed", domain.ErrPlanStale)
		}
	}
	return nil
}

// Shared infrastructure is observed separately from project-owned resources.
type TeardownSharedInventoryReader interface {
	TeardownSharedInventory(context.Context, string, string) ([]TeardownResource, error)
}

// InstallationYardReader discovers registered and partially created projects
// through persisted installation ownership, without deriving deletion targets
// from names or the current configuration defaults.
type InstallationYardReader interface {
	InstallationYards(context.Context) ([]InstallationYard, error)
}

type InstallationYard struct {
	Adopted     bool
	Context     *domain.Context
	Project     string
	Name        string
	Instance    string
	OperatorUID string
	DataHome    string
	ConfigHome  string
	HostBase    string
	Bridge      string
	Pool        string
	Volume      string
	StoragePool string
	StoragePath string
}

// InstallationOwner identifies one Subyard installation by the operator and
// roots recorded on the Incus projects it created.
type InstallationOwner struct {
	UID        string
	DataHome   string
	ConfigHome string
}

// InstallationProject is one Incus project that carries the installation
// marker, with its recorded owner. Owner fields may be empty on old projects.
type InstallationProject struct {
	Project string
	Owner   InstallationOwner
}

// InstallationProjectReader lists installation-marked projects without
// validating the rest of their ownership metadata.
type InstallationProjectReader interface {
	InstallationProjects(context.Context) ([]InstallationProject, error)
}

// RetainsShared reports whether a teardown of yard current keeps the shared
// bridge, pool and host profile: another local yard is registered, the saved
// network policy binds the yard to an address on the bridge, an Incus
// instance survives, or anything but the default profile uses the bridge or
// pool among resources.
func RetainsShared(current string, registered []domain.Context, bound bool, survivors int, resources []TeardownResource) bool {
	if bound || survivors != 0 || HasOtherRegisteredLocalYard(current, registered) {
		return true
	}
	for _, resource := range resources {
		if resource.Kind == "pool" || resource.Kind == "network" {
			for _, consumer := range resource.UsedBy {
				if !strings.HasPrefix(consumer, "/1.0/profiles/default") {
					return true
				}
			}
		}
	}
	return false
}

// HasOtherRegisteredLocalYard reports a registered local yard other than
// current and the default yard.
func HasOtherRegisteredLocalYard(current string, yards []domain.Context) bool {
	for _, yard := range yards {
		if yard.AccessKind == domain.AccessLocal &&
			yard.YardName != "default" && yard.YardName != current {
			return true
		}
	}
	return false
}
