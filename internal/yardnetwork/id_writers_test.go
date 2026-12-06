package yardnetwork_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

// r3WritableHost keys yards a and b by ID: both have identity records and
// marked instances. Yard c has an identity record but an unmarked instance,
// so the boot reconciler could not map an ID key back to it.
func r3WritableHost(host Host) IDKeyedHost {
	ids := func() (map[string]string, error) {
		return map[string]string{"a": r3YardA, "b": r3YardB, "c": r3YardC}, nil
	}
	return IDKeyedHost{Host: host, IDs: ids, Writable: LocalWritableIDs(ids, r3BootInventory())}
}

// The policy writer keys every yard with matching identity record and
// instance marker by ID and labels its ACL with the ID; the record it writes
// is the frozen fixture the previous release reads after a rollback.
func TestPolicyWriterKeysMarkedYardsByIDAndLabelsTheirACLs(t *testing.T) {
	ctx := context.Background()
	host := newMemoryHost()
	service := memoryService(host)
	service.Host = r3WritableHost(host)
	on := true
	plan, err := service.Prepare(ctx, fixtureYards(host), Change{Isolation: &on, Link: &Link{A: "a", B: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/r3-policy-applied.json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(host.Stored.Content) != strings.TrimSpace(string(fixture)) {
		t.Fatalf("written policy differs from the frozen fixture:\n%s\n%s", host.Stored.Content, fixture)
	}
	for index, want := range []string{r3YardA, r3YardB, "c"} {
		if label := host.Snapshot.Yards[index].ACL.Config[aclYardLabel]; label != want {
			t.Fatalf("yard %s ACL label = %q, want %q", host.Snapshot.Yards[index].Name, label, want)
		}
	}
	// The ID-keyed policy and ID labels read back as converged.
	again, err := service.Prepare(ctx, fixtureYards(host), Change{})
	if err != nil || again.Changed {
		t.Fatalf("written policy is not converged: %+v, %v", again.Updates, err)
	}
}

// A host that keeps no writable IDs writes the policy as before.
func TestPolicyWriterWithoutWritableIDsKeepsNames(t *testing.T) {
	ctx := context.Background()
	host := newMemoryHost()
	service := memoryService(host)
	ids := func() (map[string]string, error) { return map[string]string{"a": r3YardA}, nil }
	service.Host = IDKeyedHost{Host: host, IDs: ids, Writable: LocalWritableIDs(ids, markedInventory{})}
	on := true
	plan, err := service.Prepare(ctx, fixtureYards(host), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if host.Stored.Policy.Schema != SchemaVersion || host.Snapshot.Yards[0].ACL.Config[aclYardLabel] != "a" {
		t.Fatalf("unmarked yard was keyed by ID: %s", host.Stored.Content)
	}
}

// Starting a stopped yard labels its ACL with its ID: Incus updates no ACL a
// restricted-project NIC references, so the NIC drops the reference for the
// write and gets it back. A running yard keeps the name label. The start
// restores a reference an interrupted relabel left detached.
func TestStartLabelsAStoppedYardsACLWithItsID(t *testing.T) {
	ctx := context.Background()
	host := newMemoryHost()
	plain := memoryService(host)
	on := true
	plan, err := plain.Prepare(ctx, fixtureYards(host), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	// The memory host refuses an ACL write under a running or referencing NIC, as Incus does.
	keyed := r3WritableHost(host)
	service := memoryService(host)
	service.Host = keyed
	if label, running, err := keyed.ACLLabel(ctx, host.Snapshot.Yards[1].Yard); err != nil || label != "b" || !running {
		t.Fatalf("running yard b label = %q running=%t: %v", label, running, err)
	}
	if err := keyed.RelabelStopped(ctx, host.Snapshot.Yards[1].Yard, nil); err != nil || host.Snapshot.Yards[1].ACL.Config[aclYardLabel] != "b" {
		t.Fatalf("running yard ACL relabelled: %v", err)
	}

	stopped := host.Snapshot.Yards[0]
	host.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	host.Events = nil
	started := false
	if err := service.WithStart(ctx, stopped.Yard, func() error {
		started = true
		return nil
	}); err != nil || !started {
		t.Fatalf("start refused: %v", err)
	}
	relabelled := host.Snapshot.Yards[0]
	if relabelled.ACL.Config[aclYardLabel] != r3YardA || !reflect.DeepEqual(relabelled.ProfileDevices["eth0"], stopped.ProfileDevices["eth0"]) ||
		!reflect.DeepEqual(host.Events, []string{"nic", "acl", "nic"}) {
		t.Fatalf("stopped yard ACL label = %q, NIC %v, events %v", relabelled.ACL.Config[aclYardLabel], relabelled.ProfileDevices["eth0"], host.Events)
	}

	// A relabel killed after the ACL write leaves the NIC detached. The next
	// start restores the reference as the only drift of an applied policy,
	// with or without writable IDs.
	unlabelled := memoryService(IDKeyedHost{Host: host, IDs: keyed.IDs})
	host.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	delete(host.Snapshot.Yards[0].ProfileDevices["eth0"], "security.acls")
	if err := unlabelled.WithStart(ctx, stopped.Yard, func() error { return nil }); err != nil ||
		host.Snapshot.Yards[0].ProfileDevices["eth0"]["security.acls"] != stopped.ACL.Name {
		t.Fatalf("start did not restore the ACL reference: %v, NIC %v", err, host.Snapshot.Yards[0].ProfileDevices["eth0"])
	}
	host.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	delete(host.Snapshot.Yards[0].ProfileDevices["eth0"], "security.acls")
	if err := service.WithStart(ctx, stopped.Yard, func() error { return nil }); err != nil ||
		host.Snapshot.Yards[0].ProfileDevices["eth0"]["security.acls"] != stopped.ACL.Name {
		t.Fatalf("start did not restore the ACL reference: %v, NIC %v", err, host.Snapshot.Yards[0].ProfileDevices["eth0"])
	}

	// A NIC without an ACL reference stays without one: the relabel writes
	// only the ACL, after the host network guard allows it.
	host.Snapshot.Yards[1].InstanceInfo.Status = "Stopped"
	delete(host.Snapshot.Yards[1].ProfileDevices["eth0"], "security.acls")
	host.Events = nil
	refused := errors.New("host network guard refused")
	if err := keyed.RelabelStopped(ctx, host.Snapshot.Yards[1].Yard, func(context.Context) error { return refused }); !errors.Is(err, refused) || len(host.Events) != 0 {
		t.Fatalf("guarded relabel = %v, events %v", err, host.Events)
	}
	if err := keyed.RelabelStopped(ctx, host.Snapshot.Yards[1].Yard, nil); err != nil ||
		host.Snapshot.Yards[1].ACL.Config[aclYardLabel] != r3YardB || host.Snapshot.Yards[1].ProfileDevices["eth0"]["security.acls"] != "" ||
		!reflect.DeepEqual(host.Events, []string{"acl"}) {
		t.Fatalf("relabel of an unreferenced ACL = %v, NIC %v, events %v", err, host.Snapshot.Yards[1].ProfileDevices["eth0"], host.Events)
	}

	// Yard c has no instance marker; its label stays the name.
	host.Snapshot.Yards[2].InstanceInfo.Status = "Stopped"
	if err := keyed.RelabelStopped(ctx, host.Snapshot.Yards[2].Yard, nil); err != nil || host.Snapshot.Yards[2].ACL.Config[aclYardLabel] != "c" {
		t.Fatalf("unmarked yard ACL relabelled: %v", err)
	}
}
