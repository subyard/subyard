package cli

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// renameNetworkHost stores one network policy and the isolation ACL of yard
// vpn for a yard rename.
type renameNetworkHost struct {
	yardnetwork.Host
	stored    yardnetwork.StoredPolicy
	label     string
	status    string
	writes    int
	aclWrites int
	// nic is the yard's eth0 profile device; nil leaves it unobserved.
	nic map[string]string
}

func (h *renameNetworkHost) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return h.stored, nil
}

func (h *renameNetworkHost) InspectNetwork(_ context.Context, yards []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	var snapshot yardnetwork.Snapshot
	for _, yard := range yards {
		observed := yardnetwork.ObservedYard{Yard: yard, InstanceFound: true}
		observed.InstanceInfo.Status = h.status
		if h.nic != nil {
			observed.ProfileFound, observed.ProfileETag = true, "profile"
			observed.ProfileDevices = map[string]map[string]string{"eth0": maps.Clone(h.nic)}
		}
		observed.ACL = yardnetwork.ACL{Name: yardnetwork.ACLName(yard), Exists: true, ETag: "acl",
			Config: map[string]string{"user.subyard.managed": "true", "user.subyard.yard": h.label}}
		snapshot.Yards = append(snapshot.Yards, observed)
	}
	return snapshot, nil
}

func (h *renameNetworkHost) WriteNetworkACL(_ context.Context, acl yardnetwork.ACL) error {
	// Incus updates no ACL that a restricted-project NIC references.
	if h.status != "Stopped" || h.nic["security.acls"] != "" {
		return errors.New("ACL changed under a running or referencing NIC")
	}
	h.aclWrites++
	h.label = maps.Clone(acl.Config)["user.subyard.yard"]
	return nil
}

func (h *renameNetworkHost) WriteProfileNIC(_ context.Context, observed yardnetwork.ObservedYard, nic map[string]string) error {
	if h.status != "Stopped" || observed.ProfileETag != "profile" {
		return errors.New("live or stale NIC update")
	}
	h.nic = maps.Clone(nic)
	return nil
}

func (h *renameNetworkHost) WritePolicy(_ context.Context, observed yardnetwork.StoredPolicy, policy yardnetwork.Policy) (yardnetwork.StoredPolicy, error) {
	if observed.ETag != h.stored.ETag {
		return yardnetwork.StoredPolicy{}, context.Canceled
	}
	content, err := yardnetwork.Encode(policy)
	if err != nil {
		return yardnetwork.StoredPolicy{}, err
	}
	h.writes++
	h.stored = yardnetwork.StoredPolicy{Policy: policy, Content: string(content), ETag: h.stored.ETag + "+"}
	return h.stored, nil
}

func linkedRenamePolicy(t *testing.T) yardnetwork.StoredPolicy {
	t.Helper()
	policy, err := yardnetwork.Decode(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Link("peer", "vpn"); err != nil {
		t.Fatal(err)
	}
	policy.Bindings = []yardnetwork.Binding{{Yard: yardnetwork.Yard{Name: "vpn", Project: "subyard-vpn", Instance: "yard-vpn", Network: "incusbr0"},
		IPv4: "10.80.0.10", MAC: "00:16:3e:00:00:10", OriginalNIC: map[string]string{"type": "nic", "network": "incusbr0"}}}
	content, err := yardnetwork.Encode(policy)
	if err != nil {
		t.Fatal(err)
	}
	return yardnetwork.StoredPolicy{Policy: policy, Content: string(content), ETag: "one"}
}

// A rename keys the yard's links, binding and ACL label by its stable ID
// before its commit point; the peer without an ID keeps its name.
func TestYardRenameKeysTheNetworkPolicyByID(t *testing.T) {
	fixture, incus, id := yardRenameFixture(t)
	acl := yardnetwork.ACLName(yardnetwork.Yard{Name: "vpn", Project: "subyard-vpn", Instance: "yard-vpn", Network: "incusbr0"})
	host := &renameNetworkHost{stored: linkedRenamePolicy(t), label: "vpn", status: "Stopped",
		nic: map[string]string{"type": "nic", "network": "incusbr0", "security.acls": acl}}
	options := Options{Incus: incus, Executor: incus, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}}
	check := fixture.Run(options, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "key the network links, isolation binding and network ACL label of vpn by its stable ID") || host.writes != 0 || host.aclWrites != 0 {
		t.Fatalf("check = %+v, writes %d/%d", check, host.writes, host.aclWrites)
	}
	if run := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes"); run.Code != 0 {
		t.Fatalf("rename = %+v", run)
	}
	stored, err := yardnetwork.Decode([]byte(host.stored.Content))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Schema != yardnetwork.SchemaIDKeyed || !slices.Equal(stored.Peers(id), []string{"peer"}) || stored.Bindings[0].Yard.Name != id ||
		stored.Bindings[0].Yard.Instance != "yard-vpn" || host.label != id || strings.Contains(host.stored.Content, `"vpn"`) ||
		host.nic["security.acls"] != acl {
		t.Fatalf("policy after rename = %s, ACL label %q, NIC %v", host.stored.Content, host.label, host.nic)
	}
}

// A running isolated yard whose ACL still carries its name is refused with
// the restart that relabels it; one whose ACL carries its ID is renamed.
func TestYardRenameOfARunningYardNeedsItsACLLabelledByID(t *testing.T) {
	fixture, incus, id := yardRenameFixture(t)
	host := &renameNetworkHost{stored: linkedRenamePolicy(t), label: "vpn", status: "Running"}
	options := Options{Incus: incus, Executor: incus, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}}
	refused := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes")
	if refused.Code == 0 || !strings.Contains(refused.Stderr, "restart it with yard -Y vpn stop and yard -Y vpn start, then retry") ||
		host.writes != 0 || host.aclWrites != 0 || len(incus.relabeled) != 0 {
		t.Fatalf("refused = %+v, writes %d/%d, relabeled %v", refused, host.writes, host.aclWrites, incus.relabeled)
	}
	host.label = id
	if run := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes"); run.Code != 0 || host.aclWrites != 0 || host.label != id {
		t.Fatalf("rename = %+v, ACL writes %d", run, host.aclWrites)
	}
}
