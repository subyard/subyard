package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// renameNetworkHost stores one network policy for a yard rename.
type renameNetworkHost struct {
	yardnetwork.Host
	stored yardnetwork.StoredPolicy
	writes int
}

func (h *renameNetworkHost) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return h.stored, nil
}

// InspectNetwork reports each yard with the isolation ACL its NIC references,
// labeled with the name the yard had when the ACL was written.
func (h *renameNetworkHost) InspectNetwork(_ context.Context, yards []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	var snapshot yardnetwork.Snapshot
	for _, yard := range yards {
		snapshot.Yards = append(snapshot.Yards, yardnetwork.ObservedYard{Yard: yard, ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(yard), Exists: true, ETag: "acl",
			Config: map[string]string{"user.subyard.managed": "true", "user.subyard.yard": "vpn"}}})
	}
	return snapshot, nil
}

func (h *renameNetworkHost) WritePolicy(_ context.Context, observed yardnetwork.StoredPolicy, policy yardnetwork.Policy) (yardnetwork.StoredPolicy, error) {
	if observed.ETag != h.stored.ETag {
		return yardnetwork.StoredPolicy{}, context.Canceled
	}
	h.writes++
	h.stored = yardnetwork.StoredPolicy{Policy: policy, ETag: h.stored.ETag + "+"}
	return h.stored, nil
}

func linkedRenamePolicy(t *testing.T, links ...yardnetwork.Link) yardnetwork.StoredPolicy {
	t.Helper()
	policy, err := yardnetwork.Decode(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range links {
		if err := policy.Link(link.A, link.B); err != nil {
			t.Fatal(err)
		}
	}
	policy.Bindings = []yardnetwork.Binding{{Yard: yardnetwork.Yard{Name: "vpn", Project: "subyard-vpn", Instance: "yard-vpn", Network: "incusbr0"},
		IPv4: "10.80.0.10", MAC: "00:16:3e:00:00:10", OriginalNIC: map[string]string{"type": "nic", "network": "incusbr0"}}}
	return yardnetwork.StoredPolicy{Policy: policy, ETag: "one"}
}

func TestYardRenameMovesTheYardInTheNetworkPolicy(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	host := &renameNetworkHost{stored: linkedRenamePolicy(t, yardnetwork.Link{A: "peer", B: "vpn"})}
	options := Options{Incus: incus, Executor: incus, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}}
	check := fixture.Run(options, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "move the network links and isolation binding of vpn to work") || host.writes != 0 {
		t.Fatalf("check = %+v, writes %d", check, host.writes)
	}
	if run := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes"); run.Code != 0 {
		t.Fatalf("rename = %+v", run)
	}
	policy := host.stored.Policy
	if host.writes != 1 || policy.Mentions("vpn") || len(policy.Links) != 1 || policy.Links[0] != (yardnetwork.Link{A: "peer", B: "work"}) ||
		policy.Bindings[0].Yard != (yardnetwork.Yard{Name: "work", Project: "subyard-vpn", Instance: "yard-vpn", Network: "incusbr0"}) ||
		policy.Bindings[0].ACLLabel != "vpn" {
		t.Fatalf("policy after rename = %+v (writes %d)", policy, host.writes)
	}
}

func TestYardRenameRefusesANameTheNetworkPolicyAlreadyLinks(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	host := &renameNetworkHost{stored: linkedRenamePolicy(t, yardnetwork.Link{A: "peer", B: "vpn"}, yardnetwork.Link{A: "peer", B: "work"})}
	options := Options{Incus: incus, Executor: incus, NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}}
	refused := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes")
	if refused.Code == 0 || !strings.Contains(refused.Stderr, "the network policy already names yard work") || host.writes != 0 || len(incus.relabeled) != 0 {
		t.Fatalf("refused = %+v, writes %d, relabeled %v", refused, host.writes, incus.relabeled)
	}
}

func TestYardCheckReportsARenameNetworkFinding(t *testing.T) {
	home := testkit.TempDir(t)
	if err := os.MkdirAll(filepath.Join(home, ".sync", "yard-rename-network"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, ".sync", "yard-rename-network", "work.json"),
		[]byte(`{"old":"vpn","new":"work","reason":"the network policy names both yard vpn and yard work"}`+"\n"), 0o600)
	var found bool
	for _, item := range inspectYardRename(home) {
		if item.Key == "yards.work.rename-network" && item.State == domain.InspectedBlocked &&
			strings.Contains(item.Message, "names both yard vpn and yard work") && strings.Contains(item.Next, "links of yard vpn") {
			found = true
		}
	}
	if !found {
		t.Fatalf("check items = %+v", inspectYardRename(home))
	}
}
