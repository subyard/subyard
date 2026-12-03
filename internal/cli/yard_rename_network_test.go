package cli

import (
	"context"
	"fmt"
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

// A rollback refuses on the current engine while a renamed yard's ACL keeps
// its former name, collected with a pending adoption, naming each yard.
func TestRollbackRefusesWhileARenamedYardsACLKeepsItsFormerName(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	fixture.Write(filepath.Join(fixture.DataHome, "owner-inventory", "yard-rename-adoption.json"), "{}\n")
	stored := linkedRenamePolicy(t, yardnetwork.Link{A: "peer", B: "vpn"})
	stored.Policy.Bindings[0].Yard.Name = "work"
	stored.Policy.Bindings[0].ACLLabel = "vpn"
	stored.Policy.Links = []yardnetwork.Link{{A: "peer", B: "work"}}
	host := &renameNetworkHost{stored: stored}
	options := Options{Incus: lifecycleIncus(), NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}}
	run := fixture.Run(options, "update", "--rollback", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime"))
	if run.Code == 0 || !strings.Contains(run.Stderr, "yard rename adoption is pending") ||
		!strings.Contains(run.Stderr, "yard work: its isolation network ACL still carries its former name vpn") ||
		!strings.Contains(run.Stderr, "run yard network reconcile") {
		t.Fatalf("rollback = %+v", run)
	}
	// Selecting an older release is a downgrade like a rollback.
	previous := Version
	Version = "0.35.0"
	downgrade := fixture.Run(options, "update", "--version", "0.34.0", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime"))
	Version = previous
	if downgrade.Code == 0 || !strings.Contains(downgrade.Stderr, "former name vpn") {
		t.Fatalf("update --version 0.34.0 = %+v", downgrade)
	}
	if err := os.Remove(filepath.Join(fixture.DataHome, "owner-inventory", "yard-rename-adoption.json")); err != nil {
		t.Fatal(err)
	}
	// Without a pending adoption the label joins the release's own refusals.
	labeled := fixture.Run(options, "update", "--rollback", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime"))
	stored.Policy.Bindings[0].ACLLabel = ""
	host.stored = stored
	releaseOnly := fixture.Run(options, "update", "--rollback", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime"))
	if releaseOnly.Code == 0 || strings.Contains(releaseOnly.Stderr, "former name") || releaseOnly.Stderr == "" {
		t.Fatalf("rollback after reconcile = %+v", releaseOnly)
	}
	releaseRefusal := strings.TrimPrefix(strings.TrimSpace(releaseOnly.Stderr), "yard: update: ")
	if !strings.Contains(releaseRefusal, "rollback-incompatible") {
		t.Fatalf("release refusal = %q", releaseRefusal)
	}
	if labeled.Code == 0 || !strings.Contains(labeled.Stderr, "former name vpn") || !strings.Contains(labeled.Stderr, releaseRefusal) {
		t.Fatalf("labeled rollback = %+v; the release alone refuses with %q", labeled, releaseOnly.Stderr)
	}
	// A forward update is not held by the label.
	stored.Policy.Bindings[0].ACLLabel = "vpn"
	host.stored = stored
	forward := fixture.Run(options, "update", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime"))
	if strings.Contains(forward.Stderr, "former name vpn") {
		t.Fatalf("forward update = %+v", forward)
	}
	// A policy that cannot be read refuses with its cause, collected with the
	// release preparation's own refusals.
	unreadable := Options{Incus: lifecycleIncus(), NetworkPolicy: &yardnetwork.Service{Host: unreadableRenamePolicy{}, Lock: testNetworkPolicyLock{}}}
	refused := fixture.Run(unreadable, "update", "--rollback", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime"))
	if refused.Code == 0 || !strings.Contains(refused.Stderr, "network policy could not be read (context deadline exceeded); retry when Incus is available") ||
		!strings.Contains(refused.Stderr, releaseRefusal) {
		t.Fatalf("rollback with an unreadable policy = %+v; the release alone refuses with %q", refused, releaseOnly.Stderr)
	}
	// A host without an Incus installation holds no policy to read.
	absent := Options{Incus: lifecycleIncus(), NetworkPolicy: &yardnetwork.Service{Host: absentRenamePolicy{}, Lock: testNetworkPolicyLock{}}}
	skipped := fixture.Run(absent, "update", "--rollback", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime"))
	if strings.Contains(skipped.Stderr, "network policy") || skipped.Stderr != releaseOnly.Stderr {
		t.Fatalf("rollback without Incus = %+v", skipped)
	}
	// Nor does an Incus without the default project that stores it.
	storeless := Options{Incus: lifecycleIncus(), NetworkPolicy: &yardnetwork.Service{Host: storelessRenamePolicy{}, Lock: testNetworkPolicyLock{}}}
	if run := fixture.Run(storeless, "update", "--rollback", "--yes", "--runtime-root", filepath.Join(fixture.Root, "missing-runtime")); run.Stderr != releaseOnly.Stderr {
		t.Fatalf("rollback without a policy store = %+v", run)
	}
}

type unreadableRenamePolicy struct{ yardnetwork.Host }

func (unreadableRenamePolicy) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return yardnetwork.StoredPolicy{}, context.DeadlineExceeded
}

// absentRenamePolicy is a host without an Incus installation.
type absentRenamePolicy struct{ unreadableRenamePolicy }

func (absentRenamePolicy) LocalInstallationAbsent() bool { return true }

// storelessRenamePolicy is an Incus without its default project.
type storelessRenamePolicy struct{ yardnetwork.Host }

func (storelessRenamePolicy) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return yardnetwork.StoredPolicy{}, fmt.Errorf("get default project network policy: %w", yardnetwork.ErrPolicyStoreAbsent)
}

func TestOlderVersionSelectedNamesOnlyDowngrades(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		current   string
		want      bool
	}{
		{[]string{"update", "--version", "0.34.0"}, "0.35.0", true},
		{[]string{"update", "--version=v0.34.0", "--yes"}, "0.35.0-ci.1", true},
		{[]string{"update", "--offline", "--version", "0.35.0"}, "0.35.0", false},
		{[]string{"update", "--version", "0.36.0"}, "0.35.0", false},
		{[]string{"update"}, "0.35.0", false},
		{[]string{"update", "--version", "0.34.0"}, "0.1.0-dev", false},
		{[]string{"update", "--version", "latest"}, "0.35.0", false},
	} {
		if got := olderVersionSelected(test.arguments, test.current); got != test.want {
			t.Errorf("olderVersionSelected(%v, %s) = %v, want %v", test.arguments, test.current, got, test.want)
		}
	}
}
