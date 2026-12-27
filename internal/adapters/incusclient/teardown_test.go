package incusclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestTeardownRejectsSharedDefaultProject(t *testing.T) {
	for _, project := range []string{"", "default"} {
		if _, err := New("unused").TeardownInventory(context.Background(), project); err == nil {
			t.Fatal("shared default project accepted")
		}
	}
}

func TestPhysicalTeardownGuardMatchesCapturedMetadataAndSnapshots(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	root := testkit.TempDir(t)
	observed := map[string]any{"name": "yard", "type": "container", "created_at": "2026-10-03T12:00:00.123456789Z", "config": map[string]string{"user.description": "<safe>"}, "devices": map[string]any{}, "profiles": []string{"default"}, "snapshots": []string{"approved"}}
	payload, err := json.Marshal(observed)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	resources := []ports.TeardownResource{{Kind: "instance", Name: "yard", Binding: hex.EncodeToString(digest[:])}}
	inventory, err := json.Marshal(resources)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(observed)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "instance.json")
	testkit.WriteFile(t, data, raw, 0o600)
	snapshots := filepath.Join(root, "snapshots.json")
	testkit.WriteFile(t, snapshots, []byte(`["/1.0/instances/yard/snapshots/approved?project=fixture"]`), 0o600)
	fake := filepath.Join(root, "incus")
	testkit.WriteFile(t, fake, []byte("#!/bin/sh\ncase \"$2\" in */snapshots\\?*) cat \"$SNAPSHOT_DATA\";; *) cat \"$INSTANCE_DATA\";; esac\n"), 0o700)
	// The native guard checks the bindings this adapter produced.
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("INSTANCE_DATA", data)
	t.Setenv("SNAPSHOT_DATA", snapshots)
	var output []byte
	run := func(args ...string) error {
		t.Setenv("SUBYARD_TEARDOWN_INVENTORY", string(inventory))
		var combined bytes.Buffer
		code := uninstall.RunGuard(args, nil, &combined, &combined)
		output = combined.Bytes()
		if code != 0 {
			return guardExit(code)
		}
		return nil
	}
	if err := run("guard", "instance", "yard", "fixture"); err != nil {
		t.Fatalf("captured physical metadata was rejected: %v", err)
	}
	if err := run("guard-all", "fixture"); err != nil || len(output) != 0 {
		t.Fatal("unchanged aggregate guard did not remain silent", err)
	}
	if err := run("guard", "instance", "unapproved", "fixture"); err == nil {
		t.Fatal("unapproved physical deletion target accepted")
	}
	testkit.WriteFile(t, snapshots, []byte(`["/1.0/instances/yard/snapshots/approved", "/1.0/instances/yard/snapshots/new"]`), 0o600)
	if err := run("guard", "instance", "yard", "fixture"); err == nil {
		t.Fatal("newly created snapshot expanded physical deletion")
	}
	assertRefusal := func(wanted string) {
		t.Helper()
		err := run("guard-all", "fixture")
		if err != guardExit(1) || !strings.HasPrefix(string(output), "plan_stale: ") || !strings.Contains(string(output), wanted) || strings.Contains(string(output), "synthetic-private") {
			t.Fatal("aggregate guard lost its refusal or safe diagnostic")
		}
	}
	assertRefusal("instance resource 1: teardown resource changed after confirmation")
	delete(observed, "config")
	observed["private-fixture"] = "synthetic-private-field-value"
	raw, _ = json.Marshal(observed)
	testkit.WriteFile(t, data, raw, 0600)
	assertRefusal("missing teardown resource field config")
	testkit.WriteFile(t, fake, []byte("#!/bin/sh\nprintf synthetic-private-query-output\nprintf synthetic-private-query-error >&2\nexit 23\n"), 0700)
	assertRefusal("subprocess exited with status 23")
	inventory = []byte(`[{"kind":"synthetic-private-kind"}]`)
	assertRefusal("inventory: invalid teardown resource kind")
}

type guardExit int

func (code guardExit) Error() string { return "teardown guard exit " + strconv.Itoa(int(code)) }

func TestTeardownResourceContainment(t *testing.T) {
	approved := []ports.TeardownResource{{Kind: "volume", Pool: "pool", Name: "owned", Binding: strings.Repeat("a", 64)}}
	if err := ports.CheckTeardownResources(approved, nil); err != nil {
		t.Fatal(err)
	}
	current := append(append([]ports.TeardownResource{}, approved...), ports.TeardownResource{Kind: "volume", Pool: "pool", Name: "new", Binding: strings.Repeat("b", 64)})
	if err := ports.CheckTeardownResources(approved, current); err == nil {
		t.Fatal("new volume approved for physical deletion")
	}
	profile := ports.TeardownResource{Kind: "host-profile", Name: "default", Binding: "original", Bindings: []string{"without eth0"}}
	for binding, want := range map[string]bool{"original": true, "without eth0": true, "foreign": false} {
		current := profile
		current.Binding = binding
		if err := ports.CheckTeardownResources([]ports.TeardownResource{profile}, []ports.TeardownResource{current}); (err == nil) != want {
			t.Fatalf("host profile %q: %v", binding, err)
		}
	}
}

// A restart binding survives exactly what Incus rewrites when an instance stops
// or starts or the host boots; the binding itself still sees every change.
func TestTeardownInventoryRecognizesARestartedInstance(t *testing.T) {
	server, err := testkit.NewIncusServer(testkit.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	server.SetProject("project-a", map[string]any{"name": "project-a", "config": map[string]string{"features.profiles": "false", "features.storage.volumes": "false"}})
	read := func(t *testing.T, change func(instance map[string]any, config map[string]string)) ports.TeardownResource {
		t.Helper()
		config := map[string]string{
			"boot.autostart": "false", "volatile.uuid": "uuid-a", "volatile.uuid.generation": "uuid-a", "volatile.base_image": "image-a",
			"volatile.idmap.base": "0", "volatile.idmap.current": "[map]", "volatile.idmap.next": "[map]", "volatile.last_state.idmap": "[]",
			"volatile.eth0.hwaddr": "00:16:3e:00:00:01", "volatile.eth0.host_name": "vethrunning", "volatile.last_state.power": "RUNNING",
		}
		instance := map[string]any{"name": "yard", "type": "container", "status": "Running", "created_at": "2026-10-03T12:00:00.123456789Z",
			"config": config, "devices": map[string]any{"root": map[string]string{"type": "disk", "path": "/"}}, "profiles": []string{"default"},
			"expanded_devices": map[string]any{"root": map[string]string{"type": "disk", "path": "/"}, "eth0": map[string]string{"type": "nic", "network": "bridge"}}}
		if change != nil {
			change(instance, config)
		}
		server.SetInstance("project-a", "yard", instance)
		resources, err := New(server.SocketPath).TeardownInventory(t.Context(), "project-a")
		if err != nil {
			t.Fatal(err)
		}
		for _, resource := range resources {
			if resource.Kind == "instance" {
				return resource
			}
		}
		t.Fatal("instance is missing from the inventory")
		return ports.TeardownResource{}
	}
	set := func(values ...string) func(map[string]any, map[string]string) {
		return func(_ map[string]any, config map[string]string) {
			for index := 0; index < len(values); index += 2 {
				if values[index+1] == "" {
					delete(config, values[index])
				} else {
					config[values[index]] = values[index+1]
				}
			}
		}
	}
	approved := read(t, nil)
	for name, change := range map[string]func(map[string]any, map[string]string){
		"stopped":                   set("volatile.eth0.host_name", "", "volatile.last_state.power", "STOPPED", "volatile.last_state.ready", "false"),
		"stopped by the host":       set("volatile.eth0.host_name", ""),
		"started again":             set("volatile.eth0.host_name", "vethother"),
		"marked ready by the guest": set("volatile.last_state.ready", "true"),
		"restarted VM": set("volatile.last_state.agent", "Started", "volatile.last_state.agent.once", "true",
			"volatile.vm.needs_reset", "true", "volatile.vm.hotplug.memory", "{}", "volatile.vm.rtc_adjustment", "3", "volatile.vm.rtc_offset", "1"),
	} {
		if live := read(t, change); live.Binding == approved.Binding || live.RestartBinding != approved.RestartBinding {
			t.Errorf("%s: changed binding=%t, recognized=%t", name, live.Binding != approved.Binding, live.RestartBinding == approved.RestartBinding)
		}
	}
	for name, change := range map[string]func(map[string]any, map[string]string){
		"UUID":            set("volatile.uuid", "uuid-b"),
		"generation":      set("volatile.uuid.generation", "uuid-b"),
		"image":           set("volatile.base_image", "image-b"),
		"MAC address":     set("volatile.eth0.hwaddr", "00:16:3e:00:00:02"),
		"root ID map":     set("volatile.last_state.idmap", "[map]"),
		"current ID map":  set("volatile.idmap.current", "[other]"),
		"unknown state":   set("volatile.last_state.other", "1"),
		"other host name": set("volatile.eth1.host_name", "vethrunning"),
		"disk host name":  set("volatile.root.host_name", "vethrunning"),
		"owner setting":   set("user.subyard.name", "other"),
		"creation time": func(instance map[string]any, _ map[string]string) {
			instance["created_at"] = "2026-10-03T12:00:01Z"
		},
		"device": func(instance map[string]any, _ map[string]string) {
			instance["devices"] = map[string]any{"root": map[string]string{"type": "disk", "path": "/", "size": "1GiB"}}
		},
		"profile": func(instance map[string]any, _ map[string]string) { instance["profiles"] = []string{"other"} },
	} {
		if live := read(t, change); live.Binding == approved.Binding || live.RestartBinding == approved.RestartBinding {
			t.Errorf("changed %s was taken for a restart", name)
		}
	}
	if payload, err := json.Marshal(approved); err != nil || strings.Contains(string(payload), approved.RestartBinding) {
		t.Fatalf("restart binding entered the guard inventory: %v", err)
	}
}

// The retained project and profile carry the observation the network removal
// plan needs to compute their binding after its cleanup.
func TestTeardownInventoryBindsTheNetworkPolicyCleanup(t *testing.T) {
	ctx := t.Context()
	fake := newNetworkIncusServer(t)
	fake.projects["project-a"] = fakeProject{ETag: "project-v1", Description: "fixture", Config: map[string]string{
		"features.images": "false", "features.storage.volumes": "false", "restricted": "true", "restricted.networks.access": "incusbr0",
	}}
	fake.profiles["project-a/default"] = fakeProfile{ETag: "profile-v1", Description: "fixture", Config: map[string]string{}, Devices: map[string]map[string]string{
		"eth0": {"type": "nic", "network": "incusbr0", "security.acls": "fixture-acl"},
		"root": {"type": "disk", "path": "/", "pool": "default"},
	}}
	client := New(fake.socket)
	yard := yardnetwork.Yard{Name: "yard", Project: "project-a", Instance: "yard", Network: "incusbr0"}
	original := map[string]string{"type": "nic", "network": "incusbr0"}
	plan := yardnetwork.RemovalPlan{Yard: yard, Stored: yardnetwork.StoredPolicy{Policy: yardnetwork.Policy{
		Bindings: []yardnetwork.Binding{{Yard: yard, OriginalNIC: original}},
	}}}
	before, err := client.TeardownInventory(ctx, yard.Project)
	if err != nil {
		t.Fatal(err)
	}
	// A saved uninstall plan keeps only this state, from which a resume
	// rebuilds the approved bindings.
	state, err := client.ReconcileState(ctx, yard.Project, yard.Instance, "default", "srv", yard.Network)
	if err != nil {
		t.Fatal(err)
	}
	for index, observed := range []map[string]any{
		{"name": "default", "description": "fixture", "config": state.ProfileConfig, "devices": state.ProfileDevices},
		{"name": yard.Project, "description": "fixture", "config": state.ProjectConfig},
	} {
		if binding, err := ports.TeardownBinding(before[index].Kind, observed); err != nil || binding != before[index].Binding {
			t.Errorf("%s: the saved state does not rebuild the approved binding: %v", before[index].Kind, err)
		}
	}
	observed := yardnetwork.ObservedYard{Yard: yard, ProjectFound: true, ProfileFound: true, ProjectETag: "project-v1", ProfileETag: "profile-v1"}
	if err := client.WriteProfileNIC(ctx, observed, original); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteProjectNetworks(ctx, observed, ""); err != nil {
		t.Fatal(err)
	}
	after, err := client.TeardownInventory(ctx, yard.Project)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("inventory has %d and %d resources, want the profile and the project", len(before), len(after))
	}
	for index, kind := range []string{"profile", "project"} {
		if before[index].Kind != kind || after[index].Kind != kind {
			t.Fatalf("resource %d is not the %s", index, kind)
		}
		retained, err := plan.RetainedBinding(before[index])
		if err != nil {
			t.Errorf("%s: %v", kind, err)
		} else if before[index].Binding == after[index].Binding || retained != after[index].Binding {
			t.Errorf("%s: retained binding does not match the cleaned resource", kind)
		}
	}
}
