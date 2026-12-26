package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

func unmarkedYardFixture(t *testing.T) (reconcileruntime.Runtime, *testkit.Incus) {
	t.Helper()
	root := testkit.TempDir(t)
	yard := domain.Context{YardName: "default", AccessKind: domain.AccessLocal, YardKind: domain.YardContainer, IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0", SSHPort: 2222, Paths: domain.RuntimePaths{OperatorHome: root, ConfigHome: filepath.Join(root, "config"), DataHome: filepath.Join(root, "data"), HostBase: filepath.Join(root, "host")}}
	for _, directory := range []string{yard.Paths.ConfigHome, yard.Paths.DataHome} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	instance := ports.InstanceInfo{Name: "yard", Project: "subyard", Type: domain.YardContainer, Status: "running", Config: map[string]string{"volatile.uuid": "native-uuid", "user.subyard.managed": "true", "user.subyard.initialized": "true", "user.subyard.desired_power": "running", "user.subyard.name": "default", "user.subyard.bridge": "incusbr0", "boot.autostart": "false"}}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": instance}, Reconcile: ports.ReconcileState{ProjectFound: true, ProfileFound: true, InstanceFound: true, VolumeFound: true, Instance: instance, ProjectConfig: map[string]string{"restricted": "true", "restricted.containers.nesting": "allow", "restricted.containers.privilege": "unprivileged", "restricted.containers.interception": "block", "restricted.devices.disk": "allow", "restricted.devices.unix-char": "allow", "restricted.devices.proxy": "allow"}, ProfileDevices: map[string]map[string]string{"root": {"type": "disk", "path": "/", "pool": "default"}, "eth0": {"type": "nic", "network": "incusbr0"}}}}
	for _, entry := range []ports.TeardownResource{{Kind: "project", Name: "subyard"}, {Kind: "profile", Name: "default"}, {Kind: "instance", Name: "yard"}, {Kind: "volume", Name: "yard-srv", Pool: "default"}} {
		entry.Binding = strings.Repeat("1", 64)
		incus.TeardownResources = append(incus.TeardownResources, entry)
	}
	runtime := reconcileruntime.Runtime{Yard: yard, Incus: incus, NetworkPolicy: unmarkedNetworkFixture{}, Environment: []string{"SUBYARD_HOME=" + yard.Paths.DataHome, "SUBYARD_CONFIG_HOME=" + yard.Paths.ConfigHome, "HOST_MOUNTS=host-memory:/mnt/host/memory:rw:0770", "SHIFT_MODE=shift"}}
	canonicalInstanceFixture(runtime, incus)
	return runtime, incus
}

// The fixture models the devices authored by the historical default container
// scripts; it does not approve the observed test device inventory.
func canonicalInstanceFixture(runtime reconcileruntime.Runtime, incus *testkit.Incus) {
	env := environmentMap(runtime.Environment)
	instance := incus.Reconcile.Instance
	instance.Config["security.nesting"] = "true"
	instance.Config["volatile.idmap.base"] = "0"
	instance.Config["volatile.idmap.current"] = `[{"Isuid":true,"Isgid":false,"Hostid":1000000,"Nsid":0,"Maprange":65536},{"Isuid":false,"Isgid":true,"Hostid":1000000,"Nsid":0,"Maprange":65536}]`
	instance.Config["volatile.idmap.next"] = instance.Config["volatile.idmap.current"]
	for key, setting := range map[string]string{"limits.cpu": "LIMITS_CPU", "limits.memory": "LIMITS_MEMORY"} {
		if env[setting] != "" {
			instance.Config[key] = env[setting]
		}
	}
	instance.LocalConfig = maps.Clone(instance.Config)
	pool, volume := runtime.SRVPool, runtime.SRVVolume
	if pool == "" {
		pool = "default"
	}
	if volume == "" {
		volume = "yard-srv"
	}
	instance.LocalDevices = map[string]map[string]string{
		"srv":                {"type": "disk", "pool": pool, "source": volume, "path": "/srv"},
		"subyard-e2e-routes": {"type": "disk", "source": filepath.Join(runtime.Yard.Paths.DataHome, "e2e", "routes"), "path": "/var/lib/subyard/e2e-routes", "readonly": "true"},
		"ssh":                {"type": "proxy", "bind": "host", "listen": "tcp:127.0.0.1:" + strconv.Itoa(runtime.Yard.SSHPort), "connect": "tcp:127.0.0.1:22"},
	}
	for _, entry := range strings.Fields(env["HOST_MOUNTS"]) {
		parts := strings.Split(entry, ":")
		device := map[string]string{"type": "disk", "source": filepath.Join(runtime.Yard.Paths.HostBase, parts[0]), "path": parts[1]}
		if parts[2] == "ro" {
			device["readonly"] = "true"
		}
		if env["SHIFT_MODE"] != "acl" {
			device["shift"] = "true"
		}
		instance.LocalDevices[parts[0]] = device
	}
	instance.Devices = map[string]map[string]string{}
	for name, device := range incus.Reconcile.ProfileDevices {
		instance.Devices[name] = maps.Clone(device)
	}
	for name, device := range instance.LocalDevices {
		instance.Devices[name] = maps.Clone(device)
	}
	incus.Reconcile.Instance = instance
	incus.Instances = map[string]ports.InstanceInfo{instance.Project + "/" + instance.Name: instance}
}

func installedUnmarkedFixture(t *testing.T, implicitDefault ...bool) (*CLI, *setup.Execution, *testkit.Incus, string) {
	t.Helper()
	program, _, configHome := completedSelectionAuthoringFixture(t)
	options := program.options
	options.Environment = environmentList(program.settingsService().SourceEnvironment(), nil)
	program = mustNew(t, options)
	program.options.Stdin = strings.NewReader("no\n")
	program.promptInputTerminal = func() bool { return true }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	path, err := settings.ScalarPath(loaded, config.ScopeYard)
	if err != nil {
		t.Fatal(err)
	}
	if len(implicitDefault) != 0 && implicitDefault[0] {
		// Published v0.8 default init consumes host config and does not author a
		// per-yard registration. Match the owning physical predecessor producer.
		writeConfigCommandFile(t, filepath.Join(configHome, "config.env"), "AGENTS=none\nBASE_IMAGE=subyard-e2e-debian-13-container\nBASE_IMAGE_FALLBACK=subyard-e2e-debian-13-container\nDEV_UID=2000\n")
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatal("implicit old default unexpectedly has a registration", err)
		}
	} else if _, err := os.Stat(path); os.IsNotExist(err) {
		writeConfigCommandFile(t, path, "SSH_PORT=2240\n")
	}
	program.env = environmentMap(program.options.Environment)
	loaded, err = program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	runtimeRoot := program.env["YARD_RUNTIME_ROOT"]
	installation := uninstall.Installation{Schema: 1, OperatorUID: uint32(os.Getuid()), DataHome: loaded.Context.Paths.DataHome, ConfigHome: configHome, RuntimeRoot: runtimeRoot, CacheRoot: filepath.Join(loaded.Context.Paths.DataHome, "releases")}
	payload, _ := json.Marshal(installation)
	writeProfileTestFile(t, filepath.Join(runtimeRoot, "installation.json"), payload, 0600)
	hostID, err := configsync.EnsureHostID(configHome, loaded.Environment)
	if err != nil {
		t.Fatal(err)
	}
	runtime, incus := unmarkedYardFixture(t)
	runtime.Yard = loaded.Context
	runtime.RepositoryRoot = program.options.RepositoryRoot
	runtime.Environment = environmentList(loaded.Environment, nil)
	instance := incus.Reconcile.Instance
	instance.Name = loaded.Context.YardInstanceName
	instance.Project = loaded.Context.IncusProject
	instance.Type = loaded.Context.YardKind
	instance.Config["user.subyard.name"] = loaded.Context.YardName
	instance.Config["user.subyard.bridge"] = loaded.Context.IncusBridge
	incus.Reconcile.Instance = instance
	pool, volume := loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"]
	if pool == "" {
		pool = "default"
	}
	if volume == "" {
		volume = "yard-srv"
	}
	runtime.SRVPool = pool
	runtime.SRVVolume = volume
	incus.Reconcile.ProfileDevices["root"]["pool"] = pool
	incus.Reconcile.ProfileDevices["eth0"]["network"] = loaded.Context.IncusBridge
	incus.TeardownResources = []ports.TeardownResource{{Kind: "project", Name: loaded.Context.IncusProject, Binding: "project"}, {Kind: "profile", Name: "default", Binding: "profile"}, {Kind: "instance", Name: instance.Name, Binding: "instance"}, {Kind: "volume", Name: volume, Pool: pool, Binding: "volume"}}
	canonicalInstanceFixture(runtime, incus)
	execution := &setup.Execution{Loaded: loaded, Platform: nativeSetup(runtime), HostID: hostID}
	return program, execution, incus, path
}

type unmarkedNetworkFixture struct{ physical bool }

func (unmarkedNetworkFixture) Check(context.Context, yardnetwork.Yard) error { return nil }
func (unmarkedNetworkFixture) Ensure(context.Context, yardnetwork.Yard) error {
	panic("legacy assessment must not write native network policy")
}
func (unmarkedNetworkFixture) WithStart(_ context.Context, _ yardnetwork.Yard, start func() error) error {
	return start()
}
func (fixture unmarkedNetworkFixture) Prepare(_ context.Context, yards []yardnetwork.Yard, _ yardnetwork.Change) (yardnetwork.Plan, error) {
	plan := yardnetwork.Plan{Physical: fixture.physical}
	if fixture.physical {
		plan.Updates = []yardnetwork.Update{{Yard: yardnetwork.ObservedYard{Yard: yards[0]}}}
	}
	return plan, nil
}

func TestYardAdoptionRefusesForeignIncompleteAndExpandedScope(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*reconcileruntime.Runtime, *testkit.Incus)
	}{
		{"no UUID", func(_ *reconcileruntime.Runtime, i *testkit.Incus) {
			delete(i.Reconcile.Instance.Config, "volatile.uuid")
		}},
		{"missing configured limit", func(r *reconcileruntime.Runtime, _ *testkit.Incus) {
			r.Environment = append(r.Environment, "LIMITS_CPU=2")
		}},
		{"unsupported host role", func(r *reconcileruntime.Runtime, _ *testkit.Incus) {
			r.Environment = append(r.Environment, "ALLOWS_HOST_ACCESS=false")
		}},
		{"unsupported nested policy", func(r *reconcileruntime.Runtime, _ *testkit.Incus) { r.Yard.NestedE2EVMs = true }},
		{"unmanaged", func(_ *reconcileruntime.Runtime, i *testkit.Incus) {
			delete(i.Reconcile.Instance.Config, "user.subyard.managed")
		}},
		{"partial ownership", func(_ *reconcileruntime.Runtime, i *testkit.Incus) {
			i.Reconcile.ProjectConfig["user.subyard.data_home"] = "/foreign"
		}},
		{"reporting policy drift", func(r *reconcileruntime.Runtime, i *testkit.Incus) {
			r.Environment = append(r.Environment, "VM_FREE_PAGE_REPORTING=1")
			r.Yard.YardKind = domain.YardVM
			i.Reconcile.Instance.Type = domain.YardVM
			i.ServerInfo.Version = "6.0.6"
		}},
		{"policy drift", func(_ *reconcileruntime.Runtime, i *testkit.Incus) { i.Reconcile.ProjectConfig["restricted"] = "false" }},
		{"foreign NIC", func(_ *reconcileruntime.Runtime, i *testkit.Incus) {
			i.Reconcile.ProfileDevices["eth0"]["network"] = "foreign"
		}},
		{"unknown workload", func(_ *reconcileruntime.Runtime, i *testkit.Incus) {
			i.TeardownResources = append(i.TeardownResources, ports.TeardownResource{Kind: "instance", Name: "foreign", Binding: "unknown"})
		}},
		{"missing volume", func(_ *reconcileruntime.Runtime, i *testkit.Incus) { i.Reconcile.VolumeFound = false }},
		{"remote", func(r *reconcileruntime.Runtime, _ *testkit.Incus) { r.Yard.AccessKind = domain.AccessRemote }},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, execution, incus := adoptionFixture(t)
			runtime := nativeRuntime(execution.Platform)
			test.change(&runtime, incus.Incus)
			if _, _, _, _, err := runtime.InspectYardAdoption(context.Background()); err == nil {
				t.Fatal("unsafe yard admitted")
			}
			if incus.writes != 0 || len(incus.ConfigUpdates) != 0 {
				t.Fatal("refusal wrote state")
			}
		})
	}
}

func TestYardAdoptionBindsEveryAssessedInput(t *testing.T) {
	for _, scenario := range []string{"accept", "changed-config", "changed-resource", "changed-project", "changed-epoch", "changed-host-id", "changed-disk-tmp", "replaced-registration", "missing-history", "unsafe-provenance"} {
		t.Run(scenario, func(t *testing.T) {
			program, execution, incus, path := installedAdoptionFixture(t)
			configHome := execution.Loaded.Context.Paths.ConfigHome
			unsealed := false
			switch scenario {
			case "missing-history":
				unsealed = true
				requireDiagnosticNoError(t, os.Remove(filepath.Join(configHome, "release-transition/v2/journal.json")))
			case "unsafe-provenance":
				unsealed = true
				testkit.WriteFile(t, filepath.Join(program.options.RepositoryRoot, "runtime-files.sha256"), []byte("invalid\n"), 0600)
			}
			err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: true}, true)
			if unsealed {
				if err == nil || incus.writes != 0 {
					t.Fatal("unsealed source admitted", err)
				}
				return
			}
			requireDiagnosticNoError(t, err)
			switch scenario {
			case "changed-config":
				writeConfigCommandFile(t, path, "SSH_PORT=2241\n")
			case "changed-disk-tmp":
				incus.Reconcile.Instance.Config["user.subyard.disk_tmp"] = "v1"
				incus.Reconcile.Instance.LocalConfig["user.subyard.disk_tmp"] = "v1"
			case "changed-host-id":
				testkit.WriteFile(t, configsync.HostIDPath(configHome), []byte("other-owner\n"), 0600)
			case "replaced-registration":
				data, err := os.ReadFile(path)
				requireDiagnosticNoError(t, err)
				requireDiagnosticNoError(t, os.Rename(path, path+".old"))
				testkit.WriteFile(t, path, data, 0600)
			case "changed-resource":
				incus.TeardownResources[0].Binding = "replaced"
			case "changed-project":
				incus.Reconcile.ProjectConfig["restricted.devices.gpu"] = "allow"
			case "changed-epoch":
				requireDiagnosticNoError(t, os.MkdirAll(filepath.Dir(uninstall.OwnerEpochPath(execution.Loaded.Context.Paths.DataHome)), 0700))
				requireDiagnosticNoError(t, uninstall.AdvanceOwnerEpoch(execution.Loaded.Context.Paths.DataHome, 0, 1))
			}
			err = execution.Adoption.Apply(context.Background(), program.setup(), execution)
			if scenario == "accept" {
				if err != nil || incus.writes != 1 {
					t.Fatal("unchanged assessment refused", err)
				}
			} else if !errors.Is(err, domain.ErrPlanStale) || incus.writes != 0 {
				t.Fatal("stale assessment registered the yard", err)
			}
		})
	}
}

func TestYardAdoptionRejectsUnknownInitialPermission(t *testing.T) {
	for _, kind := range []string{"GPU", "profile-raw", "profile-security", "network-drift", "instance-security", "instance-raw", "instance-environment", "unknown-config", "disk-tmp-empty", "disk-tmp-unknown", "disk-tmp-inherited", "device-permission", "idmap-privileged", "idmap-duplicate", "idmap-unknown", "idmap-overflow", "idmap-negative", "idmap-empty"} {
		t.Run(kind, func(t *testing.T) {
			program, execution, incus := adoptionFixture(t)
			switch kind {
			case "GPU":
				incus.Reconcile.ProjectConfig["restricted.devices.gpu"] = "allow"
			case "profile-raw":
				incus.Reconcile.ProfileConfig = map[string]string{"raw.lxc": "lxc.apparmor.profile=unconfined"}
			case "profile-security":
				incus.Reconcile.ProfileConfig = map[string]string{"security.privileged": "true"}
			case "instance-security":
				incus.Reconcile.Instance.LocalConfig["security.privileged"] = "true"
				incus.Reconcile.Instance.Config["security.privileged"] = "true"
			case "instance-raw":
				incus.Reconcile.Instance.LocalConfig["raw.lxc"] = "lxc.apparmor.profile=unconfined"
				incus.Reconcile.Instance.Config["raw.lxc"] = incus.Reconcile.Instance.LocalConfig["raw.lxc"]
			case "idmap-privileged", "idmap-duplicate", "idmap-unknown", "idmap-overflow", "idmap-negative", "idmap-empty":
				value := incus.Reconcile.Instance.Config["volatile.idmap.current"]
				switch kind {
				case "idmap-privileged":
					value = strings.ReplaceAll(value, `"Hostid":1000000`, `"Hostid":0`)
				case "idmap-duplicate":
					value = strings.ReplaceAll(value, `"Isuid":false,"Isgid":true`, `"Isuid":true,"Isgid":false`)
				case "idmap-unknown":
					value = strings.Replace(value, `"Nsid":0`, `"UnknownPermission":true,"Nsid":0`, 1)
				case "idmap-overflow":
					value = strings.ReplaceAll(value, `"Hostid":1000000`, `"Hostid":4294967295`)
				case "idmap-negative":
					value = strings.ReplaceAll(value, `"Nsid":0`, `"Nsid":-1`)
				case "idmap-empty":
					value = `[]`
				}
				for _, values := range []map[string]string{incus.Reconcile.Instance.Config, incus.Reconcile.Instance.LocalConfig} {
					values["volatile.idmap.current"] = value
					values["volatile.idmap.next"] = value
				}
			case "instance-environment":
				incus.Reconcile.Instance.Config["environment.LD_PRELOAD"] = "/escape"
				incus.Reconcile.Instance.LocalConfig["environment.LD_PRELOAD"] = "/escape"
			case "unknown-config":
				incus.Reconcile.Instance.Config["user.subyard.unapproved"] = "true"
				incus.Reconcile.Instance.LocalConfig["user.subyard.unapproved"] = "true"
			case "disk-tmp-empty", "disk-tmp-unknown", "disk-tmp-inherited":
				value := map[string]string{"disk-tmp-empty": "", "disk-tmp-unknown": "v2", "disk-tmp-inherited": "v1"}[kind]
				incus.Reconcile.Instance.Config["user.subyard.disk_tmp"] = value
				if kind != "disk-tmp-inherited" {
					incus.Reconcile.Instance.LocalConfig["user.subyard.disk_tmp"] = value
				}
			case "device-permission":
				incus.Reconcile.Instance.LocalDevices["srv"]["readonly"] = "false"
				incus.Reconcile.Instance.Devices["srv"]["readonly"] = "false"
			case "network-drift":
				native := nativeRuntime(execution.Platform)
				native.NetworkPolicy = unmarkedNetworkFixture{physical: true}
				execution.Platform = nativeSetup(native)
			}
			if kind == "GPU" && incus.Reconcile.ProjectConfig["restricted.devices.gpu"] != "allow" {
				t.Fatal("GPU precondition missing")
			}
			if err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: true}, true); err == nil {
				t.Fatal("unsafe initial permission admitted", kind)
			}
			if incus.writes != 0 || len(incus.ConfigUpdates) != 0 {
				t.Fatal("initial refusal wrote state")
			}
		})
	}
}

func TestYardAdoptionMissingConfigHomeAssessment(t *testing.T) {
	for _, scenario := range []string{"plain", "explicit", "broad-directory"} {
		t.Run(scenario, func(t *testing.T) {
			cliFixture := newFixture(t, withWorkingDir(""))
			root, environment := cliFixture.Root, cliFixture.Environment
			configHome := filepath.Join(testkit.TempDir(t), "missing-config")
			environment = append(environment, "SUBYARD_CONFIG_HOME="+configHome)
			program := cliFixture.New(Options{RepositoryRoot: root, Environment: environment})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(configHome); !os.IsNotExist(err) {
				t.Fatal("absent config root precondition missing", err)
			}
			if scenario == "broad-directory" {
				if err := os.Mkdir(configHome, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(configHome, 0777); err != nil {
					t.Fatal(err)
				}
			}
			runtime := program.initPlatform(loaded, nil).(reconcileruntime.Runtime)
			runtime.Incus = &testkit.Incus{}
			execution := &setup.Execution{Loaded: loaded, Platform: nativeSetup(runtime)}
			err = program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: scenario == "explicit"}, true)
			if scenario == "plain" || scenario == "broad-directory" {
				// An operator-owned broader root is narrowed, not refused.
				if err != nil {
					t.Fatal("ordinary fresh native assessment rejected missing config root", err)
				}
			} else if err == nil {
				t.Fatal("explicit/unsafe missing provenance accepted")
			}
			info, statErr := os.Lstat(configHome)
			if scenario == "broad-directory" {
				if statErr != nil || info.Mode().Perm() != 0755 {
					t.Fatal("broad directory was not narrowed", info.Mode(), statErr)
				}
				entries, err := os.ReadDir(configHome)
				if err != nil || len(entries) != 0 {
					t.Fatal("unsafe root assessment wrote files", err)
				}
			} else if !os.IsNotExist(statErr) {
				t.Fatal("read-only assessment created config root", statErr)
			}
		})
	}
}

func TestYardAdoptionImplicitDefaultRegistration(t *testing.T) {
	for _, scenario := range []string{"accepted", "host-stale", "host-inode", "yard-created", "missing-host", "unsafe-host-mode", "unsafe-host-link", "unsafe-yard-mode", "unsafe-yard-link", "named-missing"} {
		t.Run(scenario, func(t *testing.T) {
			program, execution, incus, yardPath := installedAdoptionFixture(t, true)
			home := execution.Loaded.Context.Paths.ConfigHome
			hostPath := filepath.Join(home, "config.env")
			hostBefore, err := config.ReadPersistentFileSnapshot(home, hostPath)
			if err != nil || !hostBefore.Exists || hostBefore.Identity.Mode&0777 != 0600 {
				t.Fatal("old producer protected host precondition", err)
			}
			yardBefore, err := config.ReadPersistentFileSnapshot(home, yardPath)
			if err != nil || yardBefore.Exists {
				t.Fatal("old producer absent yard precondition", err)
			}
			switch scenario {
			case "missing-host":
				if err := os.Remove(hostPath); err != nil {
					t.Fatal(err)
				}
			case "unsafe-host-mode":
				// Another hard link keeps the broader file from being repaired.
				if err := os.Chmod(hostPath, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(hostPath, hostPath+".alias"); err != nil {
					t.Fatal(err)
				}
			case "unsafe-host-link":
				if err := os.Remove(hostPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("absent-target", hostPath); err != nil {
					t.Fatal(err)
				}
			case "unsafe-yard-mode":
				if err := os.MkdirAll(filepath.Dir(yardPath), 0700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, yardPath, []byte("SSH_PORT=2222\n"), 0644)
				if err := os.Link(yardPath, yardPath+".alias"); err != nil {
					t.Fatal(err)
				}
			case "unsafe-yard-link":
				if err := os.MkdirAll(filepath.Dir(yardPath), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(hostPath, yardPath); err != nil {
					t.Fatal(err)
				}
			case "named-missing":
				execution.Loaded.Context.YardName = "other"
				native := nativeRuntime(execution.Platform)
				native.Yard = execution.Loaded.Context
				execution.Platform = nativeSetup(native)
			}
			err = program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: true}, true)
			unsafe := strings.HasPrefix(scenario, "unsafe-") || scenario == "missing-host" || scenario == "named-missing"
			if unsafe {
				if err == nil {
					t.Fatal("unsafe or non-default source authorized adoption", scenario)
				}
				if scenario == "missing-host" || scenario == "named-missing" {
					diagnostic, ok := config.OwnerSourceDiagnostic(err)
					if !ok || !strings.Contains(diagnostic, "config.env") {
						t.Fatal("registration source facts lost", diagnostic, err)
					}
					if !strings.Contains(diagnostic, "source is missing (observed metadata unavailable)") {
						t.Fatal(diagnostic)
					}
				}
			} else {
				if err != nil {
					t.Fatal("genuine implicit default producer refused", err)
				}
				switch scenario {
				case "host-stale":
					testkit.WriteFile(t, hostPath, append(hostBefore.Content, []byte("# changed after consent\n")...), 0600)
				case "host-inode":
					// Keep the original inode alive so replacement cannot reuse it.
					retained := hostPath + ".before-inode"
					if err := os.Rename(hostPath, retained); err != nil {
						t.Fatal(err)
					}
					testkit.WriteFile(t, hostPath, hostBefore.Content, 0600)
					original, err := os.Stat(retained)
					if err != nil {
						t.Fatal(err)
					}
					replacement, err := os.Stat(hostPath)
					if err != nil || os.SameFile(original, replacement) {
						t.Fatal("replacement inode precondition not established", err)
					}
				case "yard-created":
					writeConfigCommandFile(t, yardPath, "SSH_PORT=2222\n")
				}
				err = execution.Adoption.Check(context.Background(), program.setup(), execution)
				if scenario != "accepted" {
					if !errors.Is(err, domain.ErrPlanStale) {
						t.Fatal("changed protected old input admitted", scenario, err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					if err := execution.Adoption.Apply(context.Background(), program.setup(), execution); err != nil {
						t.Fatal(err)
					}
					hostAfter, err := config.ReadPersistentFileSnapshot(home, hostPath)
					if err != nil || !reflect.DeepEqual(hostBefore, hostAfter) {
						t.Fatal("adoption rewrote old host config", err)
					}
					yardAfter, err := config.ReadPersistentFileSnapshot(home, yardPath)
					if err != nil || yardAfter.Exists {
						t.Fatal("adoption fabricated yard registration", err)
					}
				}
			}
			if (incus.writes != 0) != (scenario == "accepted") || len(incus.ConfigUpdates) != 0 {
				t.Fatal("refusal registered the yard or adoption changed its instance")
			}
		})
	}
}

// The core contract uses synthetic ownership, not a shipped profile exception.
func TestYardAdoptionDeclaredPublication(t *testing.T) {
	for _, scenario := range []string{"old", "current", "own-source", "initial-partial", "initial-schema", "initial-malformed", "initial-enabled", "initial-foreign-source", "initial-other-setting", "initial-foreign-key", "raw-recheck"} {
		t.Run(scenario, func(t *testing.T) {
			program, execution, incus, _ := installedAdoptionFixture(t, true)
			tail := "one"
			native := nativeRuntime(execution.Platform)
			native.Profiles = []profile.Definition{{Name: "synthetic", InstancePublication: &profile.RevisionedSettingsPublication{SchemaKey: "user.subyard.synthetic_schema", SchemaValue: "1", RevisionKey: "user.subyard.synthetic_revision", DisabledSetting: "SYN_ENABLED", LegacySettingsCount: 1, Settings: []profile.PublicationSetting{{Name: "SYN_IMAGE"}, {Name: "SYN_LIMIT", LegacyDefault: &tail}}}}}
			native.Environment = append(native.Environment, "SYN_ENABLED=0", "SYN_IMAGE=images:debian/13/cloud", "SYN_LIMIT=one")
			execution.Platform = nativeSetup(native)
			old := "0:" + strings.Repeat("a", 64) + ":images:debian/13/cloud"
			modern := "0:" + strings.Repeat("b", 64) + ":images:debian/13/cloud:one"
			if scenario == "initial-foreign-source" || scenario == "own-source" {
				source := native.Yard.YardName
				if scenario == "initial-foreign-source" {
					source = "foreign"
				}
				native.Profiles[0].InstancePublication.Settings[0] = profile.PublicationSetting{Name: "SYN_SOURCE", FallbackSetting: "YARD_NAME"}
				native.Environment = append(native.Environment, "SYN_SOURCE="+source, "YARD_NAME="+source)
				execution.Platform = nativeSetup(native)
				old = "0:" + strings.Repeat("a", 64) + ":" + source
				modern = "0:" + strings.Repeat("b", 64) + ":" + source + ":one"
			}
			for _, values := range []map[string]string{incus.Reconcile.Instance.Config, incus.Reconcile.Instance.LocalConfig} {
				values["user.subyard.synthetic_schema"] = "1"
				values["user.subyard.synthetic_revision"] = old
				if scenario == "current" {
					values["user.subyard.synthetic_revision"] = modern
				}
			}
			if strings.HasPrefix(scenario, "initial-") {
				for _, values := range []map[string]string{incus.Reconcile.Instance.Config, incus.Reconcile.Instance.LocalConfig} {
					switch scenario {
					case "initial-partial":
						delete(values, "user.subyard.synthetic_schema")
					case "initial-schema":
						values["user.subyard.synthetic_schema"] = "2"
					case "initial-other-setting":
						values["user.subyard.synthetic_revision"] = "0:" + strings.Repeat("b", 64) + ":images:debian/13/cloud:two"
					case "initial-foreign-key":
						values["user.subyard.synthetic_foreign"] = "true"
					case "initial-malformed":
						values["user.subyard.synthetic_revision"] = "0:invalid:images:debian/13/cloud"
					case "initial-enabled":
						values["user.subyard.synthetic_revision"] = "1" + old[1:]
					}
				}
				if err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: true}, true); err == nil {
					t.Fatal("invalid initial metadata admitted", scenario)
				}
				if incus.writes != 0 || len(incus.ConfigUpdates) != 0 {
					t.Fatal("invalid initial publication changed native state")
				}
				return
			}
			if err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: true}, true); err != nil {
				t.Fatal("valid declared publication refused", err)
			}
			if scenario == "raw-recheck" {
				for _, values := range []map[string]string{incus.Reconcile.Instance.Config, incus.Reconcile.Instance.LocalConfig} {
					values["user.subyard.synthetic_revision"] = modern
				}
				if err := execution.Adoption.Apply(context.Background(), program.setup(), execution); !errors.Is(err, domain.ErrPlanStale) || incus.writes != 0 {
					t.Fatal("raw exact consent observation was projected away", err)
				}
				return
			}
			if err := execution.Adoption.Apply(context.Background(), program.setup(), execution); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func requireDiagnosticNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func diagnosticJSON(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	requireDiagnosticNoError(t, err)
	return body
}

func requireOwnerDiagnostic(t *testing.T, err error, want ...string) string {
	t.Helper()
	diagnostic, ok := config.OwnerSourceDiagnostic(err)
	if !ok {
		t.Fatalf("missing owner diagnostic: %v", err)
	}
	for _, text := range want {
		if !strings.Contains(diagnostic, text) {
			t.Fatalf("diagnostic missing %q: %s", text, diagnostic)
		}
	}
	return diagnostic
}

func TestYardAdoptionInstallationDiagnostics(t *testing.T) {
	cases := []struct {
		name string
		want []string
	}{
		{"missing", []string{"source is missing"}},
		{"unsafe-mode", []string{"observed type=regular, mode=0644", "required type=regular, no group or other access"}},
		{"invalid-json", []string{"JSON format"}},
		{"configHome", nil}, {"runtimeRoot", nil}, {"both", nil},
		{"unsafe-config-ancestor", []string{"installation inventory configHome", "uninstall artifact ancestor", "observed type=symlink", "required type=directory"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			program, execution, _, _ := installedUnmarkedFixture(t)
			path := filepath.Join(program.env["YARD_RUNTIME_ROOT"], uninstall.ManifestName)
			installation, err := uninstall.ReadInstallationFile(path, execution.Loaded.Context.Paths.DataHome, uint32(os.Getuid()))
			requireDiagnosticNoError(t, err)
			switch test.name {
			case "missing":
				err = os.Remove(path)
			case "unsafe-mode":
				// Another hard link keeps the broader inventory from being repaired.
				err = errors.Join(os.Chmod(path, 0644), os.Link(path, path+".alias"))
			case "invalid-json":
				testkit.WriteFile(t, path, []byte(`{"SECRET_JSON":`), 0600)
			default:
				if test.name == "unsafe-config-ancestor" {
					ancestor := filepath.Join(testkit.TempDir(t), "link")
					requireDiagnosticNoError(t, os.Symlink(filepath.Dir(ancestor), ancestor))
					installation.ConfigHome = filepath.Join(ancestor, "config")
				}
				if test.name == "configHome" || test.name == "both" {
					installation.ConfigHome += "-stored"
				}
				if test.name == "runtimeRoot" || test.name == "both" {
					installation.RuntimeRoot += "-stored"
				}
				testkit.WriteFile(t, path, diagnosticJSON(t, installation), 0600)
			}
			requireDiagnosticNoError(t, err)
			_, err = program.adoptionSource(context.Background(), execution.Loaded)
			diagnostic := requireOwnerDiagnostic(t, err, append(test.want, "installation.json")...)
			if strings.Contains(diagnostic, "SECRET_JSON") {
				t.Fatal("private JSON exposed", diagnostic)
			}
			if test.name == "missing" {
				var pathErr *os.PathError
				if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pathErr) || strings.Contains(diagnostic, "roots conflict") {
					t.Fatal(diagnostic, err)
				}
			}
			if test.name == "configHome" || test.name == "runtimeRoot" || test.name == "both" {
				for _, field := range []string{"configHome", "runtimeRoot"} {
					if strings.Contains(diagnostic, field+": stored=") != (test.name == field || test.name == "both") {
						t.Fatal(diagnostic)
					}
				}
				if !strings.Contains(diagnostic, ", current=") || strings.Contains(err.Error(), "-stored") {
					t.Fatal(diagnostic, err)
				}
			}
		})
	}
}

func TestOwnerMetadataCLIAndRPCBoundary(t *testing.T) {
	var stderr bytes.Buffer
	program := &CLI{options: Options{Program: "yard", Stderr: &stderr}, env: map[string]string{}, callState: callState{localMetadataDiagnostics: true}}
	cause := config.OwnerMetadataError("/owner/installation.json", "installation inventory", "roots differ", `configHome: stored="/stored", current="/current"`, domain.ErrPlanStale)
	program.errorf("prepare init: %v", cause)
	if !strings.Contains(stderr.String(), `prepare init: operation plan is stale:`) || !strings.Contains(stderr.String(), `installation inventory: roots differ`) || !strings.Contains(stderr.String(), `stored="/stored"`) {
		t.Fatal(stderr.String())
	}
	stderr.Reset()
	remote := program.rpcOperation("test")
	remote.errorf("RPC initialization: %v", cause)
	public := operationRPCError("plan_failed", cause)
	if strings.Contains(stderr.String(), "/owner") || strings.Contains(stderr.String(), "/stored") || strings.Contains(public.Error(), "/stored") {
		t.Fatal("remote boundary exposed owner paths", stderr.String(), public)
	}
	owner, _, _, _ := installedUnmarkedFixture(t)
	owner.options.Stderr = &stderr
	owner.options.Arguments = []string{"rpc", "--invalid"}
	stderr.Reset()
	if code := owner.Run(context.Background()); code != 2 {
		t.Fatalf("RPC startup exit=%d", code)
	}
	owner.errorf("RPC startup: %v", cause)
	if owner.localMetadataDiagnostics || strings.Contains(stderr.String(), "/stored") || strings.Contains(stderr.String(), "/owner") {
		t.Fatal("RPC startup enabled owner path rendering", stderr.String())
	}
	child := owner.rpcOperation("child")
	child.releaseTransitionChild = true
	child.options.Arguments = []string{"--help"}
	child.Run(context.Background())
	if child.localMetadataDiagnostics {
		t.Fatal("internal release child enabled owner path rendering")
	}
}

func TestFullInstallationExplicitRootDiagnostics(t *testing.T) {
	for _, field := range []string{"SUBYARD_HOME", "SUBYARD_CONFIG_HOME"} {
		t.Run(field, func(t *testing.T) {
			program, execution, _, _ := installedUnmarkedFixture(t)
			stored := execution.Loaded.Context.Paths.DataHome
			if field == "SUBYARD_CONFIG_HOME" {
				stored = execution.Loaded.Context.Paths.ConfigHome
			}
			current := stored + "-other"
			program.baseEnv[field] = current
			path := filepath.Join(program.env["YARD_RUNTIME_ROOT"], uninstall.ManifestName)
			before, err := os.ReadFile(path)
			requireDiagnosticNoError(t, err)
			err = (&preparedCommand{CLI: admitPreparedFixture(program), Loaded: execution.Loaded}).bindFullInstallation()
			diagnostic := requireOwnerDiagnostic(t, err, field+": stored="+config.QuoteMetadataPath(stored)+", current="+config.QuoteMetadataPath(current), "installation.json")
			if strings.Contains(err.Error(), current) {
				t.Fatal(diagnostic, err)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil || !bytes.Equal(before, after) {
				t.Fatal("root refusal changed inventory", readErr)
			}
		})
	}
}
