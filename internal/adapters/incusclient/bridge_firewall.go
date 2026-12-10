package incusclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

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

// HostBridge reads the selected managed bridge's state and configuration
// independently of pools and yards.
func (client *Client) HostBridge(ctx context.Context, name string) (string, map[string]string, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return "", nil, err
	}
	network, _, err := server.UseProject(api.ProjectDefaultName).GetNetwork(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, normalizeError("inspect host bridge", err)
	}
	return network.Status, managedBridgeConfig(network), nil
}

// AssessBridgeFirewall decides a nested host's bridge with the Incus IPv4
// filter on. Init converts a bridge that this installation owns and that keeps
// routing on. Another bridge stays as it is while Incus reports it Created; an
// unusable one is a refusal with the manual repair.
func AssessBridgeFirewall(name, status string, config map[string]string, expected ports.InstallationResourceOwner) (bool, error) {
	if util.IsNoneOrEmpty(config["ipv4.address"]) || util.IsFalse(config["ipv4.firewall"]) {
		return false, nil
	}
	owner, err := installationResourceOwner(config)
	owned := err == nil && owner != nil && owner.Context != nil && owner.Context.IncusBridge == name &&
		expected.UID != "" && expected.DataHome != "" && expected.ConfigHome != "" &&
		owner.UID == expected.UID && owner.DataHome == expected.DataHome && owner.ConfigHome == expected.ConfigHome
	routing := !util.IsFalse(config["ipv4.routing"])
	if owned && routing {
		return true, nil
	}
	if status == api.NetworkStatusCreated {
		return false, nil
	}
	reasons := []string{}
	if !owned {
		reasons = append(reasons, "it has no matching Subyard installation ownership")
	}
	set := "ipv4.firewall=false"
	if !routing {
		reasons = append(reasons, "it turns ipv4.routing off")
		set = "ipv4.routing=true " + set
	}
	return false, fmt.Errorf("bridge %q is not usable (Incus state %q): inside a user namespace the kernel may refuse the "+
		"rules of its Incus IPv4 filter, and init does not change it because %s; after reviewing the bridge's other "+
		"users, run 'incus network set local:%s %s' (ipv4.routing must stay on without the filter), then rerun init",
		name, status, strings.Join(reasons, " and "), name, set)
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
	convert, err := AssessBridgeFirewall(name, bridge.Status, config, owner)
	if err != nil {
		return err
	}
	if convert {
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
