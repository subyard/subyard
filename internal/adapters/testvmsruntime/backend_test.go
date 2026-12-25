package testvmsruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/sys/unix"
)

func fixtureBackend(t *testing.T) *Backend {
	t.Helper()
	root := testkit.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "scripts", "e2e-lab"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "scripts", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	dispatcher := filepath.Join(root, "yard-engine")
	testkit.WriteFile(t, dispatcher, []byte("fixture-engine"), 0o755)
	testkit.WriteFile(t, filepath.Join(root, "scripts", "e2e-lab", "provision.sh"),
		[]byte("fixture-provision\n"), 0o755)
	testkit.WriteFile(t, filepath.Join(root, "scripts", "lib", "download.sh"),
		[]byte("fixture-download\n"), 0o644)
	testkit.WriteFile(t, filepath.Join(root, "scripts", "lib", "guest-work.sh"),
		[]byte("fixture-guest-work\n"), 0o644)
	for _, name := range recipeFiles {
		path := filepath.Join(root, filepath.FromSlash(name))
		if _, err := os.Stat(path); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte("fixture recipe: "+name+"\n"), 0o644)
	}
	client := filepath.Join(root, "client")
	return &Backend{
		RepositoryRoot: root, Dispatcher: dispatcher, Project: "subyard-test", DataHome: filepath.Join(root, "data"), ConfigHome: filepath.Join(root, "config"),
		Instance: "yard-test", YardName: "test-yard", DesiredPower: "stopped",
		Environment: map[string]string{
			"NESTED_E2E_VMS": "1", "DEV_USER": "dev",
			"E2E_VM_IMAGE": "images:debian/13/cloud", "E2E_VM_CPU": "2",
			"E2E_VM_MEMORY": "4GiB", "E2E_VM_DISK": "10GiB",
			"E2E_VM_SLOT_COUNT": "2", "E2E_VM_BOOT_TIMEOUT": "300",
			"E2E_DISK_BUDGET": "120GiB", "E2E_CACHE_BUDGET": "20GiB",
			"E2E_DISK_RESERVE": "6GiB", "E2E_MEMORY_RESERVE": "3GiB", "E2E_VM_OVERHEAD": "768MiB",
			"SUBYARD_E2E_CLIENT_EXPORT_DIR": client,
		},
		Output: io.Discard,
	}
}

func TestBackendApplyInstallsCurrentEngineAndPublishesRoute(t *testing.T) {
	backend := fixtureBackend(t)
	delete(backend.Environment, "E2E_MEMORY_RESERVE")
	// Consumers traverse this directory as root inside an unprivileged yard, where
	// the host owner uid is unmapped: publication must set the mode explicitly
	// instead of leaving it to MkdirAll under the operator's umask.
	clientExport := backend.Environment["SUBYARD_E2E_CLIENT_EXPORT_DIR"]
	if err := os.MkdirAll(clientExport, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(clientExport, 0o700); err != nil {
		t.Fatal(err)
	}
	var power []string
	recipesInstalled := false
	memory := backendMemoryFixture(false)
	memoryValidated := false
	grants := ""
	backend.Start = func(context.Context) error {
		power = append(power, "start")
		return nil
	}
	backend.Stop = func(context.Context) error {
		power = append(power, "stop")
		return nil
	}
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, stdin io.Reader) ([]byte, []byte, error) {
		if body, handled := memory.handle(t, arguments); handled {
			return body, nil, nil
		}
		joined := strings.Join(arguments, " ")
		switch {
		case joined == "list yard-test --project subyard-test -f csv -c ns":
			return []byte("yard-test,STOPPED\n"), nil, nil
		case len(arguments) > 10 && arguments[10] == "subyard-install-file":
			if memory.Devices[hostMemoryDevice] == nil {
				return nil, nil, errors.New("engine staged before physical source installation")
			}
			if !slices.Equal(arguments[:9], []string{"exec", "yard-test", "--project", "subyard-test",
				"--mode=non-interactive", "--", "sh", "-eu", "-c"}) ||
				!slices.Equal(arguments[11:], []string{DefaultInstalledPath + ".new", "14", "0:0", "0755", "yes"}) {
				return nil, nil, fmt.Errorf("wrong engine transfer: %s", joined)
			}
			engine, err := io.ReadAll(stdin)
			if err != nil || string(engine) != "fixture-engine" {
				return nil, nil, fmt.Errorf("wrong engine payload: %v", err)
			}
			return nil, nil, nil
		case joined == "config get yard-test user.subyard.test_vms_revision --project subyard-test":
			return nil, nil, nil
		case joined == "exec yard-test --project subyard-test -- "+DefaultInstalledPath+".new _test-vms-host-memory-check":
			memoryValidated = true
			return nil, nil, nil
		case joined == "exec yard-test --project subyard-test -- mv -fT -- "+
			DefaultInstalledPath+".new "+DefaultInstalledPath:
			if !memoryValidated {
				return nil, nil, errors.New("engine published before physical source validation")
			}
			return nil, nil, nil
		case strings.Contains(joined, " install-recipes "):
			archive, err := io.ReadAll(stdin)
			if err != nil {
				return nil, nil, err
			}
			expected, _, err := RecipeBundle(backend.RepositoryRoot, backend.Dispatcher)
			if err != nil || !bytes.Equal(archive, expected) {
				return nil, nil, fmt.Errorf("wrong recipe payload: %v", err)
			}
			recipesInstalled = true
			return nil, nil, nil
		case strings.HasSuffix(joined, " bash -euo pipefail -s"):
			if !recipesInstalled {
				return nil, nil, fmt.Errorf("provisioning started before recipe installation")
			}
			payload, err := io.ReadAll(stdin)
			if err != nil || string(payload) != "fixture-download\nfixture-provision\n" {
				return nil, nil, fmt.Errorf("wrong provision payload: %q", payload)
			}
			for name, expected := range map[string]string{
				"E2E_DISK_BUDGET": "120GiB", "E2E_CACHE_BUDGET": "20GiB",
				"E2E_DISK_RESERVE": "6GiB", "E2E_MEMORY_RESERVE": "4GiB", "E2E_VM_OVERHEAD": "768MiB",
			} {
				if !strings.Contains(joined, "--env "+name+"="+expected+" ") {
					return nil, nil, fmt.Errorf("provisioning lost %s", name)
				}
			}
			if !strings.Contains(joined, "--env E2E_AGENT_PUBLIC_KEY= --") {
				return nil, nil, fmt.Errorf("default-open admission retained a static controller key")
			}
			return nil, nil, nil
		case joined == "exec yard-test --project subyard-test --mode=non-interactive -- "+
			DefaultInstalledPath+" _test-vms-worker grants-apply --yes":
			payload, err := io.ReadAll(stdin)
			if err != nil {
				return nil, nil, err
			}
			grants = string(payload)
			return nil, nil, nil
		case joined == "exec yard-test --project subyard-test -- ip -4 -o route show default":
			if grants == "" {
				return nil, nil, errors.New("route published before grant delivery")
			}
			return []byte("default via 10.10.0.1 dev eth0\n"), nil, nil
		case joined == "exec yard-test --project subyard-test -- ip -4 -o address show dev eth0 scope global":
			return []byte("2: eth0 inet 10.10.0.5/24 scope global eth0\n"), nil, nil
		case joined == "exec yard-test --project subyard-test -- cat /etc/ssh/ssh_host_ed25519_key.pub":
			return []byte(fixturePublicKey(t) + "\n"), nil, nil
		case strings.HasPrefix(joined,
			"config set yard-test user.subyard.test_vms_revision "):
			return nil, nil, nil
		case joined == "config set yard-test user.subyard.test_vms_spool_schema 1 --project subyard-test":
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected incus call: %s", joined)
	}}
	backend.Runner = runner
	previous := unix.Umask(0o077)
	err := backend.Apply(context.Background())
	unix.Umask(previous)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(power, ",") != "start,stop" {
		t.Fatalf("temporary power = %v", power)
	}
	// The broker admits the owner host's client key, created on first apply.
	owner, err := os.ReadFile(OwnerIdentityPath(backend.DataHome) + ".pub")
	if err != nil || !strings.HasPrefix(grants, "- ssh-ed25519 ") ||
		!strings.Contains(string(owner), strings.Fields(grants)[2]) {
		t.Fatalf("grants = %q, owner = %q, %v", grants, owner, err)
	}
	current, err := PublishedRouteDirectory(
		backend.Environment["SUBYARD_E2E_CLIENT_EXPORT_DIR"],
	)
	if err != nil {
		t.Fatal(err)
	}
	route, err := os.ReadFile(filepath.Join(current, "route.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(route), "hostname\t10.10.0.5\n") {
		t.Fatalf("route = %q", route)
	}
	info, err := os.Stat(current)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("route generation mode = %v", info.Mode().Perm())
	}
	clientInfo, err := os.Stat(clientExport)
	if err != nil {
		t.Fatal(err)
	}
	if clientInfo.Mode().Perm() != 0o755 {
		t.Fatalf("route client directory mode = %v", clientInfo.Mode().Perm())
	}
	known, err := os.ReadFile(filepath.Join(current, "known_hosts"))
	if err != nil || !strings.HasPrefix(string(known), "subyard-e2e-bastion ssh-ed25519 ") {
		t.Fatalf("known_hosts = %q, %v", known, err)
	}
}

func TestBackendConvergenceUsesExactBundleAndLiveRoute(t *testing.T) {
	backend := fixtureBackend(t)
	state, err := backend.state()
	if err != nil {
		t.Fatal(err)
	}
	generation := filepath.Join(state.clientDirectory, ".route-fixture")
	if err := os.MkdirAll(generation, 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(generation, "route.tsv"), []byte(
		"subyard-e2e-route-v1\nhostname\t10.10.0.4\nport\t22\n"+
			"host_key_alias\tsubyard-e2e-bastion\n",
	), 0o644)
	hostKey := fixturePublicKey(t)
	testkit.WriteFile(t, filepath.Join(generation, "known_hosts"),
		[]byte("subyard-e2e-bastion "+hostKey+"\n"), 0o644)
	if err := os.Symlink(filepath.Base(generation),
		filepath.Join(state.clientDirectory, "current")); err != nil {
		t.Fatal(err)
	}
	outer := "STOPPED"
	memory := backendMemoryFixture(true)
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		if body, handled := memory.handle(t, arguments); handled {
			return body, nil, nil
		}
		switch strings.Join(arguments, " ") {
		case "config get yard-test user.subyard.test_vms_revision --project subyard-test":
			return []byte(state.marker + "\n"), nil, nil
		case "list yard-test --project subyard-test -f csv -c ns":
			return []byte("yard-test," + outer + "\n"), nil, nil
		case "exec yard-test --project subyard-test -- ip -4 -o route show default":
			return []byte("default via 10.10.0.1 dev eth0\n"), nil, nil
		case "exec yard-test --project subyard-test -- ip -4 -o address show dev eth0 scope global":
			return []byte("2: eth0 inet 10.10.0.5/24 scope global eth0\n"), nil, nil
		case "exec yard-test --project subyard-test -- cat /etc/ssh/ssh_host_ed25519_key.pub":
			return []byte(hostKey + " fixture\n"), nil, nil
		case "exec yard-test --project subyard-test --env WANT_ENABLED=1 --env WANT_ENGINE_HASH=" +
			state.engineHash + " -- " + DefaultInstalledPath + " _test-vms-worker doctor":
			return nil, nil, nil
		default:
			return nil, nil, fmt.Errorf("unexpected call: %v", arguments)
		}
	}}
	backend.Runner = runner
	converged, err := backend.Converged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !converged {
		t.Fatal("exact stopped backend was not converged")
	}
	if err := os.Chmod(generation, 0o775); err != nil {
		t.Fatal(err)
	}
	if ready, err := backend.Converged(context.Background()); err != nil || !ready {
		t.Fatalf("active route mode alone scheduled route replacement: %t, %v", ready, err)
	}
	if active, err := PublishedRouteDirectory(state.clientDirectory); err != nil || active != generation {
		t.Fatalf("active route = %q, %v", active, err)
	}
	delete(memory.Devices, hostMemoryDevice)
	delete(memory.ExpandedDevices, hostMemoryDevice)
	if converged, err := backend.Converged(context.Background()); err != nil || converged {
		t.Fatalf("missing telemetry ignored despite matching engine marker: %t %v", converged, err)
	}
	memory.Devices[hostMemoryDevice] = hostMemoryDeviceSpec()
	memory.ExpandedDevices[hostMemoryDevice] = hostMemoryDeviceSpec()
	outer = "RUNNING"
	converged, err = backend.Converged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if converged {
		t.Fatal("stale running route was accepted")
	}
	testkit.WriteFile(t, backend.Dispatcher, []byte("drift"), 0o755)
	converged, err = backend.Converged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if converged {
		t.Fatal("engine drift was accepted")
	}
	testkit.WriteFile(t, backend.Dispatcher, []byte("fixture-engine"), 0o755)
	backend.Environment["E2E_VM_MEMORY"] = "2GiB"
	converged, err = backend.Converged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if converged {
		t.Fatal("physical VM limit drift was accepted")
	}
}
func TestDisabledBackendRemovesPublishedRoute(t *testing.T) {
	for _, hostMemory := range []bool{false, true} {
		t.Run(fmt.Sprintf("host-memory=%t", hostMemory), func(t *testing.T) {
			backend := fixtureBackend(t)
			backend.HostMemory = hostMemory
			backend.Environment["NESTED_E2E_VMS"] = "0"
			client := backend.Environment["SUBYARD_E2E_CLIENT_EXPORT_DIR"]
			if err := os.MkdirAll(client, 0o755); err != nil {
				t.Fatal(err)
			}
			generation := filepath.Join(client, ".route-stale")
			if err := os.MkdirAll(generation, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Base(generation), filepath.Join(client, "current")); err != nil {
				t.Fatal(err)
			}
			memory := backendMemoryFixture(true)
			provisioned := false
			backend.Runner = &fakeRunner{handler: func(_ string, arguments, _ []string, stdin io.Reader) ([]byte, []byte, error) {
				if body, handled := memory.handle(t, arguments); handled {
					if !provisioned && !hostMemory {
						t.Fatal("physical source retired before disabling the broker")
					}
					return body, nil, nil
				}
				joined := strings.Join(arguments, " ")
				switch {
				case joined == "list yard-test --project subyard-test -f csv -c ns":
					return []byte("yard-test,RUNNING\n"), nil, nil
				case joined == "config get yard-test user.subyard.test_vms_revision --project subyard-test":
					return nil, nil, nil
				case strings.HasSuffix(joined, "_test-vms-host-memory-check"):
					return nil, nil, nil
				case strings.Contains(joined, " subyard-install-file "):
					return nil, nil, nil
				case joined == "exec yard-test --project subyard-test -- mv -fT -- "+
					DefaultInstalledPath+".new "+DefaultInstalledPath:
					return nil, nil, nil
				case strings.Contains(joined, " install-recipes "):
					_, _ = io.Copy(io.Discard, stdin)
					return nil, nil, nil
				case strings.HasSuffix(joined, " bash -euo pipefail -s"):
					_, _ = io.Copy(io.Discard, stdin)
					provisioned = true
					return nil, nil, nil
				case strings.HasPrefix(joined, "config set yard-test user.subyard.test_vms_revision "):
					return nil, nil, nil
				case joined == "config set yard-test user.subyard.test_vms_spool_schema 1 --project subyard-test":
					return nil, nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected call: %s", joined)
			}}
			if err := backend.Apply(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(client, "current")); !os.IsNotExist(err) {
				t.Fatalf("current route remains: %v", err)
			}
			if present := memory.Config[hostMemoryOwnerKey] == hostMemoryOwnerVersion && memory.Devices[hostMemoryDevice] != nil; present != hostMemory {
				t.Fatalf("physical memory device after disabling broker: present=%t requested=%t", present, hostMemory)
			}
		})
	}
}

func backendMemoryFixture(installed bool) *hostMemoryInstance {
	instance := &hostMemoryInstance{Config: map[string]string{}, Devices: map[string]map[string]string{}, ExpandedDevices: map[string]map[string]string{}}
	if installed {
		instance.Config[hostMemoryOwnerKey] = hostMemoryOwnerVersion
		instance.Devices[hostMemoryDevice] = hostMemoryDeviceSpec()
		instance.ExpandedDevices[hostMemoryDevice] = hostMemoryDeviceSpec()
	}
	return instance
}

func (instance *hostMemoryInstance) handle(t *testing.T, args []string) ([]byte, bool) {
	t.Helper()
	joined := strings.Join(args, " ")
	switch {
	case joined == "query /1.0/instances/yard-test?project=subyard-test":
		body, err := json.Marshal(instance)
		if err != nil {
			t.Fatal(err)
		}
		return body, true
	case joined == "config set yard-test "+hostMemoryOwnerKey+" pending:v1 --project subyard-test":
		instance.Config[hostMemoryOwnerKey] = "pending:v1"
	case joined == "config set yard-test "+hostMemoryOwnerKey+" v1 --project subyard-test":
		instance.Config[hostMemoryOwnerKey] = "v1"
	case joined == "config device add yard-test "+hostMemoryDevice+" disk --project subyard-test source=/proc/meminfo path="+hostMemoryPath+" readonly=true":
		instance.Devices[hostMemoryDevice] = hostMemoryDeviceSpec()
		instance.ExpandedDevices[hostMemoryDevice] = hostMemoryDeviceSpec()
	case joined == "config device remove yard-test "+hostMemoryDevice+" --project subyard-test":
		delete(instance.Devices, hostMemoryDevice)
		delete(instance.ExpandedDevices, hostMemoryDevice)
	case joined == "config unset yard-test "+hostMemoryOwnerKey+" --project subyard-test":
		delete(instance.Config, hostMemoryOwnerKey)
	default:
		return nil, false
	}
	return nil, true
}

func TestBackendRejectsUnsafePhysicalSourceBeforeEnginePublication(t *testing.T) {
	for _, nested := range []bool{true, false} {
		t.Run(fmt.Sprintf("nested=%t", nested), func(t *testing.T) {
			backend := fixtureBackend(t)
			if !nested {
				backend.Environment["NESTED_E2E_VMS"] = "0"
				backend.HostMemory = true
			}
			backend.DesiredPower = "running"
			backend.Start = func(context.Context) error { t.Fatal("running yard was restarted"); return nil }
			backend.Stop = backend.Start
			memory := backendMemoryFixture(false)
			backend.Runner = &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
				if body, handled := memory.handle(t, arguments); handled {
					return body, nil, nil
				}
				joined := strings.Join(arguments, " ")
				switch {
				case joined == "list yard-test --project subyard-test -f csv -c ns":
					return []byte("yard-test,RUNNING\n"), nil, nil
				case joined == "config get yard-test user.subyard.test_vms_revision --project subyard-test":
					return nil, nil, nil
				case strings.Contains(joined, " subyard-install-file "):
					return nil, nil, nil
				case strings.HasSuffix(joined, "_test-vms-host-memory-check"):
					return nil, nil, errors.New("unverified memory source")
				default:
					t.Fatalf("mutation after failed source validation: %v", arguments)
					return nil, nil, nil
				}
			}}
			if err := backend.Apply(context.Background()); err == nil {
				t.Fatal("unverified physical source accepted")
			}
		})
	}
}

func TestBackendPhysicalSourcePreservesConflictingDevices(t *testing.T) {
	for _, name := range []string{"unowned", "writable", "extra option", "inherited", "missing effective device", "occupied target", "unknown owner"} {
		t.Run(name, func(t *testing.T) {
			backend := fixtureBackend(t)
			memory := backendMemoryFixture(true)
			switch name {
			case "unowned":
				delete(memory.Config, hostMemoryOwnerKey)
			case "writable":
				memory.Devices[hostMemoryDevice]["readonly"] = "false"
			case "extra option":
				memory.Devices[hostMemoryDevice]["recursive"] = "true"
			case "inherited":
				delete(memory.Devices, hostMemoryDevice)
			case "missing effective device":
				delete(memory.ExpandedDevices, hostMemoryDevice)
			case "occupied target":
				memory.ExpandedDevices["foreign"] = map[string]string{"path": hostMemoryPath}
			case "unknown owner":
				memory.Config[hostMemoryOwnerKey] = "foreign"
			}
			backend.Runner = &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
				if strings.Join(arguments, " ") != "query /1.0/instances/yard-test?project=subyard-test" {
					t.Fatalf("conflicting device was mutated: %v", arguments)
				}
				body, _ := json.Marshal(memory)
				return body, nil, nil
			}}
			for _, enabled := range []bool{true, false} {
				if converged, err := backend.hostMemoryConverged(context.Background(), enabled); err == nil || converged {
					t.Fatalf("conflicting device reported convergence: enabled=%t converged=%t err=%v", enabled, converged, err)
				}
				if err := backend.reconcileHostMemory(context.Background(), enabled); err == nil {
					t.Fatalf("conflicting device accepted: enabled=%t", enabled)
				}
			}
		})
	}
}

func TestProfileHostMemoryReadinessChecksLiveSource(t *testing.T) {
	backend := fixtureBackend(t)
	backend.Environment["NESTED_E2E_VMS"] = "0"
	backend.HostMemory = true
	backend.DesiredPower = "running"
	state, err := backend.state()
	if err != nil {
		t.Fatal(err)
	}
	memory := backendMemoryFixture(true)
	verified := false
	backend.Runner = &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		if body, handled := memory.handle(t, arguments); handled {
			return body, nil, nil
		}
		joined := strings.Join(arguments, " ")
		switch {
		case joined == "config get yard-test user.subyard.test_vms_revision --project subyard-test":
			return []byte(state.marker), nil, nil
		case joined == "list yard-test --project subyard-test -f csv -c ns":
			return []byte("yard-test,RUNNING\n"), nil, nil
		case strings.HasSuffix(joined, "_test-vms-host-memory-check"):
			if !verified {
				return nil, nil, errors.New("unverified live physical source")
			}
			return nil, nil, nil
		case strings.HasSuffix(joined, "_test-vms-worker doctor"):
			return nil, nil, nil
		case strings.HasSuffix(joined, "/e2e-recipes/manifest.sha256"):
			manifest, err := recipeManifest(backend.RepositoryRoot, backend.Dispatcher, nil)
			return manifest, nil, err
		default:
			t.Fatalf("unexpected readiness call: %v", arguments)
			return nil, nil, nil
		}
	}}
	if ready, err := backend.Converged(context.Background()); err != nil || ready {
		t.Fatalf("unsafe live source passed quiet readiness: ready=%t err=%v", ready, err)
	}
	if ready, err := backend.Verify(context.Background()); err == nil || ready || !strings.Contains(err.Error(), "physical host memory source") {
		t.Fatalf("unsafe live source had no diagnostic: ready=%t err=%v", ready, err)
	}
	verified = true
	if ready, err := backend.Converged(context.Background()); err != nil || !ready {
		t.Fatalf("verified live source failed readiness: ready=%t err=%v", ready, err)
	}
}

func TestBackendBudgetChangesRequireReconcile(t *testing.T) {
	backend := fixtureBackend(t)
	original, err := backend.state()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"E2E_DISK_BUDGET", "E2E_CACHE_BUDGET", "E2E_DISK_RESERVE", "E2E_MEMORY_RESERVE", "E2E_VM_OVERHEAD"} {
		before := backend.Environment[name]
		backend.Environment[name] = "7GiB"
		changed, err := backend.state()
		if err != nil {
			t.Fatal(err)
		}
		if changed.marker == original.marker {
			t.Errorf("%s change did not invalidate convergence", name)
		}
		backend.Environment[name] = before
	}
}

// Only the engine revision selects an update; settings fields of the same
// marker, and every other readiness input, are repaired in place.
func TestBackendEngineChangedComparesOnlyTheEngineRevision(t *testing.T) {
	backend := fixtureBackend(t)
	state, err := backend.state()
	if err != nil {
		t.Fatal(err)
	}
	installed := state.marker
	var readErr error
	backend.Runner = &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		if strings.Join(arguments, " ") != "config get yard-test user.subyard.test_vms_revision --project subyard-test" {
			return nil, nil, fmt.Errorf("unexpected incus %v", arguments)
		}
		return []byte(installed + "\n"), nil, readErr
	}}
	check := func(name string, want bool) {
		t.Helper()
		changed, err := backend.EngineChanged(context.Background())
		if err != nil || changed != want {
			t.Fatalf("%s: changed=%v err=%v", name, changed, err)
		}
	}
	check("same marker", false)
	fields := strings.Split(state.marker, ":")
	settings := slices.Clone(fields)
	settings[0], settings[2], settings[3], settings[6] = "0", "images:debian/12/cloud", "8", "5"
	installed = strings.Join(settings, ":")
	check("settings drift", false)
	backend.Environment["E2E_VM_SLOT_COUNT"], backend.Environment["E2E_DISK_BUDGET"] = "3", "7GiB"
	installed = state.marker
	check("desired settings drift", false)
	// Without an embedded digest, as after a plain go build, the executable counts.
	files := map[string]bool{"yard-engine": true, "scripts/e2e-lab/provision.sh": true, recipeFiles[0]: false, "scripts/lib/download.sh": false}
	for _, digest := range []string{"", strings.Repeat("a", 64)} {
		embedSourceDigest(t, digest)
		if state, err = backend.state(); err != nil {
			t.Fatal(err)
		}
		installed, files["yard-engine"] = state.marker, digest == ""
		for file, want := range files {
			path := filepath.Join(backend.RepositoryRoot, filepath.FromSlash(file))
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, path, append(slices.Clone(before), "changed\n"...), 0o755)
			check(file+" changed", want)
			testkit.WriteFile(t, path, before, 0o755)
		}
	}
	embedSourceDigest(t, strings.Repeat("b", 64))
	check("package sources changed", true)
	for _, marker := range []string{"", "legacy"} {
		installed = marker
		check("marker "+marker, true)
	}
	readErr = errors.New("injected read failure")
	if _, err := backend.EngineChanged(context.Background()); err == nil {
		t.Fatal("an unreadable revision was treated as observed")
	}
}

func embedSourceDigest(t *testing.T, digest string) {
	t.Helper()
	previous := sourceDigest
	t.Cleanup(func() { sourceDigest = previous })
	sourceDigest = digest
}

// A release reaches a running broker in place. Unchanged sources need only an
// executable swap; changed ones download first, provision after the rename and
// publish their revision last. Whatever fails before the rename keeps the
// installed broker; a later failure stays visible until a repeat converges.
func TestBackendApplyUpdatesARunningBroker(t *testing.T) {
	changedSources := func(t *testing.T, _ *Backend) { embedSourceDigest(t, strings.Repeat("b", 64)) }
	const (
		swap      = "copy check rename"
		provision = "download copy check rename recipes install grants marker"
		waiting   = "download copy check wait rename recipes install grants marker"
	)
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, *Backend)
		// fail breaks one step once; kept is the code of a kept broker.
		fail, kept string
		brokenUnit bool
		// restarts is a download that brings another inner Incus.
		restarts bool
		// interrupted is an earlier installation that was killed.
		interrupted bool
		want        string
		repeat      string
	}{
		{name: "another executable", want: swap},
		{name: "recipe script", want: swap + " recipes", prepare: func(t *testing.T, backend *Backend) {
			testkit.WriteFile(t, filepath.Join(backend.RepositoryRoot, recipeFiles[0]), []byte("changed\n"), 0o644)
		}},
		{name: "other drift", brokenUnit: true, want: swap + " download recipes install grants marker"},
		{name: "other drift, new packages", brokenUnit: true, restarts: true, want: swap + " download wait recipes install grants marker"},
		{name: "changed sources, new packages", prepare: changedSources, restarts: true, want: waiting},
		{name: "endless acquire", prepare: changedSources, restarts: true, fail: "wait", kept: ports.StageAcquireRunning, want: "download copy check wait", repeat: waiting},
		{name: "interrupted installation", prepare: changedSources, interrupted: true, want: "wait download copy check wait rename recipes install grants marker"},
		{name: "interrupted installation, endless acquire", prepare: changedSources, interrupted: true, fail: "wait", kept: ports.StageAcquireRunning, want: "wait", repeat: "wait download copy check wait rename recipes install grants marker"},
		{name: "new packages, failed rename", prepare: changedSources, restarts: true, fail: "rename", want: "download copy check wait rename", repeat: waiting},
		{name: "new packages, failed provisioning", prepare: changedSources, restarts: true, fail: "install", want: "download copy check wait rename recipes install", repeat: waiting},
		{name: "changed sources", prepare: changedSources, want: provision},
		{name: "same sources, failed copy", fail: "copy", kept: ports.StageEngineCopyFailed, want: "copy", repeat: swap},
		{name: "same sources, unsafe host memory", fail: "check", kept: ports.StageHostMemoryUnavailable, want: "copy check", repeat: swap},
		{name: "dead package source", prepare: changedSources, fail: "download", kept: ports.StagePackagesUnavailable, want: "download", repeat: provision},
		{name: "changed sources, failed copy", prepare: changedSources, fail: "copy", kept: ports.StageEngineCopyFailed, want: "download copy", repeat: provision},
		{name: "changed sources, unsafe host memory", prepare: changedSources, fail: "check", kept: ports.StageHostMemoryUnavailable, want: "download copy check", repeat: provision},
		{name: "failed rename", prepare: changedSources, fail: "rename", want: "download copy check rename", repeat: provision},
		{name: "failed provisioning", prepare: changedSources, fail: "install", want: "download copy check rename recipes install", repeat: provision},
		{name: "failed grants", prepare: changedSources, fail: "grants", want: "download copy check rename recipes install grants", repeat: provision},
	} {
		t.Run(test.name, func(t *testing.T) {
			embedSourceDigest(t, strings.Repeat("a", 64))
			backend := fixtureBackend(t)
			backend.DesiredPower = "running"
			before, err := backend.state()
			if err != nil {
				t.Fatal(err)
			}
			_, manifest, err := RecipeBundle(backend.RepositoryRoot, backend.Dispatcher)
			if err != nil {
				t.Fatal(err)
			}
			marker, runs, staged, fail, provisioned := before.marker, before.engineHash, "", test.fail, false
			closed := false
			var output strings.Builder
			backend.Output = &output
			var steps []string
			step := func(name string) error {
				// The operator reads what is waited for before the wait begins.
				if name == "wait" && !strings.Contains(output.String(), "being created, at most 30 min") ||
					name == "install" && test.restarts && !strings.Contains(output.String(), "waits for it, at most 30 min") {
					t.Errorf("%s began without an announcement: %q", name, output.String())
				}
				steps = append(steps, name)
				if fail == name {
					return errors.New("injected " + name + " failure")
				}
				return nil
			}
			hostKey := fixturePublicKey(t)
			memory := backendMemoryFixture(true)
			backend.Runner = &fakeRunner{handler: func(_ string, arguments, _ []string, stdin io.Reader) ([]byte, []byte, error) {
				if body, handled := memory.handle(t, arguments); handled {
					return body, nil, nil
				}
				if stdin != nil {
					if _, err := io.Copy(io.Discard, stdin); err != nil {
						return nil, nil, err
					}
				}
				joined := strings.Join(arguments, " ")
				switch {
				case strings.HasPrefix(joined, "config get "):
					return []byte(marker + "\n"), nil, nil
				case strings.HasPrefix(joined, "config set yard-test user.subyard.test_vms_revision "):
					marker = arguments[4]
					return nil, nil, step("marker")
				case strings.HasPrefix(joined, "config set "):
					return nil, nil, nil
				case strings.HasSuffix(joined, "_test-vms-host-memory-check"):
					return nil, nil, step("check")
				case strings.HasSuffix(joined, " grants-apply --yes"):
					return nil, nil, step("grants")
				case strings.HasPrefix(joined, "list "):
					return []byte("yard-test,RUNNING\n"), nil, nil
				case strings.Contains(joined, " subyard-install-file "):
					if staged, err = fileSHA256(backend.Dispatcher); err != nil {
						return nil, nil, err
					}
					return nil, nil, step("copy")
				case strings.Contains(joined, " mv -fT "):
					if err := step("rename"); err != nil {
						return nil, nil, err
					}
					runs = staged
					return nil, nil, nil
				case strings.Contains(joined, " sha256sum "):
					return []byte(runs + "  " + DefaultInstalledPath + "\n"), nil, nil
				case strings.HasSuffix(joined, "/e2e-recipes/manifest.sha256"):
					return manifest, nil, nil
				case strings.Contains(joined, " install-recipes "):
					_, manifest, err = RecipeBundle(backend.RepositoryRoot, backend.Dispatcher)
					return nil, nil, errors.Join(err, step("recipes"))
				case strings.HasSuffix(joined, " test -e /var/lib/subyard/guest-work-running"):
					if !test.interrupted {
						return nil, nil, errors.New("no mark")
					}
					return nil, nil, nil
				case strings.HasSuffix(joined, " bash -euo pipefail -s"):
					if strings.Contains(joined, "E2E_PROVISION_STEP=wait ") == strings.Contains(joined, "-- bash -c fixture-guest-work subyard-guest-work bash ") {
						t.Errorf("wrong guest work prefix: %s", joined)
					}
					_, name, _ := strings.Cut(joined, "--env E2E_PROVISION_STEP=")
					name, _, _ = strings.Cut(name, " ")
					err := step(name)
					provisioned = provisioned || err == nil && name == "install"
					if name == "wait" {
						closed = true
					} else if name == "install" && err == nil {
						closed = false
					} else if name == "download" && test.restarts {
						return []byte("  [ .. ] progress\ninner-incus=restarts\n"), nil, err
					}
					return nil, nil, err
				case strings.HasSuffix(joined, " rm -f -- /var/lib/subyard/test-vms/leases.json.update-until"):
					closed = false
					return nil, nil, nil
				case strings.HasSuffix(joined, " ip -4 -o route show default"):
					return []byte("default via 10.10.0.1 dev eth0\n"), nil, nil
				case strings.Contains(joined, " ip -4 -o address show "):
					return []byte("2: eth0 inet 10.10.0.5/24 scope global eth0\n"), nil, nil
				case strings.HasSuffix(joined, "/ssh_host_ed25519_key.pub"):
					return []byte(hostKey + "\n"), nil, nil
				case strings.HasSuffix(joined, "_test-vms-worker doctor"):
					if !strings.Contains(joined, "WANT_ENGINE_HASH="+runs+" ") || test.brokenUnit && !provisioned {
						return nil, nil, errors.New("doctor refused")
					}
					return nil, nil, nil
				}
				return nil, nil, fmt.Errorf("unexpected incus call: %s", joined)
			}}
			if err := backend.publishRoute(context.Background(), before); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, backend.Dispatcher, []byte("next release engine"), 0o755)
			if test.prepare != nil {
				test.prepare(t, backend)
			}
			check := func(want string, converged bool) {
				t.Helper()
				if got := strings.Join(steps, " "); got != want {
					t.Fatalf("steps %q, want %q", got, want)
				}
				if ready, err := backend.Converged(context.Background()); err != nil || ready != converged {
					t.Fatalf("converged=%t, want %t: %v", ready, converged, err)
				}
			}
			check("", false)
			err = backend.Apply(context.Background())
			if (err != nil) != (test.fail != "") {
				t.Fatalf("apply: %v", err)
			}
			check(test.want, test.fail == "")
			if closed {
				t.Fatal("the update left new leases refused")
			}
			if !test.restarts && !test.interrupted && strings.Contains(output.String(), " min") {
				t.Fatalf("a wait was announced without one: %q", output.String())
			}
			if test.fail == "" {
				return
			}
			var failure *ports.StageNotStartedError
			if kept := errors.As(err, &failure); kept != (test.kept != "") || kept && failure.Code != test.kept || !strings.Contains(err.Error(), "injected "+test.fail+" failure") {
				t.Fatalf("kept broker = %+v: %v", failure, err)
			}
			if marker != before.marker || test.kept != "" && runs != before.engineHash {
				t.Fatalf("a failed update published itself: broker %s, revision %s", runs, marker)
			}
			// A failure before the rename of a broker that already runs the new
			// engine is not a kept broker.
			if test.kept == "" && test.fail != "rename" {
				fail, steps = "download", nil
				if err := backend.Apply(context.Background()); err == nil || errors.As(err, &failure) {
					t.Fatalf("a half-updated broker was kept: %v", err)
				}
			}
			fail, steps = "", nil
			if err := backend.Apply(context.Background()); err != nil {
				t.Fatal(err)
			}
			check(test.repeat, true)
		})
	}
}

// Recipe scripts are drift of a running broker even with the same executable.
func TestInstalledRecipesCompareScriptsWithoutTheEngine(t *testing.T) {
	backend := fixtureBackend(t)
	_, installed, err := RecipeBundle(backend.RepositoryRoot, backend.Dispatcher)
	if err != nil {
		t.Fatal(err)
	}
	backend.Runner = &fakeRunner{handler: func(string, []string, []string, io.Reader) ([]byte, []byte, error) {
		return installed, nil, nil
	}}
	check := func(want bool) {
		t.Helper()
		if current, err := backend.recipesCurrent(context.Background()); err != nil || current != want {
			t.Fatalf("recipes current=%t, want %t: %v", current, want, err)
		}
	}
	testkit.WriteFile(t, backend.Dispatcher, []byte("next release engine"), 0o755)
	check(true)
	last := filepath.Join(backend.RepositoryRoot, recipeFiles[len(recipeFiles)-1])
	testkit.WriteFile(t, last, []byte("changed\n"), 0o644)
	check(false)
	installed = nil
	check(false)
}
