package incusclient

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/lxc/incus/v7/shared/api"
)

func bridgeIncusFixture(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	socket := filepath.Join(testkit.SocketDir(t), "incus.socket")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1.0/networks/incusbr0" || r.URL.Query().Get("project") != api.ProjectDefaultName {
			t.Errorf("unexpected network target %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handler(w, r)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return New(socket)
}

func ownedBridge(t *testing.T) (api.Network, ports.InstallationResourceOwner) {
	t.Helper()
	owner := ports.InstallationResourceOwner{UID: "1000", DataHome: "/fixture/data", ConfigHome: "/fixture/config"}
	ctx := domain.Context{
		AccessKind: domain.AccessLocal, YardKind: domain.YardContainer, YardName: "default",
		YardInstanceName: "yard", IncusProject: "subyard", IncusBridge: "incusbr0",
		DevUser: "dev", ShiftMode: "shift", SSHHost: "yard", SSHPort: 2222,
		Paths: domain.RuntimePaths{DataHome: owner.DataHome, ConfigHome: owner.ConfigHome, HostBase: "/fixture/host"},
	}
	raw, err := json.Marshal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return api.Network{
		Name: "incusbr0", Managed: true, Type: "bridge", Status: api.NetworkStatusCreated,
		NetworkPut: api.NetworkPut{Config: map[string]string{
			"ipv4.address": "10.12.0.1/24", "ipv4.nat": "true", "ipv4.dhcp": "true",
			"user.subyard.operator_uid": owner.UID, "user.subyard.data_home": owner.DataHome,
			"user.subyard.config_home": owner.ConfigHome, "user.subyard.context": string(raw),
		}},
	}, owner
}

func TestReconcileBridgeFirewallGuardsTheObservedNetwork(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		configure   func(*api.Network)
		noETag      bool
		routingRace bool
		wantPut     bool
		wantErrors  []string
	}{
		{name: "owned", wantPut: true},
		{name: "foreign without markers", configure: func(bridge *api.Network) {
			bridge.Config = map[string]string{"ipv4.address": "10.12.0.1/24", "ipv4.routing": "NO"}
		}, wantErrors: []string{"no matching Subyard installation ownership", "turns ipv4.routing off"}},
		{name: "foreign with other owner", configure: func(bridge *api.Network) {
			bridge.Config["user.subyard.operator_uid"] = "9000"
		}, wantErrors: []string{"no matching Subyard installation ownership"}},
		{name: "owned with routing disabled", configure: func(bridge *api.Network) {
			bridge.Config["ipv4.routing"] = "OFF"
		}, wantErrors: []string{"turns ipv4.routing off"}},
		{name: "missing ETag", noETag: true, wantErrors: []string{"did not supply an ETag"}},
		{name: "simultaneous routing change", routingRace: true, wantPut: true, wantErrors: []string{"changed during IPv4 filter reconciliation"}},
		{name: "foreign bridge already compatible", configure: func(bridge *api.Network) {
			bridge.Config = map[string]string{"ipv4.address": "10.12.0.1/24", "ipv4.firewall": "false"}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			bridge, owner := ownedBridge(t)
			if scenario.configure != nil {
				scenario.configure(&bridge)
			}
			var puts atomic.Int32
			client := bridgeIncusFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					if !scenario.noETag {
						w.Header().Set("ETag", "\"observed\"")
					}
					writeNetworkIncusSync(w, bridge)
				case http.MethodPut:
					puts.Add(1)
					var update api.NetworkPut
					if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
						t.Error(err)
					}
					if r.Header.Get("If-Match") != "\"observed\"" || update.Config["ipv4.firewall"] != "false" ||
						update.Config["ipv4.nat"] != "true" || update.Config["ipv4.dhcp"] != "true" {
						t.Error("IPv4 filter update did not bind the guarded ETag and preserve NAT and DHCP")
					}
					if scenario.routingRace {
						// The daemon's current ETag now describes a routing-disabled bridge.
						if r.Header.Get("If-Match") == "\"observed\"" {
							writeNetworkIncusError(w, http.StatusPreconditionFailed, "ETag mismatch")
							return
						}
						t.Error("a concurrent routing change was accepted")
					}
					writeNetworkIncusSync(w, nil)
				default:
					t.Errorf("unexpected request %s", r.Method)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			err := client.ReconcileBridgeFirewall(context.Background(), bridge.Name, owner)
			if len(scenario.wantErrors) == 0 && err != nil {
				t.Fatal(err)
			}
			for _, message := range scenario.wantErrors {
				if err == nil || !strings.Contains(err.Error(), message) {
					t.Errorf("missing refusal %q in %v", message, err)
				}
			}
			if got := puts.Load(); got > 1 || (got == 1) != scenario.wantPut {
				t.Errorf("got %d updates, want one: %t", got, scenario.wantPut)
			}
		})
	}
}

func TestReconcileBridgeFirewallBoundsAStalledPoll(t *testing.T) {
	bridge, owner := ownedBridge(t)
	bridge.Status = api.NetworkStatusUnavailable
	bridge.Config["ipv4.firewall"] = "false"
	var reads atomic.Int32
	client := bridgeIncusFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected mutation %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if reads.Add(1) == 1 {
			writeNetworkIncusSync(w, bridge)
			return
		}
		// Hold the connection open until the caller's poll deadline cancels it.
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
			t.Error("stalled bridge poll did not honor the deadline")
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := client.ReconcileBridgeFirewall(ctx, bridge.Name, owner)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), `last observed state "Unavailable"`) || reads.Load() != 2 {
		t.Fatalf("stalled poll returned %v after %d reads", err, reads.Load())
	}
}
