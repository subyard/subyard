package incusclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/operatoraccess"
	"github.com/Subyard/Subyard/internal/ports"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
)

func managedBridgeConfig(network *api.Network) map[string]string {
	if network.Managed && network.Type == "bridge" {
		return network.Config
	}
	return nil
}

// HostBridgeConfig reads the selected managed bridge independently of pools and yards.
func (client *Client) HostBridgeConfig(ctx context.Context, name string) (map[string]string, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return nil, err
	}
	network, _, err := server.UseProject(api.ProjectDefaultName).GetNetwork(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, normalizeError("inspect host bridge", err)
	}
	return managedBridgeConfig(network), nil
}

// BridgeFirewallRefusals protects the same conversion during native preflight and apply.
func BridgeFirewallRefusals(name string, config map[string]string, expected ports.InstallationResourceOwner) error {
	if util.IsNoneOrEmpty(config["ipv4.address"]) || util.IsFalse(config["ipv4.firewall"]) {
		return nil
	}
	var ownership, routing error
	owner, err := installationResourceOwner(config)
	if err != nil || owner == nil || owner.Context == nil || owner.Context.IncusBridge != name ||
		expected.UID == "" || expected.DataHome == "" || expected.ConfigHome == "" ||
		owner.UID != expected.UID || owner.DataHome != expected.DataHome || owner.ConfigHome != expected.ConfigHome {
		ownership = fmt.Errorf("bridge %q has no matching Subyard installation ownership; ask its operator to review the IPv4 filter", name)
	}
	if util.IsFalse(config["ipv4.routing"]) {
		routing = fmt.Errorf("bridge %q turns ipv4.routing off and needs the Incus bridge filter; ask its operator to review routing", name)
	}
	return domain.CollectRefusals(ownership, routing)
}

// ReconcileBridgeFirewall uses the ETag from the guarded read for the update.
func (client *Client) ReconcileBridgeFirewall(ctx context.Context, name string, owner ports.InstallationResourceOwner) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	server, err := client.connect(ctx, true)
	if err != nil {
		return err
	}
	server = server.UseProject(api.ProjectDefaultName)
	bridge, etag, err := server.GetNetwork(name)
	if err != nil {
		return normalizeError("inspect host bridge", err)
	}
	config := managedBridgeConfig(bridge)
	if util.IsNoneOrEmpty(config["ipv4.address"]) {
		return nil
	}
	if !util.IsFalse(config["ipv4.firewall"]) {
		if err := BridgeFirewallRefusals(name, config, owner); err != nil {
			return err
		}
		if etag == "" {
			return fmt.Errorf("bridge %q did not supply an ETag for a guarded update", name)
		}
		update := bridge.Writable()
		update.Config["ipv4.firewall"] = "false"
		if err := server.UpdateNetwork(name, update, etag); err != nil {
			if api.StatusErrorCheck(err, http.StatusPreconditionFailed) {
				return fmt.Errorf("bridge %q changed during IPv4 filter reconciliation; rerun init for a fresh assessment", name)
			}
			return normalizeError("update host bridge filter", err)
		}
	} else if bridge.Status == api.NetworkStatusCreated {
		return nil
	}
	return waitForHostBridge(ctx, server, name, bridge.Status)
}

func waitForHostBridge(ctx context.Context, server incus.InstanceServer, name, lastState string) error {
	// Incus retries networks that failed to start. Every request shares the
	// remaining deadline and the failure preserves the latest known state.
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	started := time.Now()
	for ctx.Err() == nil {
		bridge, _, err := server.GetNetwork(name)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			return normalizeError(fmt.Sprintf("inspect bridge %q (last observed state %q)", name, lastState), err)
		}
		lastState = bridge.Status
		switch lastState {
		case api.NetworkStatusCreated:
			return nil
		case api.NetworkStatusUnavailable:
		default:
			return fmt.Errorf("bridge %q did not reach Created (last observed state %q)", name, lastState)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return fmt.Errorf("bridge %q did not reach Created after %s (last observed state %q): %w", name, time.Since(started).Round(time.Millisecond), lastState, ctx.Err())
}

// ReconcileLocalBridgeFirewall is the prepared installer's default-socket entry point.
func ReconcileLocalBridgeFirewall(ctx context.Context, name string, owner ports.InstallationResourceOwner) error {
	client := New("")
	if !client.DefaultLocalEndpoint() || os.Getenv("SUBYARD_INCUS_SOCKET") != "" {
		return errors.New("bridge firewall reconciliation requires the default local Incus endpoint")
	}
	if _, err := operatoraccess.ApprovedActor(owner.UID); err != nil {
		return err
	}
	return client.ReconcileBridgeFirewall(ctx, name, owner)
}
