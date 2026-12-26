package amnezia_test

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/securityruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/resource"
)

// A yard registration exactly as `init --profile amnezia` of the published 0.38.0
// wrote it, before the preset gained RESOURCE_XRAY_PORT. 0.39.0 left registrations
// unchanged, so the same input also stands for a yard already updated to 0.39.0.
const publishedRegistration = "testdata/v0.38.0-yard.env"

func upgradeRegisteredSettings(t *testing.T, configHome string, loaded config.Loaded) {
	t.Helper()
	plan, err := loaded.Catalog.PlanRenamedSettings(configHome)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(configHome); err != nil {
		t.Fatal(err)
	}
}

func TestAmneziaYardFromPublishedReleaseKeepsItsRoutes(t *testing.T) {
	published, err := os.ReadFile(publishedRegistration)
	if err != nil {
		t.Fatal(err)
	}
	customPort := func(registration string) string {
		return strings.Replace(registration, "RESOURCE_VPN_PORT=51820\n", "RESOURCE_VPN_PORT=51821\n", 1)
	}
	for name, test := range map[string]struct {
		registration func(string) string
		port, xray   string
		closed       bool
	}{
		"default-port-open":  {registration: func(string) string { return amneziaOperatorEndpoint(string(published)) }, port: "51820"},
		"custom-port-open":   {registration: func(string) string { return customPort(amneziaOperatorEndpoint(string(published))) }, port: "51821"},
		"custom-port-closed": {registration: func(string) string { return customPort(amneziaOperatorEndpoint(string(published))) }, port: "51821", closed: true},
		"explicit-awg-port-kept": {registration: func(string) string {
			return amneziaOperatorEndpoint(string(published)) + "RESOURCE_AWG_PORT=51822\n"
		}, port: "51822"},
		"explicit-xray-port-kept": {registration: func(string) string {
			return amneziaOperatorEndpoint(string(published)) + "RESOURCE_XRAY_PORT=8443\n"
		}, port: "51820", xray: "8443"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, native, registration := amneziaAdoptionFixture(t, test.registration)
			configHome := filepath.Dir(filepath.Dir(filepath.Dir(registration)))
			root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
			if err != nil {
				t.Fatal(err)
			}
			options := config.LoadOptions{RepositoryRoot: root, OperatorHome: filepath.Dir(configHome), YardName: "vpn", Environment: map[string]string{"SUBYARD_CONFIG_HOME": configHome}}
			load := func() config.Loaded {
				loaded, err := config.Load(options)
				if err != nil {
					t.Fatal(err)
				}
				return loaded
			}
			registry, err := resource.Load(root)
			if err != nil {
				t.Fatal(err)
			}
			var contract resource.ProxyContract
			for _, candidate := range registry.ProxyContracts([]string{"amnezia"}) {
				if candidate.Device == "amnezia-vpn" {
					contract = candidate
				}
			}
			instance := native.Reconcile.Instance
			if test.closed {
				delete(instance.Devices, contract.Device)
				delete(instance.LocalDevices, contract.Device)
			} else {
				route := map[string]string{"type": "proxy", "bind": "host", "nat": "true", "listen": "udp:" + adoptionPublicIPv4 + ":" + test.port, "connect": "udp:" + adoptionGuestIPv4 + ":" + test.port}
				instance.Devices[contract.Device], instance.LocalDevices[contract.Device] = route, route
				instance.Config[contract.OwnershipKey()], instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(route), contract.OwnershipValue(route)
			}

			upgradeRegisteredSettings(t, configHome, load())
			loaded := load()
			if loaded.Environment["RESOURCE_AWG_PORT"] != test.port {
				t.Fatalf("upgraded AmneziaWG port: %q", loaded.Environment["RESOURCE_AWG_PORT"])
			}
			if xray := cmp.Or(test.xray, "443"); loaded.Environment["RESOURCE_XRAY_PORT"] != xray {
				t.Fatalf("upgraded Xray port: %q, want %s", loaded.Environment["RESOURCE_XRAY_PORT"], xray)
			}
			if !test.closed {
				security := securityruntime.Runtime{SecurityContract: resource.SecurityContract{Environment: loaded.Environment, Yard: loaded.Context}, OwnerIPv4OnInterface: func(string, string) bool { return true }}
				if err := security.CheckResourceProxy(context.Background(), contract, instance); err != nil {
					t.Fatalf("open route refused after the update: %v", err)
				}
			}
			before, err := os.ReadFile(registration)
			if err != nil {
				t.Fatal(err)
			}
			upgradeRegisteredSettings(t, configHome, loaded)
			if after, _ := os.ReadFile(registration); string(after) != string(before) || !strings.Contains(string(after), "RESOURCE_VPN_PORT=") {
				t.Fatalf("repeated update changed the registration or dropped the rollback value:\n%s", after)
			}
		})
	}
}
