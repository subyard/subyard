package testvms_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestDisabledBackendPublication(t *testing.T) {
	payload, err := os.ReadFile("profile.json")
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := profile.Decode("test-vms", payload)
	if err != nil {
		t.Fatal(err)
	}
	data, err := metadata.Data()
	if err != nil {
		t.Fatal(err)
	}
	owner := profile.Definition{Name: "test-vms", InstancePublication: data.InstancePublication}
	environment := map[string]string{"NESTED_E2E_VMS": "0", "E2E_VM_IMAGE": "images:debian/13/cloud", "E2E_VM_CPU": "2", "E2E_VM_MEMORY": "4GiB", "E2E_VM_DISK": "20GiB", "E2E_VM_SLOT_COUNT": "2", "E2E_VM_BOOT_TIMEOUT": "300", "YARD_NAME": "default", "E2E_DISK_BUDGET": "0GiB", "E2E_CACHE_BUDGET": "24GiB", "E2E_DISK_RESERVE": "5GiB", "E2E_MEMORY_RESERVE": "4GiB", "E2E_VM_OVERHEAD": "512MiB", "E2E_VM_MAX_CPU": "auto", "E2E_VM_MAX_MEMORY": "12GiB", "E2E_VM_MAX_DISK": "100GiB"}
	// Exact constructor envelope published in v0.8.0 backend.state. The image
	// colon is part of the setting, not a field boundary. Budget fields were
	// absent in that disabled backend, not historically enforced.
	old := "0:" + strings.Repeat("a", 64) + ":images:debian/13/cloud:2:4GiB:20GiB:2:300:default"
	budgeted := "0:" + strings.Repeat("c", 64) + ":images:debian/13/cloud:2:4GiB:20GiB:2:300:default:0GiB:24GiB:5GiB:4GiB:512MiB"
	current := "0:" + strings.Repeat("b", 64) + ":images:debian/13/cloud:2:4GiB:20GiB:2:300:default:0GiB:24GiB:5GiB:4GiB:512MiB:auto:12GiB:100GiB"
	schemaKey, revisionKey := data.InstancePublication.SchemaKey, data.InstancePublication.RevisionKey
	catalog, err := config.LoadCatalog("../../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"0", "1"} {
		for _, recipe := range []string{old, budgeted, current} {
			t.Run("observed-mode-"+mode+"-"+strings.SplitN(recipe, ":", 3)[1][:1], func(t *testing.T) {
				env := maps.Clone(environment)
				env["NESTED_E2E_VMS"] = mode
				marker := map[string]string{schemaKey: "1", revisionKey: mode + recipe[1:]}
				validate := func(name, value string) error { return catalog.ValidateSetting(config.ScopeYard, name, value, false) }
				observed, err := owner.ObserveInstancePublication(marker, marker, env, validate)
				if err != nil || !strings.Contains(observed[revisionKey], `"Disabled":"`+mode+`"`) {
					t.Fatalf("owned publication refused: %v", err)
				}
				if mode == "1" {
					if _, err := owner.ProjectInstancePublication(marker, marker, env); err == nil {
						t.Fatal("strict disabled projection admitted an enabled recipe")
					}
				}
				for _, change := range []string{"mode", "partial", "identity", "unknown"} {
					local, effective, changed := maps.Clone(marker), maps.Clone(marker), maps.Clone(env)
					switch change {
					case "mode":
						changed["NESTED_E2E_VMS"] = "1"
						if mode == "1" {
							changed["NESTED_E2E_VMS"] = "0"
						}
					case "partial":
						delete(local, schemaKey)
					case "identity":
						changed["YARD_NAME"] = "foreign"
					case "unknown":
						changed["NESTED_E2E_VMS"] = "2"
						local[revisionKey] = "2" + recipe[1:]
						effective[revisionKey] = local[revisionKey]
					}
					if _, err := owner.ObserveInstancePublication(local, effective, changed, validate); err == nil {
						t.Fatal("unsafe observed publication accepted", change)
					}
				}
			})
		}
	}
	project := func(marker string, env map[string]string) (map[string]string, error) {
		values := map[string]string{schemaKey: "1", revisionKey: marker}
		return owner.ProjectInstancePublication(values, values, env)
	}
	environment["E2E_BROKER_SOURCE"] = "default"
	if _, err := project(current, environment); err != nil {
		t.Fatal("explicit own source refused", err)
	}
	delete(environment, "E2E_BROKER_SOURCE")
	before, err := project(old, environment)
	if err != nil {
		t.Fatal("native old producer refused", err)
	}
	for _, producer := range []string{budgeted, current} {
		after, err := project(producer, environment)
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("newer producer changed stable settings", err)
		}
	}
	if before[schemaKey] != "1" || strings.Contains(before[revisionKey], strings.Repeat("a", 64)) {
		t.Fatal("schema lost or release hash retained")
	}
	for _, setting := range data.InstancePublication.Settings {
		if !strings.Contains(before[revisionKey], `"`+setting.Name+`"`) {
			t.Fatal("canonical setting omitted", setting.Name)
		}
	}
	for _, kind := range []string{"partial", "schema", "enabled", "uppercase", "trailing", "oversized", "bad-hash", "effective-only", "expanded-drift", "old-custom-budget", "foreign-source", "matching-foreign-source"} {
		t.Run(kind, func(t *testing.T) {
			local := map[string]string{schemaKey: "1", revisionKey: current}
			effective := map[string]string{schemaKey: "1", revisionKey: current}
			env := map[string]string{}
			for key, value := range environment {
				env[key] = value
			}
			switch kind {
			case "partial":
				delete(local, revisionKey)
				delete(effective, revisionKey)
			case "schema":
				local[schemaKey] = "2"
				effective[schemaKey] = "2"
			case "enabled":
				local[revisionKey] = "1" + current[1:]
				effective[revisionKey] = local[revisionKey]
			case "uppercase":
				local[revisionKey] = strings.ToUpper(current)
				effective[revisionKey] = local[revisionKey]
			case "trailing":
				local[revisionKey] += ":unknown"
				effective[revisionKey] = local[revisionKey]
			case "oversized":
				local[revisionKey] = strings.Repeat("x", 8193)
				effective[revisionKey] = local[revisionKey]
			case "bad-hash":
				local[revisionKey] = "0:invalid:" + strings.SplitN(current, ":", 3)[2]
				effective[revisionKey] = local[revisionKey]
			case "effective-only":
				delete(local, schemaKey)
				delete(local, revisionKey)
			case "expanded-drift":
				effective[revisionKey] = old
			case "old-custom-budget":
				local[revisionKey] = old
				effective[revisionKey] = old
				env["E2E_CACHE_BUDGET"] = "48GiB"
			case "foreign-source", "matching-foreign-source":
				env["E2E_BROKER_SOURCE"] = "foreign"
				if kind == "matching-foreign-source" {
					local[revisionKey] = strings.Replace(current, ":default:", ":foreign:", 1)
					effective[revisionKey] = local[revisionKey]
				}
			}
			if _, err := owner.ProjectInstancePublication(local, effective, env); err == nil {
				t.Fatal("unsafe publication accepted", kind)
			}
		})
	}
	for _, setting := range data.InstancePublication.Settings {
		t.Run(setting.Name, func(t *testing.T) {
			env := map[string]string{}
			for key, value := range environment {
				env[key] = value
			}
			env[setting.Name] = "changed"
			if _, err := project(current, env); err == nil {
				t.Fatal("changed setting accepted", setting.Name)
			}
		})
	}
	none, err := owner.ProjectInstancePublication(nil, nil, environment)
	if err != nil || len(none) != 0 {
		t.Fatal("absence gained metadata authority", err)
	}
	values := map[string]string{schemaKey: "1", revisionKey: current, "user.subyard.host_memory": "v1"}
	projected, err := owner.ProjectInstancePublication(values, values, environment)
	if err != nil {
		t.Fatal(err)
	}
	if _, owned := projected["user.subyard.host_memory"]; owned || len(projected) != 2 {
		t.Fatal("publication declaration claimed host access")
	}
}

// The shipped declaration must admit the marker an old disabled backend left.
func TestDisabledBackendHistoricalMarkerEntersAdoptionAsFound(t *testing.T) {
	definitions, err := profile.Load("../../..")
	if err != nil {
		t.Fatal(err)
	}
	var owner *profile.Definition
	for index := range definitions {
		if definitions[index].Name == "test-vms" {
			owner = &definitions[index]
		}
	}
	if owner == nil || owner.InstancePublication == nil {
		t.Fatal("test-vms publication declaration is missing")
	}
	const key = "user.subyard.test_vms_revision"
	marker := map[string]string{key: "0:" + strings.Repeat("a", 64) + ":" + strings.Repeat("b", 64) + ":4"}
	accept := func(string, string) error { return nil }
	observed, err := owner.ObserveInstancePublication(marker, marker, map[string]string{"NESTED_E2E_VMS": "0"}, accept)
	if err != nil || observed[key] != marker[key] {
		t.Fatalf("disabled backend marker refused: %#v %v", observed, err)
	}
	if _, err := owner.ObserveInstancePublication(marker, marker, map[string]string{"NESTED_E2E_VMS": "1"}, accept); err == nil {
		t.Fatal("enabled backend admitted a historical disabled marker")
	}
	if _, err := owner.ProjectInstancePublication(marker, marker, map[string]string{"NESTED_E2E_VMS": "0"}); err == nil {
		t.Fatal("strict continuation admitted a historical disabled marker")
	}
}

// Legacy continuation binds the disabled backend's published recipe to the
// settings this release resolves. A marker that a supported earlier release
// published with its shipped defaults must still project, so changing the
// shipped default of a published setting breaks continuation of every such
// yard. The fields below are the defaults the v0.28.0 anchor published.
func TestAnchorPublishedDefaultsProjectUnderShippedDefaults(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", "..", ".."))
	definitions, err := profile.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(definitions, func(definition profile.Definition) bool { return definition.Name == "test-vms" })
	if index < 0 || definitions[index].InstancePublication == nil {
		t.Fatal("test-vms publication declaration is missing")
	}
	owner := definitions[index]
	home := testkit.TempDir(t)
	loaded, err := config.Load(config.LoadOptions{RepositoryRoot: root, OperatorHome: home, YardName: "default", Environment: map[string]string{"SUBYARD_CONFIG_HOME": filepath.Join(home, "config")}})
	if err != nil {
		t.Fatal(err)
	}
	environment := maps.Clone(loaded.Environment)
	// Continuation projects only a disabled backend, and binds the owner to
	// the admitted yard name.
	environment["NESTED_E2E_VMS"], environment["YARD_NAME"] = "0", "default"
	// The anchor shipped E2E_VM_CPU=auto: two thirds of the host CPUs, 1 to 4.
	cpu := min(4, max(1, runtime.NumCPU()*2/3))
	anchor := strings.Join([]string{"0", strings.Repeat("a", 64), "images:debian/13/cloud", strconv.Itoa(cpu), "4GiB", "20GiB", "2", "300", "default", "0GiB", "24GiB", "5GiB", "4GiB", "512MiB"}, ":")
	marker := map[string]string{owner.InstancePublication.SchemaKey: "1", owner.InstancePublication.RevisionKey: anchor}
	projected, err := owner.ProjectInstancePublication(marker, marker, environment)
	if err != nil {
		t.Fatalf("anchor-published defaults no longer project under the shipped defaults: %v", err)
	}
	// Continuation grants hash this canonical recipe; it must keep the anchor's values.
	var canonical struct{ Settings map[string]string }
	if err := json.Unmarshal([]byte(projected[owner.InstancePublication.RevisionKey]), &canonical); err != nil || canonical.Settings["E2E_VM_OVERHEAD"] != "512MiB" || canonical.Settings["E2E_VM_CPU"] != strconv.Itoa(cpu) {
		t.Fatalf("canonical recipe changed the anchor's published settings: %v %v", canonical.Settings, err)
	}
}
