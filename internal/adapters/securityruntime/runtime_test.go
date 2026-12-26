package securityruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/previewroute"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestSecurityRuntimeRejectsStaticSocketMountWithoutHostAccess(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Environment["HOST_MOUNTS"] = "daemon:/run/docker.sock:rw:0755"
	_, err := runtime.CheckSecurity(context.Background(), false, true)
	if !errors.Is(err, ErrContract) {
		t.Fatalf("expected contract failure, got %v", err)
	}
}

func TestSecurityRuntimeValidatesLivePolicyWithoutIncusHost(t *testing.T) {
	runtime := testRuntime(t)
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return safeState(), true, nil
	}
	state, err := runtime.CheckSecurity(context.Background(), true, true)
	if err != nil || state != "live" {
		t.Fatalf("state=%q err=%v", state, err)
	}
}

func TestSecurityRuntimeRejectsManagedDiskOutsideHostBase(t *testing.T) {
	runtime := testRuntime(t)
	state := safeState()
	state.Instance.Devices["host-source"] = map[string]string{
		"type": "disk", "source": "/etc", "path": "/mnt/host/source",
	}
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return state, true, nil
	}
	_, err := runtime.CheckSecurity(context.Background(), true, true)
	if !errors.Is(err, ErrContract) {
		t.Fatalf("expected contract failure, got %v", err)
	}
}

func TestSecurityRuntimeValidatesPreviewTailscaleRoute(t *testing.T) {
	for _, failure := range []string{
		"", "foreign", "inherited receipt", "inherited device", "local device divergence",
		"divergent", "wrong port", "inactive", "different active address", "pending",
		"extra option", "loopback", "wildcard", "LAN", "wrong type", "VM", "unknown kind",
	} {
		t.Run(failure, func(t *testing.T) {
			runtime := testRuntime(t)
			runtime.Yard.YardKind = domain.YardContainer
			runtime.Environment["WEB_PREVIEW_HOST_PORT"] = "32222"
			runtime.ResolveOwnerAddress = func(context.Context, string) (string, error) {
				if failure == "inactive" {
					return "", errors.New("inactive")
				}
				if failure == "different active address" {
					return "100.101.102.104", nil
				}
				return "100.101.102.103", nil
			}
			state := safeState()
			device := previewroute.Device("100.101.102.103", "32222")
			marker := "v1:100.101.102.103:32222"
			state.Instance.Config[previewroute.Key] = marker
			state.Instance.LocalConfig[previewroute.Key] = marker
			state.Instance.Devices[previewroute.DeviceName] = device
			state.Instance.LocalDevices[previewroute.DeviceName] = device
			switch failure {
			case "foreign":
				delete(state.Instance.Config, previewroute.Key)
				delete(state.Instance.LocalConfig, previewroute.Key)
			case "inherited receipt":
				delete(state.Instance.LocalConfig, previewroute.Key)
			case "inherited device":
				delete(state.Instance.LocalDevices, previewroute.DeviceName)
			case "local device divergence":
				local := maps.Clone(device)
				local["connect"] = "tcp:127.0.0.1:9999"
				state.Instance.LocalDevices[previewroute.DeviceName] = local
			case "divergent":
				device["connect"] = "tcp:127.0.0.1:9999"
			case "wrong port":
				runtime.Environment["WEB_PREVIEW_HOST_PORT"] = "32223"
			case "pending":
				state.Instance.LocalConfig[previewroute.Key] = "v1:pending:100.101.102.103:32222"
			case "extra option":
				device["nat"] = "true"
			case "loopback", "wildcard", "LAN":
				host := map[string]string{"loopback": "127.0.0.1", "wildcard": "0.0.0.0", "LAN": "192.168.1.2"}[failure]
				device["listen"] = "tcp:" + host + ":32222"
				state.Instance.LocalConfig[previewroute.Key] = "v1:" + host + ":32222"
			case "wrong type":
				device["type"] = "disk"
			case "VM":
				runtime.Yard.YardKind = domain.YardVM
			case "unknown kind":
				runtime.Yard.YardKind = ""
			}
			runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) { return state, true, nil }
			security, err := runtime.CheckSecurity(context.Background(), true, true)
			if failure == "" {
				if err != nil || security != "live" {
					t.Fatalf("owned preview security=%q error=%v", security, err)
				}
			} else if !errors.Is(err, ErrContract) || security != "FAIL" {
				t.Fatalf("unsafe preview security=%q error=%v", security, err)
			}
		})
	}
}

func TestSecurityRuntimeValidatesIntegrationTailscaleRoute(t *testing.T) {
	for _, failure := range []string{"", "unselected", "foreign", "divergent", "inactive", "pending", "extra option"} {
		t.Run(failure, func(t *testing.T) {
			runtime := testRuntime(t)
			runtime.Integrations = []profile.IntegrationDefinition{{Name: "sample-dashboard", Dashboard: &profile.IntegrationDashboard{PortSetting: "SAMPLE_DASHBOARD_PORT", GuestPort: 8080, ContainerRoute: &profile.IntegrationRoute{MarkerKey: "user.subyard.sample_dashboard", DeviceName: "sample-dashboard"}}}}
			runtime.Environment["CODING_TOOL_INTEGRATIONS"] = "sample-dashboard"
			runtime.Environment["SAMPLE_DASHBOARD_PORT"] = "22222"
			runtime.ResolveOwnerAddress = func(context.Context, string) (string, error) {
				if failure == "inactive" {
					return "", errors.New("inactive")
				}
				return "100.101.102.103", nil
			}
			state := safeState()
			device := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:8080"}
			state.Instance.Devices["sample-dashboard"] = device
			state.Instance.LocalConfig["user.subyard.sample_dashboard"] = "v2:100.101.102.103:22222"
			switch failure {
			case "unselected":
				runtime.Environment["CODING_TOOL_INTEGRATIONS"] = "codex"
			case "foreign":
				delete(state.Instance.LocalConfig, "user.subyard.sample_dashboard")
			case "divergent":
				device["connect"] = "tcp:127.0.0.1:9999"
			case "pending":
				state.Instance.LocalConfig["user.subyard.sample_dashboard"] = "v2:pending:100.101.102.103:22222"
			case "extra option":
				device["nat"] = "true"
			}
			runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) { return state, true, nil }
			_, err := runtime.CheckSecurity(context.Background(), true, true)
			if (err != nil) != (failure != "") {
				t.Fatalf("security error = %v", err)
			}
		})
	}
}

func TestSecurityRuntimeAcceptsExactOwnedTailscaleProxy(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Environment["SAMPLE_DASHBOARD_ADVERTISE_HOST"] = "owner.tailnet.ts.net"
	runtime.Environment["SAMPLE_DASHBOARD_HOST_PORT"] = "19119"
	contract := resource.ProxyContract{
		Profile: "sample", Resource: "dashboard", Device: "sample-dashboard",
		AdvertiseHostSetting: "SAMPLE_DASHBOARD_ADVERTISE_HOST",
		HostPortSetting:      "SAMPLE_DASHBOARD_HOST_PORT",
		Connect:              "tcp:127.0.0.1:9119",
		AddressPolicy:        resource.ProxyAddressTailscaleOnly,
		OwnershipMetadata:    true,
	}
	runtime.ProxyContracts = []resource.ProxyContract{contract}
	runtime.ResolveOwnerAddress = func(context.Context, string) (string, error) {
		return "100.101.102.103", nil
	}
	state := safeState()
	state.Instance.Devices["sample-dashboard"] = map[string]string{
		"type": "proxy", "listen": "tcp:100.101.102.103:19119",
		"connect": "tcp:127.0.0.1:9119", "bind": "host",
	}
	state.Instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(
		state.Instance.Devices["sample-dashboard"],
	)
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return state, true, nil
	}
	if _, err := runtime.CheckSecurity(context.Background(), true, true); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityRuntimePublicUDPProxyRequiresExactOwnerAndGuest(t *testing.T) {
	contract := resource.ProxyContract{
		Profile: "sample", Resource: "relay", Device: "sample-relay",
		AdvertiseHostSetting: "SAMPLE_IPV4", HostPortSetting: "SAMPLE_PORT",
		OwnerInterfaceSetting: "SAMPLE_INTERFACE", Connect: "udp:guest:41999",
		AddressPolicy: resource.ProxyAddressOwnerIPv4UDP, OwnershipMetadata: true,
	}
	for _, scenario := range []struct {
		name   string
		mutate func(*Runtime, *ports.ReconcileState)
		valid  bool
	}{
		{"exact", nil, true},
		{"wrong profile", func(r *Runtime, _ *ports.ReconcileState) { r.Environment["ENVIRONMENT_PROFILES"] = "" }, false},
		{"default yard", func(r *Runtime, _ *ports.ReconcileState) { r.Yard.YardName = "default" }, false},
		{"other template", func(r *Runtime, _ *ports.ReconcileState) { r.Environment["YARD_TEMPLATE"] = "other" }, true},
		{"wrong kind", func(r *Runtime, _ *ports.ReconcileState) { r.Yard.YardKind = domain.YardContainer }, false},
		{"owner IP moved", func(r *Runtime, _ *ports.ReconcileState) {
			r.OwnerIPv4OnInterface = func(string, string) bool { return false }
		}, false},
		{"wrong guest pin", func(_ *Runtime, s *ports.ReconcileState) { s.Instance.Devices["eth0"]["ipv4.address"] = "10.80.0.11" }, false},
		{"wrong NAT", func(_ *Runtime, s *ports.ReconcileState) { s.Instance.Devices["sample-relay"]["nat"] = "false" }, false},
		{"extra option", func(_ *Runtime, s *ports.ReconcileState) {
			s.Instance.Devices["sample-relay"]["proxy_protocol"] = "true"
		}, false},
		{"inherited proxy", func(_ *Runtime, s *ports.ReconcileState) { delete(s.Instance.LocalDevices, "sample-relay") }, false},
		{"unowned", func(_ *Runtime, s *ports.ReconcileState) { delete(s.Instance.LocalConfig, contract.OwnershipKey()) }, false},
		// The refusal names the setting an older registration left unset.
		{"port unset", func(r *Runtime, _ *ports.ReconcileState) { delete(r.Environment, "SAMPLE_PORT") }, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runtime := testRuntime(t)
			runtime.Yard.YardName = "personal-relay"
			runtime.Yard.YardKind = domain.YardVM
			runtime.Environment["YARD_TEMPLATE"] = "sample"
			runtime.Environment["ENVIRONMENT_PROFILES"] = "sample"
			runtime.Environment["SAMPLE_IPV4"] = "10.20.30.40"
			runtime.Environment["SAMPLE_PORT"] = "42000"
			runtime.Environment["SAMPLE_INTERFACE"] = "eth0"
			runtime.OwnerIPv4OnInterface = func(name, address string) bool { return name == "eth0" && address == "10.20.30.40" }
			runtime.ProxyContracts = []resource.ProxyContract{contract}
			state := safeState()
			state.Instance.Devices["eth0"] = map[string]string{"type": "nic", "ipv4.address": "10.80.0.10"}
			device := map[string]string{"type": "proxy", "listen": "udp:10.20.30.40:42000", "connect": "udp:10.80.0.10:41999", "bind": "host", "nat": "true"}
			state.Instance.Devices["sample-relay"] = device
			state.Instance.LocalDevices["sample-relay"] = device
			state.Instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(device)
			if scenario.mutate != nil {
				scenario.mutate(&runtime, &state)
			}
			runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) { return state, true, nil }
			_, failures, err := runtime.CheckSecurityFailures(context.Background(), true, true)
			if (err == nil) != scenario.valid || scenario.name == "port unset" && !strings.Contains(strings.Join(failures, "\n"), "SAMPLE_PORT is not set") {
				t.Fatalf("valid=%t err=%v", scenario.valid, err)
			}
		})
	}
}

func TestSecurityRuntimeRejectsLoopbackForTailscaleOnlyProxy(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Environment["SAMPLE_DASHBOARD_ADVERTISE_HOST"] = "127.0.0.1"
	runtime.Environment["SAMPLE_DASHBOARD_HOST_PORT"] = "19119"
	contract := resource.ProxyContract{
		Profile: "sample", Resource: "dashboard", Device: "sample-dashboard",
		AdvertiseHostSetting: "SAMPLE_DASHBOARD_ADVERTISE_HOST",
		HostPortSetting:      "SAMPLE_DASHBOARD_HOST_PORT",
		Connect:              "tcp:127.0.0.1:9119",
		AddressPolicy:        resource.ProxyAddressTailscaleOnly,
		OwnershipMetadata:    true,
	}
	runtime.ProxyContracts = []resource.ProxyContract{contract}
	state := safeState()
	state.Instance.Devices[contract.Device] = map[string]string{
		"type": "proxy", "listen": "tcp:127.0.0.1:19119",
		"connect": contract.Connect, "bind": "host",
	}
	state.Instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(
		state.Instance.Devices[contract.Device],
	)
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return state, true, nil
	}
	if _, err := runtime.CheckSecurity(context.Background(), true, true); !errors.Is(err, ErrContract) {
		t.Fatalf("expected tailscale-only loopback rejection, got %v", err)
	}
}

func TestSecurityRuntimeRejectsProxyOutsideOwnedContract(t *testing.T) {
	tests := map[string]map[string]string{
		"unexpected device": {"type": "proxy", "listen": "tcp:100.101.102.103:19119", "connect": "tcp:127.0.0.1:9119", "bind": "host"},
		"wrong type":        {"type": "disk", "listen": "tcp:100.101.102.103:19119", "connect": "tcp:127.0.0.1:9119", "bind": "host"},
		"loopback listener": {"type": "proxy", "listen": "tcp:127.0.0.1:19119", "connect": "tcp:127.0.0.1:9119", "bind": "host"},
		"wrong address":     {"type": "proxy", "listen": "tcp:100.101.102.104:19119", "connect": "tcp:127.0.0.1:9119", "bind": "host"},
		"wrong port":        {"type": "proxy", "listen": "tcp:100.101.102.103:19120", "connect": "tcp:127.0.0.1:9119", "bind": "host"},
		"wrong connect":     {"type": "proxy", "listen": "tcp:100.101.102.103:19119", "connect": "tcp:0.0.0.0:9119", "bind": "host"},
		"wildcard":          {"type": "proxy", "listen": "tcp:0.0.0.0:19119", "connect": "tcp:127.0.0.1:9119", "bind": "host"},
		"unexpected option": {"type": "proxy", "listen": "tcp:100.101.102.103:19119", "connect": "tcp:127.0.0.1:9119", "bind": "host", "proxy_protocol": "true"},
	}
	for name, device := range tests {
		t.Run(name, func(t *testing.T) {
			runtime := testRuntime(t)
			runtime.Environment["SAMPLE_DASHBOARD_ADVERTISE_HOST"] = "owner.tailnet.ts.net"
			runtime.Environment["SAMPLE_DASHBOARD_HOST_PORT"] = "19119"
			contract := resource.ProxyContract{
				Profile: "sample", Resource: "dashboard", Device: "sample-dashboard",
				AdvertiseHostSetting: "SAMPLE_DASHBOARD_ADVERTISE_HOST",
				HostPortSetting:      "SAMPLE_DASHBOARD_HOST_PORT",
				Connect:              "tcp:127.0.0.1:9119",
				AddressPolicy:        resource.ProxyAddressTailscaleOnly,
				OwnershipMetadata:    true,
			}
			runtime.ProxyContracts = []resource.ProxyContract{contract}
			runtime.ResolveOwnerAddress = func(context.Context, string) (string, error) {
				return "100.101.102.103", nil
			}
			state := safeState()
			deviceName := "sample-dashboard"
			if name == "unexpected device" {
				deviceName = "foreign-dashboard"
			}
			state.Instance.Devices[deviceName] = device
			state.Instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(device)
			runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
				return state, true, nil
			}
			if _, err := runtime.CheckSecurity(context.Background(), true, true); !errors.Is(err, ErrContract) {
				t.Fatalf("expected proxy contract failure, got %v", err)
			}
		})
	}
}

func TestSecurityRuntimeRejectsOwnedProxyWithoutMatchingMetadata(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Environment["SAMPLE_DASHBOARD_ADVERTISE_HOST"] = "owner.tailnet.ts.net"
	runtime.Environment["SAMPLE_DASHBOARD_HOST_PORT"] = "19119"
	contract := resource.ProxyContract{
		Profile: "sample", Resource: "dashboard", Device: "sample-dashboard",
		AdvertiseHostSetting: "SAMPLE_DASHBOARD_ADVERTISE_HOST",
		HostPortSetting:      "SAMPLE_DASHBOARD_HOST_PORT",
		Connect:              "tcp:127.0.0.1:9119",
		AddressPolicy:        resource.ProxyAddressTailscaleOnly,
		OwnershipMetadata:    true,
	}
	runtime.ProxyContracts = []resource.ProxyContract{contract}
	runtime.ResolveOwnerAddress = func(context.Context, string) (string, error) {
		return "100.101.102.103", nil
	}
	state := safeState()
	state.Instance.Devices[contract.Device] = map[string]string{
		"type": "proxy", "listen": "tcp:100.101.102.103:19119",
		"connect": contract.Connect, "bind": "host",
	}
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return state, true, nil
	}
	if _, err := runtime.CheckSecurity(context.Background(), true, true); !errors.Is(err, ErrContract) {
		t.Fatalf("expected missing proxy ownership metadata failure, got %v", err)
	}
}

func TestSecurityRuntimeAcceptsExactTypedProxyWithoutOptionalOwnershipMetadata(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Environment["SAMPLE_SERVER_ADVERTISE_HOST"] = "127.0.0.1"
	runtime.Environment["SAMPLE_SERVER_HOST_PORT"] = "17678"
	contract := resource.ProxyContract{
		Profile: "sample", Resource: "sample-service", Device: "sample-server",
		AdvertiseHostSetting: "SAMPLE_SERVER_ADVERTISE_HOST", HostPortSetting: "SAMPLE_SERVER_HOST_PORT",
		Connect: "tcp:127.0.0.1:6768", AddressPolicy: resource.ProxyAddressLoopbackOrTailscale,
	}
	runtime.ProxyContracts = []resource.ProxyContract{contract}
	state := safeState()
	state.Instance.Devices[contract.Device] = map[string]string{
		"type": "proxy", "listen": "tcp:127.0.0.1:17678",
		"connect": contract.Connect, "bind": "host",
	}
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return state, true, nil
	}
	if _, err := runtime.CheckSecurity(context.Background(), true, true); err != nil {
		t.Fatal(err)
	}
}

func TestSelectOwnerAddressRejectsAmbiguousAndUntrustedDNS(t *testing.T) {
	tailscale := map[string]struct{}{"100.101.102.103": {}}
	active := map[string]struct{}{"100.101.102.103": {}, "192.0.2.10": {}}
	tests := map[string][]string{
		"mixed public and Tailscale": {"100.101.102.103", "203.0.113.10"},
		"multiple local answers":     {"100.101.102.103", "192.0.2.10"},
		"public only":                {"203.0.113.10"},
		"no IPv4":                    {"2001:db8::1"},
	}
	for name, resolved := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := selectOwnerAddress(resolved, tailscale, active); err == nil {
				t.Fatal("expected owner-address rejection")
			}
		})
	}
	address, err := selectOwnerAddress(
		[]string{"100.101.102.103", "100.101.102.103"}, tailscale, active,
	)
	if err != nil || address != "100.101.102.103" {
		t.Fatalf("exact Tailscale address rejected: address=%q err=%v", address, err)
	}
}

func TestSecurityRuntimeRejectsProfileSocketMount(t *testing.T) {
	runtime := testRuntime(t)
	profile := filepath.Join(runtime.RepositoryRoot, "config", "profiles", "unsafe")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "profile.conf"),
		[]byte(`ENV_MOUNTS="/var/run/docker.sock:/var/run/docker.sock"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runtime.CheckSecurity(context.Background(), false, true)
	if !errors.Is(err, ErrContract) {
		t.Fatalf("expected profile socket failure, got %v", err)
	}
}

func TestSecurityRuntimeRejectsUnselectedUnsafePackageSource(t *testing.T) {
	runtime := testRuntime(t)
	directory := filepath.Join(runtime.RepositoryRoot, "config/profiles/unselected")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(runtime.RepositoryRoot, "external.conf")
	if err := os.WriteFile(target, []byte("CACHES=/srv/cache/safe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(directory, "profile.conf")); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.CheckSecurity(context.Background(), false, true); !errors.Is(err, ErrContract) {
		t.Fatalf("unsafe unselected source=%v", err)
	}
}

func TestSecurityRuntimeProfilesEntryAliasPreservesUnselectedChecks(t *testing.T) {
	runtime := testRuntime(t)
	profiles := filepath.Join(runtime.RepositoryRoot, "config/profiles")
	directory := filepath.Join(profiles, "unselected")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "profile.conf"), []byte("ENV_MOUNTS=/var/run/docker.sock:/var/run/docker.sock\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(runtime.RepositoryRoot, "profiles-alias")
	if err := os.Symlink(profiles, alias); err != nil {
		t.Fatal(err)
	}
	runtime.Environment["SUBYARD_PROFILES_DIR"] = alias
	for _, finding := range runtime.staticFindings() {
		if finding.level == "fail" && strings.Contains(finding.message, "unselected") && strings.Contains(finding.message, "socket") {
			return
		}
	}
	t.Fatal("entry alias bypassed unselected profile socket policy")
}

func TestSecurityRuntimeRejectsAppendedProfilesSymlink(t *testing.T) {
	for _, relative := range []string{"config", "config/profiles"} {
		t.Run(relative, func(t *testing.T) {
			runtime := testRuntime(t)
			target := testkit.TempDir(t)
			path := filepath.Join(runtime.RepositoryRoot, relative)
			if err := os.Rename(path, path+"-old"); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			if relative == "config" {
				if err := os.Mkdir(filepath.Join(target, "profiles"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, finding := range runtime.staticFindings() {
				if finding.level == "fail" && strings.Contains(finding.message, "read profiles:") {
					return
				}
			}
			t.Fatal("default profile inventory accepted appended symlink")
		})
	}
}

func TestSecurityRuntimeRejectsUnsupportedAndDisabledNestedDevices(t *testing.T) {
	for name, source := range map[string]string{
		"unsupported": "/dev/mem",
		"disabled":    "/dev/vsock",
	} {
		t.Run(name, func(t *testing.T) {
			runtime := testRuntime(t)
			state := safeState()
			state.Instance.Devices["fixture"] = map[string]string{"type": "unix-char", "source": source}
			runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
				return state, true, nil
			}
			_, err := runtime.CheckSecurity(context.Background(), true, true)
			if !errors.Is(err, ErrContract) {
				t.Fatalf("expected unix-char failure, got %v", err)
			}
		})
	}
}

func TestSecurityRuntimeChecksKVMDeviceOwners(t *testing.T) {
	kvm := map[string]string{"type": "unix-char", "source": "/dev/kvm", "path": "/dev/kvm"}
	for _, test := range []struct {
		name     string
		devices  []string
		selected string
		nested   bool
		inherit  bool
		info     string
		want     []string
	}{
		{name: "nested core device", devices: []string{"kvm"}, nested: true},
		// An earlier release attached kvm to every container yard; init detaches it.
		{name: "undeclared core device", devices: []string{"kvm"}, selected: "emulator",
			info: `device "kvm" is pending removal: yard init detaches the core /dev/kvm device kvm (only NESTED_E2E_VMS uses it); a profile's YARD_DEVICES=kvm keeps its own yx-dev-kvm`},
		{name: "inherited core device", devices: []string{"kvm"}, inherit: true,
			want: []string{`device "kvm" attaches /dev/kvm from an Incus profile`}},
		{name: "declared profile device", devices: []string{"yx-dev-kvm"}, selected: "emulator"},
		{name: "undeclared profile device", devices: []string{"yx-dev-kvm"}, selected: "plain",
			want: []string{`device "yx-dev-kvm" attaches /dev/kvm but no selected profile declares YARD_DEVICES=kvm`}},
		{name: "foreign devices", devices: []string{"zz-kvm", "host-kvm"}, selected: "emulator", want: []string{
			`device "host-kvm" attaches /dev/kvm outside its owners (NESTED_E2E_VMS or a profile's YARD_DEVICES=kvm)`,
			`device "zz-kvm" attaches /dev/kvm outside its owners (NESTED_E2E_VMS or a profile's YARD_DEVICES=kvm)`}},
		{name: "unreadable selection", devices: []string{"yx-dev-kvm"}, selected: "missing",
			want: []string{"read selected profile device declarations: "}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := testRuntime(t)
			for name, body := range map[string]string{"emulator": "YARD_DEVICES=\"${EMULATOR_DEVICES:-kvm}\"\n", "plain": "YARD_DEVICES=\"\"\n"} {
				if err := os.Mkdir(filepath.Join(runtime.RepositoryRoot, "config/profiles", name), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, filepath.Join(runtime.RepositoryRoot, "config/profiles", name, "profile.conf"), []byte(body), 0o600)
			}
			// An operator assignment never declares a device.
			runtime.Environment["YARD_DEVICES"] = "kvm"
			runtime.Environment["ENVIRONMENT_PROFILES"] = test.selected
			runtime.Yard.NestedE2EVMs = test.nested
			state := safeState()
			if test.nested {
				state.ProjectConfig["restricted.containers.interception"] = "allow"
				state.Instance.LocalConfig["security.syscalls.intercept.bpf"] = "true"
				state.Instance.LocalConfig["security.syscalls.intercept.bpf.devices"] = "true"
			}
			for _, name := range test.devices {
				state.Instance.Devices[name] = kvm
				if !test.inherit {
					state.Instance.LocalDevices[name] = kvm
				}
			}
			runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
				return state, true, nil
			}
			var stdout, stderr bytes.Buffer
			runtime.Stdout, runtime.Stderr = &stdout, &stderr
			_, failures, err := runtime.CheckSecurityFailures(context.Background(), true, false)
			if strings.Contains(stdout.String(), "[info]") != (test.info != "") || test.info != "" && !strings.Contains(stdout.String(), "  [info] "+test.info+"\n") {
				t.Fatalf("stdout=%q, want info %q", stdout.String(), test.info)
			}
			if len(test.want) == 0 {
				if err != nil || strings.Contains(stderr.String(), "[warn]") {
					t.Fatalf("unexpected failures %q (%q): %v", failures, stderr.String(), err)
				}
				return
			}
			if !errors.Is(err, ErrContract) || len(failures) != len(test.want) {
				t.Fatalf("failures=%q error=%v, want %q", failures, err, test.want)
			}
			for index, want := range test.want {
				if !strings.HasPrefix(failures[index], want) {
					t.Fatalf("failure %d = %q, want prefix %q", index, failures[index], want)
				}
			}
		})
	}
}

func TestSecurityRuntimeAcceptsNestedDevicePolicy(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Yard.NestedE2EVMs = true
	state := safeState()
	state.ProjectConfig["restricted.containers.interception"] = "allow"
	state.Instance.LocalConfig["security.syscalls.intercept.bpf"] = "true"
	state.Instance.LocalConfig["security.syscalls.intercept.bpf.devices"] = "true"
	state.Instance.Devices["vsock"] = map[string]string{"type": "unix-char", "source": "/dev/vsock"}
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return state, true, nil
	}
	if _, err := runtime.CheckSecurity(context.Background(), true, true); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityRuntimeWarnsForExplicitDiskOutsideHostBase(t *testing.T) {
	runtime := testRuntime(t)
	state := safeState()
	state.Instance.Devices["fixture"] = map[string]string{
		"type": "disk", "source": "/etc", "path": "/workspace",
	}
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return state, true, nil
	}
	var diagnostics bytes.Buffer
	runtime.Stderr = &diagnostics
	if _, err := runtime.CheckSecurity(context.Background(), true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diagnostics.String(), "encapsulation is reduced") {
		t.Fatalf("missing explicit-disk warning: %q", diagnostics.String())
	}
}

func TestSecurityRuntimeReportsForwardedSSHAgentBoundaryOnlyWhenEnabled(t *testing.T) {
	for _, test := range []struct {
		name    string
		enabled bool
		want    bool
	}{
		{name: "enabled", enabled: true, want: true},
		{name: "disabled", enabled: false, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := testRuntime(t)
			runtime.Yard.ForwardSSHAgent = test.enabled
			var diagnostics bytes.Buffer
			runtime.Stderr = &diagnostics
			if _, err := runtime.CheckSecurity(context.Background(), false, false); err != nil {
				t.Fatal(err)
			}
			warning := diagnostics.String()
			for _, expected := range []string{
				"SSH agent forwarding is enabled",
				"git push and other host access from inside the yard",
				"forwarded, write-enabled credential",
				"while the SSH session is active",
				"No private key is copied into the yard",
				"any process that can reach the forwarded agent can exercise it",
				"agent ask-rules are a UX safeguard, not a security boundary",
			} {
				if strings.Contains(warning, expected) != test.want {
					t.Fatalf("forwarding warning presence for %q = %v, want %v: %q",
						expected, strings.Contains(warning, expected), test.want, warning)
				}
			}
		})
	}
}

func TestSecurityRuntimeRequiresPrivateIdentityMode(t *testing.T) {
	for _, name := range []string{"age.txt", "age-pq.txt"} {
		t.Run(name, func(t *testing.T) {
			runtime := testRuntime(t)
			root := filepath.Join(testkit.TempDir(t), "keys")
			if err := os.MkdirAll(filepath.Join(root, "identity"), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(root, "identity", name), []byte("x"), 0o644)
			runtime.Environment["SUBYARD_KEYS_ROOT"] = root
			var diagnostics bytes.Buffer
			runtime.Stderr = &diagnostics
			_, err := runtime.CheckSecurity(context.Background(), false, true)
			if !errors.Is(err, ErrContract) || !strings.Contains(diagnostics.String(), "must not be accessible by group or others: "+filepath.Join(root, "identity", name)) {
				t.Fatalf("expected identity-mode failure, err=%v output=%q", err, diagnostics.String())
			}
		})
	}
}

func TestSecurityRuntimeSSHAgentStateIsOptionalAndReadOnly(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Yard.YardName = "test"
	runtime.Yard.Paths.DataHome = t.TempDir()
	runtime.Yard.Paths.OperatorHome = t.TempDir()
	var diagnostics bytes.Buffer
	runtime.Stderr = &diagnostics
	if _, err := runtime.CheckSecurity(context.Background(), false, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(diagnostics.String(), "Temporary SSH-agent") ||
		strings.Contains(diagnostics.String(), "SSH-agent access is granted") {
		t.Fatalf("missing state produced SSH-agent finding: %q", diagnostics.String())
	}
	if _, err := os.Stat(sshagentruntime.Directory(runtime.Yard.Paths.DataHome, runtime.Yard.YardName)); !os.IsNotExist(err) {
		t.Fatalf("security check created SSH-agent state: %v", err)
	}
}

func TestSecurityRuntimeReportsActiveSSHAgentAccess(t *testing.T) {
	runtime := securitySSHAgentFixture(t, "unlocked")
	var diagnostics bytes.Buffer
	runtime.Stderr = &diagnostics
	if _, err := runtime.CheckSecurity(context.Background(), false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diagnostics.String(), "Temporary SSH-agent access is granted to this yard") {
		t.Fatalf("active agent warning missing: %q", diagnostics.String())
	}
}

func TestSecurityRuntimeWarnsWhenSSHAgentStateCannotBeInspected(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Yard.YardName = "test"
	runtime.Yard.Paths.DataHome = testkit.TempDir(t)
	directory := sshagentruntime.Directory(runtime.Yard.Paths.DataHome, runtime.Yard.YardName)
	if err := os.MkdirAll(filepath.Dir(directory), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(directory, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	var diagnostics bytes.Buffer
	runtime.Stderr = &diagnostics
	if _, err := runtime.CheckSecurity(context.Background(), false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diagnostics.String(), "Temporary SSH-agent state could not be inspected") ||
		strings.Contains(diagnostics.String(), "access is granted") {
		t.Fatalf("inspection failure finding = %q", diagnostics.String())
	}
}

func securitySSHAgentFixture(t *testing.T, state string) Runtime {
	t.Helper()
	runtime := testRuntime(t)
	runtime.Yard.YardName = "test"
	runtime.Yard.Paths.DataHome = t.TempDir()
	directory := sshagentruntime.Directory(runtime.Yard.Paths.DataHome, runtime.Yard.YardName)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	listener, err := net.Listen("unix", filepath.Join(directory, "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		var request map[string]string
		_ = json.NewDecoder(connection).Decode(&request)
		_ = json.NewEncoder(connection).Encode(map[string]any{"status": map[string]any{
			"state": state, "expiresAt": time.Now().Add(time.Hour).UTC(), "remainingSeconds": 3600,
		}})
	}()
	return runtime
}

func TestSecurityRuntimeRejectsLedgerUnderHostBase(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Environment["SUBYARD_KEYS_ROOT"] = filepath.Join(runtime.Yard.Paths.HostBase, "keys")
	_, err := runtime.CheckSecurity(context.Background(), false, true)
	if !errors.Is(err, ErrContract) {
		t.Fatalf("expected ledger boundary failure, got %v", err)
	}
}

func testRuntime(t *testing.T) Runtime {
	t.Helper()
	root := t.TempDir()
	operator := t.TempDir()
	profiles := filepath.Join(root, "config", "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	return Runtime{SecurityContract: resource.SecurityContract{RepositoryRoot: root, Environment: map[string]string{"SUBYARD_SECURITY_SKIP_LIVE": "1"}, Yard: domain.Context{
		IncusProject: "subyard", YardInstanceName: "yard",
		Paths: domain.RuntimePaths{
			ConfigHome: filepath.Join(operator, "config-home"),
			HostBase:   filepath.Join(operator, "host"),
		},
	}}}
}

func safeState() ports.ReconcileState {
	return ports.ReconcileState{
		ProjectFound: true,
		ProjectConfig: map[string]string{
			"restricted":                         "true",
			"restricted.containers.privilege":    "unprivileged",
			"restricted.containers.interception": "block",
		},
		InstanceFound: true,
		Instance: ports.InstanceInfo{
			Config:       map[string]string{},
			LocalConfig:  map[string]string{},
			Devices:      map[string]map[string]string{},
			LocalDevices: map[string]map[string]string{},
		},
	}
}

func TestSecurityPublicIngressResolvesTransportAndHostPort(t *testing.T) {
	for _, test := range []struct{ protocol, declared, guest string }{
		{"tcp", "22", "22"}, {"tcp", "host-port", "42000"}, {"udp", "host-port", "42000"},
	} {
		t.Run(test.protocol+"/"+test.declared, func(t *testing.T) {
			contract := resource.ProxyContract{Profile: "sample", Resource: "relay", Device: "sample-relay", AdvertiseHostSetting: "SAMPLE_IPV4", HostPortSetting: "SAMPLE_PORT", OwnerInterfaceSetting: "SAMPLE_INTERFACE", Connect: test.protocol + ":guest:" + test.declared, AddressPolicy: resource.ProxyAddressPolicy("owner-ipv4-" + test.protocol), OwnershipMetadata: true}
			runtime := testRuntime(t)
			runtime.Yard.YardName, runtime.Yard.YardKind = "private", domain.YardVM
			runtime.Environment["ENVIRONMENT_PROFILES"] = "sample"
			runtime.Environment["SAMPLE_IPV4"], runtime.Environment["SAMPLE_PORT"], runtime.Environment["SAMPLE_INTERFACE"] = "10.20.30.40", "42000", "eth0"
			runtime.OwnerIPv4OnInterface = func(name, address string) bool { return name == "eth0" && address == "10.20.30.40" }
			device := map[string]string{"type": "proxy", "bind": "host", "nat": "true", "listen": test.protocol + ":10.20.30.40:42000", "connect": test.protocol + ":10.80.0.10:" + test.guest}
			marker := map[string]string{contract.OwnershipKey(): contract.OwnershipValue(device)}
			nic := map[string]string{"type": "nic", "ipv4.address": "10.80.0.10"}
			if err := runtime.checkOwnedPublicIngressProxy(contract.Device, device, marker, nic, device, contract); err != nil {
				t.Fatal(err)
			}
			device["connect"] = test.protocol + ":10.80.0.10:42002"
			marker[contract.OwnershipKey()] = contract.OwnershipValue(device)
			if err := runtime.checkOwnedPublicIngressProxy(contract.Device, device, marker, nic, device, contract); err == nil {
				t.Fatal("wrong resolved guest port accepted")
			}
		})
	}
}

func TestPreviewProxyAcceptsOnlyExactContainerAndVMRoutes(t *testing.T) {
	for _, kind := range []domain.YardKind{domain.YardContainer, domain.YardVM} {
		for _, host := range []string{"100.64.1.20", "192.168.1.20"} {
			t.Run(string(kind)+"/"+host, func(t *testing.T) {
				runtime := testRuntime(t)
				runtime.Yard.YardKind = kind
				runtime.Environment["WEB_PREVIEW_HOST_PORT"] = "32222"
				runtime.ResolveOwnerAddress = func(context.Context, string) (string, error) { return host, nil }
				guest := ""
				marker := "v1:" + host + ":32222"
				if kind == domain.YardVM {
					guest = "10.80.0.10"
					marker = "v2:" + host + ":32222:" + guest
				}
				device := previewroute.Device(host, "32222", guest)
				local := maps.Clone(device)
				config := map[string]string{previewroute.Key: marker}
				nic := map[string]string{"ipv4.address": guest}
				if err := runtime.checkPreviewProxy(context.Background(), device, local, config, nic); err != nil {
					t.Fatal(err)
				}
				if kind == domain.YardVM {
					nic["ipv4.address"] = "10.80.0.11"
					if err := runtime.checkPreviewProxy(context.Background(), device, local, config, nic); err == nil {
						t.Fatal("VM proxy accepted a different NIC pin")
					}
				}
			})
		}
	}
}

func TestPreviewSecurityKeepsActiveOwnedAddressWhenDiscoveryChanges(t *testing.T) {
	active, err := activeIPv4Addresses()
	if err != nil {
		t.Fatal(err)
	}
	host := ""
	for address := range active {
		parsed, err := netip.ParseAddr(address)
		if err == nil && parsed.IsPrivate() && previewroute.Address(address) {
			host = address
			break
		}
	}
	if host == "" {
		t.Skip("native active private interface unavailable; synthetic address guards run separately")
	}
	bin := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(bin, "tailscale"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	ip := filepath.Join(bin, "ip")
	testkit.WriteFile(t, ip, []byte("#!/bin/sh\nprintf '[{\"prefsrc\":\""+host+"\"}]\\n'\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	runtime := testRuntime(t)
	runtime.Yard.YardKind = domain.YardContainer
	runtime.Environment["WEB_PREVIEW_HOST_PORT"] = "32222"
	device := previewroute.Device(host, "32222")
	local := maps.Clone(device)
	config := map[string]string{previewroute.Key: "v1:" + host + ":32222"}
	if previewroute.Host(context.Background()) != host {
		t.Fatal("initial discovery did not select the native active address")
	}
	if err := runtime.checkPreviewProxy(context.Background(), device, local, config, nil); err != nil {
		t.Fatal(err)
	}
	// Discovery now falls back, while the real UP interface and exact owned
	// listener stay unchanged. Security must validate that listener, not reselect.
	testkit.WriteFile(t, ip, []byte("#!/bin/sh\nprintf '[]\\n'\n"), 0o755)
	if previewroute.Host(context.Background()) != "127.0.0.1" {
		t.Fatal("fixture did not change preferred discovery")
	}
	if err := runtime.checkPreviewProxy(context.Background(), device, local, config, nil); err != nil {
		t.Fatalf("active owned address rejected after discovery change: %v", err)
	}
	if !maps.Equal(device, local) || config[previewroute.Key] != "v1:"+host+":32222" {
		t.Fatal("security changed exact owned listener or receipt")
	}
}

func TestSelectPreviewOwnerAddressRequiresExactPermittedActiveBinding(t *testing.T) {
	// Availability contains multiple valid addresses and inadmissible addresses.
	// The durable requested endpoint decides identity; availability alone cannot
	// authorize public, wildcard, loopback, link-local or noncanonical bindings.
	active := map[string]struct{}{
		"10.20.30.40": {}, "100.101.102.103": {}, "100.101.102.104": {},
		"203.0.113.1": {}, "169.254.1.2": {}, "0.0.0.0": {}, "127.0.0.1": {},
		"::1": {}, "10.020.30.40": {},
	}
	for _, host := range []string{"10.20.30.40", "100.101.102.103", "100.101.102.104"} {
		t.Run(host, func(t *testing.T) {
			actual, err := selectPreviewOwnerAddress(host, active)
			if err != nil || actual != host {
				t.Fatalf("exact active binding: address=%q err=%v", actual, err)
			}
		})
	}
	for _, host := range []string{"10.20.30.41", "100.101.102.105", "203.0.113.1", "169.254.1.2", "0.0.0.0", "127.0.0.1", "::1", "10.020.30.40"} {
		t.Run(host, func(t *testing.T) {
			if _, err := selectPreviewOwnerAddress(host, active); err == nil {
				t.Fatal("inactive or impermissible requested binding accepted")
			}
		})
	}
	if _, err := selectPreviewOwnerAddress("10.20.30.40", nil); err == nil {
		t.Fatal("unavailable address inventory accepted")
	}
}

func TestDefaultPreviewSecurityRejectsInactiveOwnedAddress(t *testing.T) {
	active, err := activeIPv4Addresses()
	if err != nil {
		t.Fatal(err)
	}
	host := ""
	for _, candidate := range []string{"10.254.255.254", "192.168.254.254", "100.127.255.254"} {
		if _, present := active[candidate]; !present {
			host = candidate
			break
		}
	}
	if host == "" {
		t.Fatal("fixture cannot select an inactive address")
	}
	runtime := testRuntime(t)
	runtime.Yard.YardKind = domain.YardContainer
	runtime.Environment["WEB_PREVIEW_HOST_PORT"] = "32222"
	device := previewroute.Device(host, "32222")
	config := map[string]string{previewroute.Key: "v1:" + host + ":32222"}
	if err := runtime.checkPreviewProxy(context.Background(), device, maps.Clone(device), config, nil); err == nil {
		t.Fatal("default security resolver accepted an inactive exposed preview")
	}
}

func TestRemovedDashboardRetainsExactRouteGuard(t *testing.T) {
	for _, policy := range []string{"guard", "remove"} {
		root := testkit.TempDir(t)
		if err := os.MkdirAll(filepath.Join(root, "config"), 0755); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(root, "config/retired-components.json"), []byte(`{"schema_version":1,"components":[{"kind":"integration","id":"old-tool","route":{"marker_key":"user.subyard.old_proxy","device_name":"old-dashboard","guest_port":8080,"`+policy+`":true}}]}`), 0644)
		runtime := Runtime{SecurityContract: resource.SecurityContract{RepositoryRoot: root}}
		definition := runtime.integrationProxy("old-dashboard")
		if definition == nil {
			t.Fatal("retired cleanup ownership missing")
		}
		device := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:8080"}
		metadata := map[string]string{"user.subyard.old_proxy": "v2:pending:100.101.102.103:22222"}
		if err := runtime.checkIntegrationProxy(context.Background(), *definition, device, metadata); err != nil {
			t.Fatal(err)
		}
		device["connect"] = "tcp:127.0.0.1:3000"
		if err := runtime.checkIntegrationProxy(context.Background(), *definition, device, metadata); err == nil {
			t.Fatal("foreign retired route was accepted")
		}
	}
}

func TestResourceProxyMissingOwnerMetadataIsVerdict(t *testing.T) {
	contract := resource.ProxyContract{Profile: "sample", Resource: "relay", Device: "sample-relay", AdvertiseHostSetting: "SAMPLE_HOST", HostPortSetting: "SAMPLE_PORT", Connect: "tcp:127.0.0.1:9119", AddressPolicy: resource.ProxyAddressLoopbackOrTailscale, OwnershipMetadata: true, Withdraw: "relay down"}
	device := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:127.0.0.1:3111", "connect": contract.Connect}
	runtime := Runtime{SecurityContract: resource.SecurityContract{Yard: domain.Context{YardName: "fixture"}, Environment: map[string]string{"SAMPLE_HOST": "127.0.0.1", "SAMPLE_PORT": "3111"}}}
	err := runtime.CheckResourceProxy(context.Background(), contract, ports.InstanceInfo{Config: map[string]string{}, Devices: map[string]map[string]string{contract.Device: device}, LocalDevices: map[string]map[string]string{contract.Device: device}})
	var refusal interface {
		MigrationRefusal() bool
		ActivationDiagnostic() (string, string)
	}
	if err == nil || !strings.Contains(err.Error(), "missing matching owner-side resource metadata") ||
		!strings.Contains(err.Error(), "run yard -Y fixture relay down") || !errors.As(err, &refusal) || !refusal.MigrationRefusal() {
		t.Fatalf("missing metadata became a dependency: %v", err)
	}
	message, _ := refusal.ActivationDiagnostic()
	if !strings.Contains(message, "sample-relay") || !strings.Contains(message, "missing matching owner-side resource metadata") {
		t.Fatalf("missing resource identity/reason: %q", message)
	}
}

func TestSecurityRuntimeReportsNetworkFindingsWhenLiveStateFails(t *testing.T) {
	runtime := testRuntime(t)
	var stderr bytes.Buffer
	runtime.Stderr = &stderr
	runtime.Network = func(context.Context) ([]string, []string) {
		return []string{"yard network policy is not converged"}, []string{"isolation is off"}
	}
	failure := errors.New("incus unavailable")
	runtime.State = func(context.Context, Runtime) (ports.ReconcileState, bool, error) {
		return ports.ReconcileState{}, false, failure
	}
	// The read error is no contract failure: readiness callers return it.
	if _, err := runtime.CheckSecurity(context.Background(), true, true); !errors.Is(err, failure) || errors.Is(err, ErrContract) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"[fail] yard network policy is not converged"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stderr.String())
		}
	}
}

// Without Incus the check is static-only: it skips the network audit, which
// reads Incus, and passes.
func TestSecurityRuntimeSkipsNetworkFindingsWithoutIncus(t *testing.T) {
	for _, skip := range []bool{true, false} {
		runtime := testRuntime(t)
		runtime.Stdout, runtime.Stderr = io.Discard, io.Discard
		if skip {
			// The skip flag holds even with a client that would answer.
			runtime.Incus = &testkit.Incus{}
		} else {
			delete(runtime.Environment, "SUBYARD_SECURITY_SKIP_LIVE")
		}
		audited := false
		runtime.Network = func(context.Context) ([]string, []string) {
			audited = true
			return []string{"yard network policy could not be read: incus unavailable"}, nil
		}
		mode, err := runtime.CheckSecurity(context.Background(), false, true)
		if err != nil || mode != "static-only" || audited {
			t.Fatalf("skip=%t: mode=%q err=%v audited=%t", skip, mode, err, audited)
		}
	}
}

// An Incus server that answers without the yard's project still holds the
// host network policy: the audit runs.
func TestSecurityRuntimeAuditsTheNetworkWithoutTheYardProject(t *testing.T) {
	runtime := testRuntime(t)
	runtime.Stdout, runtime.Stderr = io.Discard, io.Discard
	delete(runtime.Environment, "SUBYARD_SECURITY_SKIP_LIVE")
	runtime.Incus = &testkit.Incus{}
	audited := false
	runtime.Network = func(context.Context) ([]string, []string) {
		audited = true
		return []string{"yard network policy could not be read"}, nil
	}
	if _, err := runtime.CheckSecurity(context.Background(), false, true); !errors.Is(err, ErrContract) || !audited {
		t.Fatalf("err=%v audited=%t", err, audited)
	}
}

// Only a failed connection makes the check static-only. A server that
// answered but failed validation is a failed live read, and the network
// audit still runs.
func TestSecurityRuntimeTreatsOnlyAFailedConnectionAsUnreachable(t *testing.T) {
	for _, test := range []struct {
		name        string
		err         error
		unreachable bool
	}{
		{"absent socket", fmt.Errorf("connect to Incus: %w", os.ErrNotExist), true},
		{"refused dial", fmt.Errorf("get server: %w", &net.OpError{Op: "dial", Net: "unix", Err: errors.New("connection refused")}), true},
		{"access denied", fmt.Errorf("connect to Incus: %w", domain.ErrIncusAccessDenied), true},
		{"busy server", fmt.Errorf("get server: %w", ports.ErrIncusUnavailable), false},
		{"missing extension", errors.New(`Incus server is missing required API extension "projects"`), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := testRuntime(t)
			runtime.Stdout, runtime.Stderr = io.Discard, io.Discard
			delete(runtime.Environment, "SUBYARD_SECURITY_SKIP_LIVE")
			runtime.Incus = &testkit.Incus{Err: test.err}
			audited := false
			runtime.Network = func(context.Context) ([]string, []string) { audited = true; return nil, nil }
			mode, err := runtime.CheckSecurity(context.Background(), false, true)
			if test.unreachable && (err != nil || mode != "static-only" || audited) ||
				!test.unreachable && (!errors.Is(err, test.err) || mode != "FAIL" || !audited) {
				t.Fatalf("mode=%q err=%v audited=%t", mode, err, audited)
			}
		})
	}
}

// The missing-project warning claims the network check only when it ran.
func TestSecurityRuntimeMissingProjectNamesOnlyChecksThatRan(t *testing.T) {
	for _, network := range []bool{false, true} {
		runtime := testRuntime(t)
		var stdout bytes.Buffer
		runtime.Stdout, runtime.Stderr = &stdout, &stdout
		delete(runtime.Environment, "SUBYARD_SECURITY_SKIP_LIVE")
		runtime.Incus = &testkit.Incus{}
		if network {
			runtime.Network = func(context.Context) ([]string, []string) { return nil, nil }
		}
		if _, err := runtime.CheckSecurity(context.Background(), false, false); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), `live Incus project "subyard" not found`) ||
			strings.Contains(stdout.String(), "host network policy was checked") != network {
			t.Fatalf("network=%t: %q", network, stdout.String())
		}
	}
}
