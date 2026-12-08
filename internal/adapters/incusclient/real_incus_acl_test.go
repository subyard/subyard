//go:build realincus

package incusclient

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// TestRealIncusNetworkACLContract asserts on real Incus the network ACL rules
// the canonical host network fake (yardnetwork/yardnetworktest) enforces, for
// a container in a restricted project whose own default profile carries the
// NIC, like a yard: an ACL the NIC references can be neither updated, while
// the yard is stopped or running, nor deleted; once the NIC drops the
// reference, the stopped yard's ACL updates.
func TestRealIncusNetworkACLContract(t *testing.T) {
	socket := os.Getenv("SUBYARD_REAL_INCUS_SOCKET")
	project := os.Getenv("SUBYARD_REAL_INCUS_ACL_PROJECT")
	instance := os.Getenv("SUBYARD_REAL_INCUS_ACL_INSTANCE")
	marker := os.Getenv("SUBYARD_REAL_INCUS_ACL_MARKER")
	if socket == "" || project == "" || instance == "" || marker == "" {
		t.Skip("set SUBYARD_REAL_INCUS_SOCKET, SUBYARD_REAL_INCUS_ACL_PROJECT, SUBYARD_REAL_INCUS_ACL_INSTANCE and SUBYARD_REAL_INCUS_ACL_MARKER")
	}
	if !filepath.IsAbs(socket) || !domain.SafeName(project) || !domain.SafeName(instance) {
		t.Fatal("real Incus ACL contract inputs are invalid")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := New(socket, "projects")
	yard := yardnetwork.Yard{Name: instance, Project: project, Instance: instance, Network: "incusbr0"}
	observe := func() yardnetwork.ObservedYard {
		t.Helper()
		snapshot, err := client.InspectNetwork(ctx, []yardnetwork.Yard{yard})
		if err != nil || len(snapshot.Yards) != 1 {
			t.Fatalf("inspect network: %d yards, %v", len(snapshot.Yards), err)
		}
		return snapshot.Yards[0]
	}
	power := func(action string) {
		t.Helper()
		if action == "stop" {
			// Incus reports Running before the guest can handle graceful shutdown.
			bootCtx, cancel := context.WithTimeout(ctx, 95*time.Second)
			defer cancel()
			result, err := client.Exec(bootCtx, project, instance, ports.InstanceExecRequest{
				Command: []string{"sh", "-c", `
					for attempt in $(seq 30); do
						state=$(timeout 1 systemctl is-system-running 2>&1) || :
						case "$state" in running|degraded) exit 0 ;; esac
						sleep 2
					done
					printf '%s\n' "$state" >&2
					exit 1
				`},
			})
			if err != nil || result.ExitCode != 0 {
				t.Fatalf("ACL fixture boot readiness: state=%q stderr=%q exit=%d: %v",
					result.Stdout, result.Stderr, result.ExitCode, err)
			}
		}
		if err := client.NetworkPower(ctx, yard, action); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}
	reference := func(acl string) {
		t.Helper()
		observed := observe()
		nic := maps.Clone(observed.ProfileDevices["eth0"])
		if acl == "" {
			delete(nic, "security.acls")
		} else {
			nic["security.acls"] = acl
		}
		if err := client.WriteProfileNIC(ctx, observed, nic); err != nil {
			t.Fatalf("set the NIC's ACL reference to %q: %v", acl, err)
		}
	}
	relabel := func(label string) error {
		acl := observe().ACL
		acl.Config = maps.Clone(acl.Config)
		acl.Config["user.subyard.yard"] = label
		return client.WriteNetworkACL(ctx, acl)
	}

	name := yardnetwork.ACLName(yard)
	if err := client.WriteNetworkACL(ctx, yardnetwork.ACL{Name: name, Config: map[string]string{
		"user.subyard.managed": "true", "user.subyard.yard": instance, "user.subyard.p0": marker,
	}}); err != nil {
		t.Fatalf("create ACL: %v", err)
	}
	power("stop")
	reference(name)
	if err := relabel("stopped-referenced"); err == nil {
		t.Error("Incus updated an ACL a stopped yard's NIC references")
	}
	power("start")
	waitForACLGuestBoot(t, ctx, client, project, instance)
	if err := relabel("running-referenced"); err == nil {
		t.Error("Incus updated an ACL a running yard's NIC references")
	}
	if err := client.DeleteNetworkACL(ctx, observe().ACL); err == nil {
		t.Fatal("Incus deleted an ACL a NIC references")
	}
	power("stop")
	reference("")
	if err := relabel("stopped-detached"); err != nil {
		t.Errorf("Incus refused an ACL no NIC references: %v", err)
	}
	if label := observe().ACL.Config["user.subyard.yard"]; label != "stopped-detached" {
		t.Errorf("ACL label = %q", label)
	}
	if err := client.DeleteNetworkACL(ctx, observe().ACL); err != nil {
		t.Errorf("delete ACL: %v", err)
	}
}

func waitForACLGuestBoot(t *testing.T, ctx context.Context, client *Client, project, instance string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		result, err := client.Exec(ctx, project, instance, ports.InstanceExecRequest{
			Command: []string{"timeout", "5", "systemctl", "is-system-running", "--wait"},
		})
		state := strings.TrimSpace(string(result.Stdout))
		if (state == "running" && err == nil) || (state == "degraded" && result.ExitCode == 1) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for %s to finish booting: %v (last systemd state: %q, exec error: %v)",
				instance, ctx.Err(), state, err)
		case <-ticker.C:
		}
	}
}
