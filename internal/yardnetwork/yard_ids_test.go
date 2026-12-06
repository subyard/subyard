package yardnetwork_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

type storedPolicyHost struct {
	Host
	content string
}

func (host *storedPolicyHost) ReadPolicy(context.Context) (StoredPolicy, error) {
	policy, err := Decode([]byte(host.content))
	return StoredPolicy{Policy: policy, Content: host.content, ETag: "etag"}, err
}

func (host *storedPolicyHost) WritePolicy(ctx context.Context, _ StoredPolicy, desired Policy) (StoredPolicy, error) {
	content, err := Encode(desired)
	if err != nil {
		return StoredPolicy{}, err
	}
	host.content = string(content)
	return host.ReadPolicy(ctx)
}

func TestIDKeyedPolicyIsReadByNameAndWrittenBackByID(t *testing.T) {
	const workID, peerID, goneID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b", "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f", "2d0e9f8a-3b4c-4d5e-9f0a-1b2c3d4e5f60"
	binding := func(name, project string, octet string) Binding {
		return Binding{Yard: Yard{Name: name, Project: project, Instance: "yard-" + project, Network: "incusbr0"},
			IPv4: "10.80.0." + octet, MAC: "00:16:3e:00:00:" + octet, OriginalNIC: map[string]string{"type": "nic", "network": "incusbr0"}}
	}
	stored, err := Encode(Policy{Schema: SchemaIDKeyed, Isolation: true, Revision: 3, AppliedRevision: 3, AppliedIsolation: true,
		Links:    []Link{{A: workID, B: peerID}, {A: workID, B: goneID}},
		Bindings: []Binding{binding(workID, "subyard-work", "10"), binding(peerID, "subyard-peer", "11")}, PendingStart: []string{peerID}})
	if err != nil {
		t.Fatal(err)
	}
	host := &storedPolicyHost{content: string(stored)}
	keyed := IDKeyedHost{Host: host, IDs: func() (map[string]string, error) {
		return map[string]string{"work": workID, "peer": peerID}, nil
	}}
	read, err := keyed.ReadPolicy(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// A key without a local yard keeps its ID; it never collides with a name.
	if read.Policy.Schema != SchemaIDKeyed || !reflect.DeepEqual(read.Policy.Peers("work"), []string{goneID, "peer"}) ||
		read.Policy.Bindings[0].Yard.Name != "peer" || read.Policy.Bindings[1].Yard.Name != "work" || !reflect.DeepEqual(read.Policy.PendingStart, []string{"peer"}) {
		t.Fatalf("read = %+v", read.Policy)
	}
	changed := read.Policy
	if err := changed.Unlink("work", goneID); err != nil {
		t.Fatal(err)
	}
	written, err := keyed.WritePolicy(context.Background(), read, changed)
	if err != nil || !reflect.DeepEqual(written.Policy.Peers("work"), []string{"peer"}) {
		t.Fatalf("written = %+v, %v", written.Policy, err)
	}
	if !strings.Contains(host.content, `"schema":2`) || strings.Contains(host.content, `"work"`) || strings.Contains(host.content, `"peer"`) || !strings.Contains(host.content, workID) {
		t.Fatalf("stored = %s", host.content)
	}
	// A name-keyed policy passes through unchanged and needs no IDs.
	plain, err := Encode(Policy{Schema: SchemaVersion, Links: []Link{{A: "peer", B: "work"}}})
	if err != nil {
		t.Fatal(err)
	}
	host.content = string(plain)
	keyed.IDs = nil
	if read, err := keyed.ReadPolicy(context.Background()); err != nil || read.Policy.Schema != SchemaVersion || read.Content != string(plain) {
		t.Fatalf("schema 1 = %+v, %v", read, err)
	}
	if _, err := Decode([]byte(`{"schema":3,"isolation":false,"revision":0,"appliedRevision":0,"appliedIsolation":false}`)); err == nil {
		t.Fatal("an unknown policy schema was accepted")
	}
}

type markedInventory []ports.InstanceInfo

func (inventory markedInventory) ListInstances(context.Context) ([]ports.InstanceInfo, error) {
	return inventory, nil
}

// After a rollback from a release that keyed the policy by yard ID, boot maps
// the IDs back to names through the instance markers and starts isolated yards.
func TestBootReadsAnIDKeyedPolicyThroughInstanceMarkers(t *testing.T) {
	ctx := context.Background()
	host := newMemoryHost()
	normal := memoryService(host)
	on := true
	plan, err := normal.Prepare(ctx, fixtureYards(host), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := normal.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	var inventory markedInventory
	ids := map[string]string{}
	for index, observed := range host.Snapshot.Yards {
		id := fmt.Sprintf("0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a%02x", index)
		ids[observed.Yard.Name] = id
		inventory = append(inventory, ports.InstanceInfo{Project: observed.Yard.Project, Name: observed.Yard.Instance,
			Config: map[string]string{"user.subyard.managed": "true", "user.subyard.name": observed.Yard.Name, domain.YardIDKey: id}})
	}
	keyed, err := (IDKeyedHost{IDs: func() (map[string]string, error) { return ids, nil }}).Rekey(withSchema(host.Stored.Policy, SchemaIDKeyed), false)
	if err != nil {
		t.Fatal(err)
	}
	host.Stored.Policy = keyed
	target := host.Snapshot.Yards[0].Yard
	start := func() error { return nil }
	unwrapped := memoryService(host)
	unwrapped.UseApprovedIngress = true
	if err := unwrapped.WithStart(ctx, target, start); err == nil || !strings.Contains(err.Error(), "requires the stable-ID network policy host") {
		t.Fatalf("boot started a yard without the stable-ID host: %v", err)
	}
	unknown := bootService(host)
	unknown.UseApprovedIngress = true
	if err := unknown.WithStart(ctx, target, start); err == nil {
		t.Fatal("boot started a yard against a policy it could not read by name")
	}
	boot := memoryService(host)
	boot.UseApprovedIngress = true
	boot.Host = IDKeyedHost{Host: host, IDs: InstanceYardIDs(ctx, inventory)}
	if err := boot.WithStart(ctx, target, start); err != nil {
		t.Fatalf("boot refused an ID-keyed policy: %v", err)
	}
}

func withSchema(policy Policy, schema int) Policy {
	policy.Schema = schema
	return policy
}
