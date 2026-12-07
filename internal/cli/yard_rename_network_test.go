package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// renameNetworkHost is the canonical host network fake with yard vpn
// isolated: its NIC references its managed ACL, which carries label.
func renameNetworkHost(t *testing.T, label, status string) (*yardnetworktest.Host, yardnetwork.Yard) {
	t.Helper()
	yard := yardnetwork.Yard{Name: "vpn", Project: "subyard-vpn", Instance: "yard-vpn", Network: "incusbr0"}
	observed := yardnetwork.ObservedYard{Yard: yard, InstanceFound: true, ProjectFound: true, ProfileFound: true, ProfileETag: "profile",
		ProjectConfig:  map[string]string{"restricted": "true"},
		ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": "incusbr0", "security.acls": yardnetwork.ACLName(yard)}},
		ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(yard), Exists: true, ETag: "acl",
			Config: map[string]string{"user.subyard.managed": "true", "user.subyard.yard": label}}}
	observed.InstanceInfo.Status = status
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Yards: []yardnetwork.ObservedYard{observed}})
	host.Stored = linkedRenamePolicy(t)
	return host, yard
}

func hostWrites(host *yardnetworktest.Host, kind string) int {
	count := 0
	for _, event := range host.Events {
		if event == kind {
			count++
		}
	}
	return count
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
	host, yard := renameNetworkHost(t, "vpn", "Stopped")
	options := Options{Incus: incus, Executor: incus, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}}
	check := fixture.Run(options, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "key the network links, isolation binding and network ACL label of vpn by its stable ID") || len(host.Events) != 0 {
		t.Fatalf("check = %+v, writes %v", check, host.Events)
	}
	if run := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes"); run.Code != 0 {
		t.Fatalf("rename = %+v", run)
	}
	stored, err := yardnetwork.Decode([]byte(host.Stored.Content))
	if err != nil {
		t.Fatal(err)
	}
	observed := host.Snapshot.Yards[0]
	if stored.Schema != yardnetwork.SchemaIDKeyed || !slices.Equal(stored.Peers(id), []string{"peer"}) || stored.Bindings[0].Yard.Name != id ||
		stored.Bindings[0].Yard.Instance != "yard-vpn" || observed.ACL.Config["user.subyard.yard"] != id || strings.Contains(host.Stored.Content, `"vpn"`) ||
		observed.ProfileDevices["eth0"]["security.acls"] != yardnetwork.ACLName(yard) {
		t.Fatalf("policy after rename = %s, ACL %+v, NIC %v", host.Stored.Content, observed.ACL, observed.ProfileDevices["eth0"])
	}
}

// A running isolated yard whose ACL still carries its name is refused with
// the restart that relabels it; one whose ACL carries its ID is renamed.
func TestYardRenameOfARunningYardNeedsItsACLLabelledByID(t *testing.T) {
	fixture, incus, id := yardRenameFixture(t)
	host, _ := renameNetworkHost(t, "vpn", "Running")
	options := Options{Incus: incus, Executor: incus, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}}
	refused := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes")
	if refused.Code == 0 || !strings.Contains(refused.Stderr, "restart it with yard -Y vpn stop and yard -Y vpn start, then retry") ||
		len(host.Events) != 0 || len(incus.relabeled) != 0 {
		t.Fatalf("refused = %+v, writes %v, relabeled %v", refused, host.Events, incus.relabeled)
	}
	host.Snapshot.Yards[0].ACL.Config["user.subyard.yard"] = id
	if run := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes"); run.Code != 0 || hostWrites(host, "acl") != 0 {
		t.Fatalf("rename = %+v, writes %v", run, host.Events)
	}
}
