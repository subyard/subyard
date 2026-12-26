package hostruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

// TestMain lets the shell identity twin run this test executable as its engine dispatcher, so the
// test needs no engine build from the checkout.
func TestMain(m *testing.M) {
	// Config Git SSH sessions re-run this executable as their watchdog.
	RegisterConfigGitSSHWatchdog()
	if len(os.Args) > 1 && os.Args[1] == ConfigGitSSHWatchdogVerb {
		os.Exit(RunConfigGitSSHWatchdog(os.Args[2:], os.Stdin))
	}
	if len(os.Args) == 3 && os.Args[1] == "_nm-guard-file-id" {
		identity := NetworkManagerFileID(os.Args[2])
		if identity == "" {
			os.Exit(1)
		}
		fmt.Println(identity)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testNetworkGuard(
	binaries map[string]bool,
	run func(string, ...string) ([]byte, error),
) NetworkGuard {
	return NetworkGuard{
		Lookup: func(name string) (string, bool) {
			if binaries[name] {
				return "/test/" + name, true
			}
			return "", false
		},
		Run: func(_ context.Context, name string, arguments ...string) ([]byte, error) {
			return run(strings.TrimPrefix(name, "/test/"), arguments...)
		},
	}
}

func TestNetworkGuardAcceptsSafeRoutesWithoutNetworkManager(t *testing.T) {
	guard := testNetworkGuard(map[string]bool{"systemctl": true, "ip": true},
		func(name string, arguments ...string) ([]byte, error) {
			switch fmt.Sprint(append([]string{name}, arguments...)) {
			case "[systemctl is-active NetworkManager]":
				return []byte("inactive\n"), errors.New("inactive")
			case "[ip -j -4 route show default]":
				return []byte(`[{"dev":"enp1s0"}]`), nil
			case "[ip -j -d link show dev enp1s0]":
				return []byte(`[{}]`), nil
			default:
				return nil, errors.New("unexpected command")
			}
		})
	if err := guard.Check(context.Background(), []string{"incusbr0"}); err != nil {
		t.Fatal(err)
	}
}

const currentGuardConfig = "[keyfile]\nunmanaged-devices=except:type:wifi\n[device-subyard]\n" +
	"match-device=type:veth,driver:veth,interface-name:tap????????,interface-name:incusbr0\nmanaged=0\n"

func activeGuard(config, devices, routes string) NetworkGuard {
	return testNetworkGuard(map[string]bool{"systemctl": true, "NetworkManager": true, "nmcli": true, "ip": true},
		func(name string, arguments ...string) ([]byte, error) {
			switch name {
			case "systemctl":
				return []byte("active\n"), nil
			case "NetworkManager":
				return []byte(config), nil
			case "nmcli":
				return []byte(devices), nil
			case "ip":
				if len(arguments) > 1 && arguments[1] == "-4" {
					return []byte(routes), nil
				}
				return []byte(`[{}]`), nil
			}
			return nil, errors.New("unexpected command")
		})
}

func TestNetworkGuardValidatesEffectiveNetworkManagerConfig(t *testing.T) {
	guard := activeGuard(currentGuardConfig, "lo:connected (externally)\nincusbr0:unmanaged\n", `[]`)
	if err := guard.Check(context.Background(), []string{"incusbr0"}); err != nil {
		t.Fatal(err)
	}
}

func TestNetworkGuardReportsConfigBridgeStateAndRouteTogether(t *testing.T) {
	config := strings.Replace(currentGuardConfig, ",interface-name:incusbr0", "", 1)
	guard := activeGuard(config, "incusbr0:connected (externally)\n", `[{"dev":"veth1234"}]`)
	err := guard.Check(context.Background(), []string{"incusbr0"})
	for _, want := range []string{
		"[device-subyard] match-device lacks interface-name:incusbr0",
		"NetworkManager manages yard bridge incusbr0",
		"run yard init",
		`unsafe host default route uses "veth1234"`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q in %v", want, err)
		}
	}
}

// The shell dispatcher call runs the same vectors in tests/lib-power-network.sh.
func TestNetworkManagerConfigViolationsSharedVectors(t *testing.T) {
	root := filepath.Join("..", "..", "..", "tests", "fixtures", "nm-guard-vectors")
	cases, err := os.ReadDir(root)
	if err != nil || len(cases) == 0 {
		t.Fatalf("read shared vectors: %v", err)
	}
	for _, entry := range cases {
		t.Run(entry.Name(), func(t *testing.T) {
			read := func(name string) string {
				contents, err := os.ReadFile(filepath.Join(root, entry.Name(), name))
				if err != nil {
					t.Fatal(err)
				}
				return string(contents)
			}
			got := strings.Join(NetworkManagerConfigViolations(read("config"), strings.Fields(read("bridges"))), "\n")
			if want := strings.TrimSuffix(read("violations"), "\n"); got != want {
				t.Fatalf("violations:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestNetworkGuardRejectsUnsafeDefaultRoute(t *testing.T) {
	guard := testNetworkGuard(map[string]bool{"systemctl": true, "ip": true},
		func(name string, arguments ...string) ([]byte, error) {
			if name == "systemctl" {
				return []byte("inactive\n"), nil
			}
			if len(arguments) > 1 && arguments[1] == "-4" {
				return []byte(`[{"dev":"veth1234"}]`), nil
			}
			return []byte(`[{}]`), nil
		})
	err := guard.Check(context.Background(), []string{"incusbr0"})
	if err == nil || !strings.Contains(err.Error(), "unsafe host default route") {
		t.Fatalf("expected unsafe route error, got %v", err)
	}
}

func TestSystemContainerUplink(t *testing.T) {
	for _, tc := range []struct {
		dev, kind, detector string
		detectErr           error
		wantErr             string
	}{
		{"eth0", "lxc", "/usr/bin/systemd-detect-virt", nil, ""},
		{"eth0", "lxc", "/bin/systemd-detect-virt", nil, ""},
		{"eth0", "lxc", "", nil, `unsafe host default route uses veth "eth0"`},
		{"eth1", "lxc", "/usr/bin/systemd-detect-virt", nil, `unsafe host default route uses veth "eth1"`},
		{"eth0", "none", "/usr/bin/systemd-detect-virt", nil, `unsafe host default route uses veth "eth0"`},
		{"eth0", "docker", "/usr/bin/systemd-detect-virt", nil, `unsafe host default route uses veth "eth0"`},
		{"eth0", "lxc", "/usr/bin/systemd-detect-virt", errors.New("detector failed"), `unsafe host default route uses veth "eth0"`},
		{"incusbr0", "lxc", "/usr/bin/systemd-detect-virt", nil, `unsafe host default route uses "incusbr0"`},
	} {
		const ip = "/usr/sbin/ip"
		commands := fstest.MapFS{
			".":           hostCommandEntry(os.ModeDir|0o755, 0),
			"usr":         hostCommandEntry(os.ModeDir|0o755, 0),
			"usr/bin":     hostCommandEntry(os.ModeDir|0o755, 0),
			"bin":         hostCommandEntry(os.ModeDir|0o755, 0),
			"usr/sbin/ip": hostCommandEntry(0o755, 0),
		}
		if tc.detector != "" {
			commands[strings.TrimPrefix(tc.detector, "/")] = hostCommandEntry(0o755, 0)
		}
		guard := NetworkGuard{
			commandFS: commands,
			Run: func(_ context.Context, path string, args ...string) ([]byte, error) {
				switch {
				case path == tc.detector && slices.Equal(args, []string{"--container"}):
					return []byte(tc.kind + "\n"), tc.detectErr
				case path == ip && slices.Equal(args, []string{"-j", "-4", "route", "show", "default"}):
					return []byte(`[{"dev":"` + tc.dev + `"}]`), nil
				case path == ip && slices.Equal(args, []string{"-j", "-d", "link", "show", "dev", tc.dev}):
					return []byte(`[{"linkinfo":{"info_kind":"veth"}}]`), nil
				default:
					t.Fatalf("unexpected command: %s %v", path, args)
					return nil, nil
				}
			},
		}
		err := guard.Check(context.Background(), []string{"incusbr0"})
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("device %s, kind %s, detector %q, detector error %v: got %v, want %q", tc.dev, tc.kind, tc.detector, tc.detectErr, err, tc.wantErr)
		}
	}
}

func hostCommandEntry(mode os.FileMode, uid uint32) *fstest.MapFile {
	return &fstest.MapFile{Mode: mode, Sys: &syscall.Stat_t{Uid: uid}}
}

func TestNetworkGuardLooksUpOnlyTrustedContainerDetectors(t *testing.T) {
	const detector = "usr/bin/systemd-detect-virt"
	for _, tc := range []struct {
		name, path string
		mode       os.FileMode
		uid        uint32
		target     string
		wantPath   string
	}{
		{"usrmerged alias", detector, os.ModeSymlink | 0o777, 0, "../../bin/lxc-detector", "/usr/bin/lxc-detector"},
		{"absolute alias", detector, os.ModeSymlink | 0o777, 0, "/bin/lxc-detector", "/usr/bin/lxc-detector"},
		{"group writable file", detector, 0o775, 0, "", ""},
		{"world writable file", detector, 0o757, 0, "", ""},
		{"non-root file", detector, 0o755, 1000, "", ""},
		{"non-executable file", detector, 0o644, 0, "", ""},
		{"group writable ancestor", "usr", os.ModeDir | 0o775, 0, "", ""},
		{"world writable ancestor", "usr/bin", os.ModeDir | 0o757, 0, "", ""},
		{"writable root", ".", os.ModeDir | 0o777, 0, "", ""},
		{"non-root ancestor", "usr/bin", os.ModeDir | 0o755, 1000, "", ""},
		{"non-root link", detector, os.ModeSymlink | 0o777, 1000, "lxc-detector", ""},
		{"link into user directory", detector, os.ModeSymlink | 0o777, 0, "../../opt/user/lxc-detector", ""},
		{"link through user directory", detector, os.ModeSymlink | 0o777, 0, "../../opt/user/redirect", ""},
		{"link cycle", detector, os.ModeSymlink | 0o777, 0, "systemd-detect-virt", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := fstest.MapFS{
				".":                     hostCommandEntry(os.ModeDir|0o755, 0),
				"usr":                   hostCommandEntry(os.ModeDir|0o755, 0),
				"usr/bin":               hostCommandEntry(os.ModeDir|0o755, 0),
				detector:                hostCommandEntry(0o755, 0),
				"usr/bin/lxc-detector":  hostCommandEntry(0o755, 0),
				"opt":                   hostCommandEntry(os.ModeDir|0o755, 0),
				"opt/user":              hostCommandEntry(os.ModeDir|0o755, 1000),
				"opt/user/lxc-detector": hostCommandEntry(0o755, 0),
				"opt/user/redirect": {
					Mode: os.ModeSymlink | 0o777, Data: []byte("../../usr/bin/lxc-detector"), Sys: &syscall.Stat_t{},
				},
				"bin": {
					Mode: os.ModeSymlink | 0o777, Data: []byte("usr/bin"), Sys: &syscall.Stat_t{},
				},
			}
			commands[tc.path] = hostCommandEntry(tc.mode, tc.uid)
			commands[tc.path].Data = []byte(tc.target)
			got, ok := (NetworkGuard{commandFS: commands}).lookup("systemd-detect-virt")
			if got != tc.wantPath || ok != (tc.wantPath != "") {
				t.Fatalf("lookup = %q, %t, want %q, %t", got, ok, tc.wantPath, tc.wantPath != "")
			}
		})
	}
}

func TestNetworkGuardFailsClosedWhenNetworkManagerStateIsUnknown(t *testing.T) {
	guard := testNetworkGuard(map[string]bool{"NetworkManager": true, "ip": true},
		func(string, ...string) ([]byte, error) { return nil, nil })
	err := guard.Check(context.Background(), []string{"incusbr0"})
	if err == nil || !strings.Contains(err.Error(), "cannot inspect NetworkManager") {
		t.Fatalf("expected NetworkManager state error, got %v", err)
	}
}

func TestNetworkGuardRejectsUnsafeBridgeName(t *testing.T) {
	guard := testNetworkGuard(nil, func(string, ...string) ([]byte, error) { return nil, nil })
	if err := guard.Check(context.Background(), []string{"incusbr0;reboot"}); err == nil {
		t.Fatal("unsafe bridge name accepted")
	}
}

func TestRouteDevicesAreSubyardsOwn(t *testing.T) {
	for device, unsafe := range map[string]bool{
		"incusbr0": true, "veth1234": true, "tap1234abcd": true,
		"tap0": false, "br-0123456789ab": false, "docker0": false, "virbr0": false, "vnet3": false, "enp5s0": false,
	} {
		if got := unsafeDeviceName(device, []string{"incusbr0"}); got != unsafe {
			t.Errorf("unsafeDeviceName(%q) = %v, want %v", device, got, unsafe)
		}
	}
}

// The shell rule in scripts/lib-power.sh reads the same vectors in tests/lib-power-network.sh.
func TestNetworkManagerGuardStateSharedVectors(t *testing.T) {
	vectors, err := os.ReadFile(filepath.Join("..", "..", "..", "tests", "fixtures", "nm-guard-state.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(vectors)), "\n") {
		fields := strings.Split(line, "|")
		if got := NetworkManagerGuardState(fields[0], fields[1], fields[2], fields[3]); got != fields[4] {
			t.Errorf("%q: state %q, want %q", line, got, fields[4])
		}
	}
}

// power_nm_guard_static_text reads the same fixtures in tests/lib-power-network.sh.
func TestNetworkManagerGuardStaticSharedFixtures(t *testing.T) {
	root := filepath.Join("..", "..", "..", "tests", "fixtures", "nm-guard-static")
	confs, err := filepath.Glob(filepath.Join(root, "*.conf"))
	if err != nil || len(confs) == 0 {
		t.Fatalf("no static fixtures: %v", err)
	}
	for _, conf := range confs {
		contents, err := os.ReadFile(conf)
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(strings.TrimSuffix(conf, ".conf") + ".static")
		if err != nil {
			t.Fatal(err)
		}
		if got := NetworkManagerGuardStatic(string(contents)); got != string(want) {
			t.Errorf("%s: static %q, want %q", filepath.Base(conf), got, want)
		}
	}
}

func TestNetworkGuardReportsTheReadStateWhenPrintConfigFails(t *testing.T) {
	guard := testNetworkGuard(map[string]bool{"systemctl": true, "NetworkManager": true, "nmcli": true, "ip": true},
		func(name string, arguments ...string) ([]byte, error) {
			switch name {
			case "systemctl":
				return []byte("active\n"), nil
			case "NetworkManager":
				return nil, errors.New("permission denied")
			case "nmcli":
				return []byte("incusbr0:connected\n"), nil
			case "ip":
				return []byte(`[]`), nil
			}
			return nil, errors.New("unexpected command")
		})
	guard.State = func() string { return "unread-init" }
	err := guard.Check(context.Background(), []string{"incusbr0"})
	for _, want := range []string{"cannot read NetworkManager's effective configuration", "has not read the Subyard guard",
		"manages yard bridge incusbr0", "fix 'NetworkManager --print-config'", "reboot the host once, then rerun yard start"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

// The shell classifier in scripts/lib/host.sh reads the same fixtures in tests/lib-power-network.sh.
func TestNetworkManagerGuardFormatSharedFixtures(t *testing.T) {
	root := filepath.Join("..", "..", "..", "tests", "fixtures", "nm-guard-formats")
	expected, err := os.ReadFile(filepath.Join(root, "expected"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(expected)), "\n") {
		name, want, _ := strings.Cut(line, " ")
		directory := testkit.TempDir(t)
		conf := filepath.Join(directory, "zz-subyard-unmanaged.conf")
		contents, err := os.ReadFile(filepath.Join(root, name+".conf"))
		if err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, conf, contents, 0o644)
		got, err := NetworkManagerGuardCurrent(conf)
		if err != nil || got != (want == "current") {
			t.Errorf("%s: current=%v err=%v, want %s", name, got, err, want)
		}
	}
}

func TestNetworkGuardNamesThePendingReboot(t *testing.T) {
	config := strings.Replace(currentGuardConfig, ",interface-name:incusbr0", "", 1)
	guard := activeGuard(config, "incusbr0:unmanaged\n", `[]`)
	guard.State = func() string { return "unread-migration" }
	err := guard.Check(context.Background(), []string{"incusbr0"})
	if err == nil || !strings.Contains(err.Error(), "reboot the host once, then rerun yard start") {
		t.Fatalf("expected the pending reboot in %v", err)
	}
}

func TestNetworkGuardRefusesAFailedDeviceRead(t *testing.T) {
	guard := activeGuard(currentGuardConfig, "", `[]`)
	err := guard.Check(context.Background(), []string{"incusbr0"})
	if err == nil || !strings.Contains(err.Error(), "cannot read NetworkManager's devices") {
		t.Fatalf("an empty device read was accepted: %v", err)
	}
}

func TestNetworkManagerGuardCurrentRejectsReleasedForms(t *testing.T) {
	current := "# Subyard\n[device-subyard]\nmatch-device=type:veth,driver:veth,interface-name:incusbr0\nmanaged=0\n"
	released := "[main]\nno-auto-default=type:veth\n\n[keyfile]\nunmanaged-devices=type:veth\n\n" +
		"[device-subyard]\nmatch-device=type:veth\nmanaged=0\n"
	for name, test := range map[string]struct {
		guard, legacy string
		want          bool
	}{
		"absent": {want: true}, "current": {guard: current, want: true},
		"released": {guard: released}, "appending key": {guard: "[keyfile]\nunmanaged-devices+=type:veth\n"},
		"legacy":      {guard: current, legacy: "[keyfile]\nunmanaged-devices=type:veth\n"},
		"legacy only": {legacy: "[keyfile]\nunmanaged-devices=type:veth\n"},
	} {
		t.Run(name, func(t *testing.T) {
			directory := testkit.TempDir(t)
			conf := filepath.Join(directory, "zz-subyard-unmanaged.conf")
			for path, contents := range map[string]string{conf: test.guard, filepath.Join(directory, "99-subyard-unmanaged.conf"): test.legacy} {
				if contents != "" {
					testkit.WriteFile(t, path, []byte(contents), 0o644)
				}
			}
			got, err := NetworkManagerGuardCurrent(conf)
			if err != nil || got != test.want {
				t.Fatalf("NetworkManagerGuardCurrent = %v, %v; want %v", got, err, test.want)
			}
		})
	}
}

func TestNetworkManagerGuardCurrentCountsADanglingLegacyLink(t *testing.T) {
	directory := testkit.TempDir(t)
	if err := os.Symlink(filepath.Join(directory, "missing"), filepath.Join(directory, "99-subyard-unmanaged.conf")); err != nil {
		t.Fatal(err)
	}
	if current, err := NetworkManagerGuardCurrent(filepath.Join(directory, "zz-subyard-unmanaged.conf")); err != nil || current {
		t.Fatalf("dangling legacy link: current=%v err=%v", current, err)
	}
}

func TestNetworkGuardRefusesAnUnreadGuard(t *testing.T) {
	guard := activeGuard(currentGuardConfig, "incusbr0:unmanaged\n", `[]`)
	guard.State = func() string { return "unread-init" }
	err := guard.Check(context.Background(), []string{"incusbr0"})
	if err == nil || !strings.Contains(err.Error(), "has not read the Subyard guard") ||
		!strings.Contains(err.Error(), "reboot the host once") || strings.Contains(err.Error(), "restart NetworkManager") {
		t.Fatalf("an unread guard did not refuse the start: %v", err)
	}
	guard.State = func() string { return "loaded-reboot" }
	if err := guard.Check(context.Background(), []string{"incusbr0"}); err != nil {
		t.Fatalf("a migrated guard waiting for the reboot blocked the start: %v", err)
	}
}

func TestNetworkManagerGuardCurrentTreatsADanglingGuardLinkAsReleased(t *testing.T) {
	directory := testkit.TempDir(t)
	conf := filepath.Join(directory, "zz-subyard-unmanaged.conf")
	if err := os.Symlink(filepath.Join(directory, "missing"), conf); err != nil {
		t.Fatal(err)
	}
	if current, err := NetworkManagerGuardCurrent(conf); err != nil || current {
		t.Fatalf("dangling guard link: current=%v err=%v", current, err)
	}
}

// Removing any one rendered entry fails the rule through Go and the shell dispatcher.
func TestNetworkManagerGuardRuleRequiresEveryRenderedEntry(t *testing.T) {
	entries := append(slices.Clone(NetworkManagerGuardStaticEntries), "interface-name:incusbr0")
	for index := range entries {
		kept := slices.Delete(slices.Clone(entries), index, index+1)
		config := "[device-subyard]\nmatch-device=" + strings.Join(kept, ",") + "\nmanaged=0\n"
		if violations := NetworkManagerConfigViolations(config, []string{"incusbr0"}); len(violations) == 0 {
			t.Errorf("a guard without %s passed", entries[index])
		}
	}
}

func bindGuardRecord(t *testing.T, record, guard, boot, contents, state string) {
	t.Helper()
	testkit.WriteFile(t, record, []byte(boot+" "+NetworkManagerFileID(guard)+" "+NetworkManagerGuardStaticHash(contents)+" "+state+" init\n"), 0o644)
}

func TestNetworkManagerFileIDMatchesShell(t *testing.T) {
	guard := filepath.Join(testkit.TempDir(t), "zz.conf")
	testkit.WriteFile(t, guard, []byte("[device-subyard]\n"), 0o644)
	command := exec.Command("bash", "-c", `. "$1"; power_nm_file_id "$2"`, "_",
		filepath.Join("..", "..", "..", "scripts", "lib-power.sh"), guard)
	dispatcher, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command.Env = append(os.Environ(), "LC_ALL=C", "SUBYARD_DISPATCHER_PATH="+dispatcher)
	output, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(output)), NetworkManagerFileID(guard); got == "" || got != want {
		t.Fatalf("shell identity %q, Go identity %q", got, want)
	}
}

// A link in place of the guard is never bound: it could be retargeted and restored behind the
// record (the shell twin runs in tests/lib-power-network.sh).
func TestLocalNetworkManagerGuardStateRefusesALinkedGuard(t *testing.T) {
	directory := testkit.TempDir(t)
	target, other, guard := filepath.Join(directory, "a.conf"), filepath.Join(directory, "b.conf"), filepath.Join(directory, "zz.conf")
	boot, record := filepath.Join(directory, "boot_id"), filepath.Join(directory, "state")
	rendered := "[device-subyard]\nmatch-device=type:veth,driver:veth,interface-name:tap????????,interface-name:incusbr0\nmanaged=0\n"
	testkit.WriteFile(t, target, []byte(rendered), 0o644)
	testkit.WriteFile(t, other, []byte("[device-subyard]\nmatch-device=interface-name:incusbr0\nmanaged=0\n"), 0o644)
	testkit.WriteFile(t, boot, []byte("b2\n"), 0o644)
	if err := os.Symlink(target, guard); err != nil {
		t.Fatal(err)
	}
	bindGuardRecord(t, record, guard, "b1", rendered, "held")
	if got := networkManagerGuardStateAt(record, guard, boot); got != "unbound" {
		t.Fatalf("a linked guard with a record for its target gave %q", got)
	}
	// Retarget to B and back to the unchanged A: still unbound.
	for _, destination := range []string{other, target} {
		if err := os.Remove(guard); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(destination, guard); err != nil {
			t.Fatal(err)
		}
	}
	if got := networkManagerGuardStateAt(record, guard, boot); got != "unbound" {
		t.Fatalf("a restored guard link gave %q", got)
	}
	// The regular file it points to, bound by its own record, loads.
	bindGuardRecord(t, record, target, "b1", rendered, "held")
	if got := networkManagerGuardStateAt(record, target, boot); got != "loaded" {
		t.Fatalf("a bound regular guard gave %q", got)
	}
	// Any rewrite changes the identity, even with equal bytes (a hand restore).
	time.Sleep(30 * time.Millisecond)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, target, []byte(rendered), 0o644)
	if got := networkManagerGuardStateAt(record, target, boot); got != "unbound" {
		t.Fatalf("a restored file gave %q", got)
	}
}

// A FIFO or directory in place of the guard reads unbound at once and is never opened.
func TestLocalNetworkManagerGuardStateRefusesNonRegularGuards(t *testing.T) {
	directory := testkit.TempDir(t)
	boot, record := filepath.Join(directory, "boot_id"), filepath.Join(directory, "state")
	testkit.WriteFile(t, boot, []byte("b2\n"), 0o644)
	fifo, folder := filepath.Join(directory, "fifo.conf"), filepath.Join(directory, "dir.conf")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, guard := range []string{fifo, folder} {
		done := make(chan string, 1)
		go func() { done <- networkManagerGuardStateAt(record, guard, boot) }()
		select {
		case got := <-done:
			if got != "unbound" {
				t.Fatalf("%s gave %q", filepath.Base(guard), got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked the read", filepath.Base(guard))
		}
	}
}

func TestLocalNetworkManagerGuardStateNeverLoadsWithoutTheRecord(t *testing.T) {
	directory := testkit.TempDir(t)
	guard, boot, record := filepath.Join(directory, "zz.conf"), filepath.Join(directory, "boot_id"), filepath.Join(directory, "state")
	testkit.WriteFile(t, guard, []byte("[device-subyard]\n"), 0o644)
	testkit.WriteFile(t, boot, []byte("b2\n"), 0o644)
	if got := networkManagerGuardStateAt(record, guard, boot); got != "unbound" {
		t.Fatalf("a missing record gave %q", got)
	}
	bindGuardRecord(t, record, guard, "b1", "[device-subyard]\nmanaged=1\n", "held")
	if got := networkManagerGuardStateAt(record, guard, boot); got != "unbound" {
		t.Fatalf("a record for other content gave %q", got)
	}
	bindGuardRecord(t, record, guard, "b1", "[device-subyard]\n", "unread")
	if got := networkManagerGuardStateAt(record, guard, boot); got != "loaded" {
		t.Fatalf("a bound record from another boot gave %q", got)
	}
	contents, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, record, []byte(strings.Replace(string(contents), ".", ",", 1)), 0o644)
	if got := networkManagerGuardStateAt(record, guard, boot); got != "loaded" {
		t.Fatalf("a legacy decimal-comma record from another boot gave %q", got)
	}
}

func TestLocalNetworkManagerGuardStateNeverLoadsFromAnUnreadableRecord(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file")
	}
	directory := testkit.TempDir(t)
	guard, boot, record := filepath.Join(directory, "zz.conf"), filepath.Join(directory, "boot_id"), filepath.Join(directory, "state")
	testkit.WriteFile(t, guard, []byte("[device-subyard]\n"), 0o644)
	testkit.WriteFile(t, boot, []byte("b1\n"), 0o644)
	bindGuardRecord(t, record, guard, "b0", "[device-subyard]\n", "unread")
	if err := os.Chmod(record, 0o000); err != nil {
		t.Fatal(err)
	}
	if got := networkManagerGuardStateAt(record, guard, boot); got != "unbound" {
		t.Fatalf("an unreadable record gave %q", got)
	}
	if err := os.Chmod(record, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := networkManagerGuardStateAt(record, guard, boot); got != "loaded" {
		t.Fatalf("a readable record from another boot gave %q", got)
	}
}

func TestNetworkGuardSendsAnUnboundGuardToInit(t *testing.T) {
	guard := activeGuard(currentGuardConfig, "incusbr0:unmanaged\n", `[]`)
	guard.State = func() string { return "unbound" }
	err := guard.Check(context.Background(), []string{"incusbr0"})
	if err == nil || !strings.Contains(err.Error(), "run yard init, then reboot the host once, then rerun yard start") {
		t.Fatalf("an unbound guard did not name init and the reboot: %v", err)
	}
}

func TestNetworkGuardSendsAManagedBridgeToInit(t *testing.T) {
	guard := activeGuard(currentGuardConfig, "incusbr0:connected (externally)\n", `[]`)
	err := guard.Check(context.Background(), []string{"incusbr0"})
	want := "NetworkManager guard is not effective: NetworkManager manages yard bridge incusbr0 — rerun yard init"
	if err == nil || err.Error() != want {
		t.Fatalf("bridge-only refusal = %v, want %q", err, want)
	}
}

func TestRebootRequiredLeavesOutTheGuardThatNeedsInit(t *testing.T) {
	for reminder, want := range map[string]string{
		"": "", NetworkManagerUnboundReminder: "",
		NetworkManagerRebootReminder: NetworkManagerRebootReminder, NetworkManagerUnreadReminder: NetworkManagerUnreadReminder,
	} {
		if got := RebootRequired(reminder); got != want {
			t.Errorf("%q: %q", reminder, got)
		}
	}
}
