package yardnetwork_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

// The frozen fixtures under testdata are records in the form the next release
// writes after it keys the network policy by stable yard ID: yards a and b by
// ID, yard c (unmarked, as a legacy-continuation yard) by name, and a removed
// yard that no local yard records. This release must read them after a
// rollback, through the operator's identity records and through the instance
// markers the boot reconciler reads.
const (
	r3YardA    = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	r3YardB    = "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f"
	r3YardGone = "3e1f0a9b-4c5d-4e6f-8a0b-2c3d4e5f6071"
	r3YardC    = "4f2a1b0c-5d6e-4f70-9b1c-3d4e5f607182"
)

func r3PolicyFixture(t *testing.T, name string) StoredPolicy {
	t.Helper()
	content, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := Decode(content)
	if err != nil {
		t.Fatal(err)
	}
	return StoredPolicy{Policy: policy, Content: string(content), ETag: "r3"}
}

func r3CLIIDs() (map[string]string, error) {
	return map[string]string{"a": r3YardA, "b": r3YardB}, nil
}

// r3BootInventory marks the instances of yards a and b; yard c carries no ID.
func r3BootInventory() markedInventory {
	inventory := markedInventory{}
	for name, id := range map[string]string{"a": r3YardA, "b": r3YardB, "c": ""} {
		config := map[string]string{"user.subyard.managed": "true", "user.subyard.name": name}
		if id != "" {
			config[domain.YardIDKey] = id
		}
		inventory = append(inventory, ports.InstanceInfo{Project: "subyard-" + name, Name: "yard-" + name, Config: config})
	}
	return inventory
}

func TestNextReleasePolicyFixturesReadByNameThroughBothIDSources(t *testing.T) {
	ctx := context.Background()
	for _, source := range []struct {
		name string
		ids  func() (map[string]string, error)
	}{{"identity records", r3CLIIDs}, {"boot instance markers", InstanceYardIDs(ctx, r3BootInventory())}} {
		t.Run(source.name, func(t *testing.T) {
			host := &storedPolicyHost{}
			keyed := IDKeyedHost{Host: host, IDs: source.ids}

			host.content = r3PolicyFixture(t, "r3-policy-applied.json").Content
			applied, err := keyed.ReadPolicy(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, binding := range applied.Policy.Bindings {
				names = append(names, binding.Yard.Name+"@"+binding.Yard.Instance)
			}
			if !reflect.DeepEqual(names, []string{"a@yard-a", "b@yard-b", "c@yard-c"}) || !reflect.DeepEqual(applied.Policy.Peers("a"), []string{"b"}) {
				t.Fatalf("applied fixture = %+v", applied.Policy)
			}

			host.content = r3PolicyFixture(t, "r3-policy-transition.json").Content
			transition, err := keyed.ReadPolicy(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// A removed yard's ID keeps its ID form; it never matches a name.
			if !reflect.DeepEqual(transition.Policy.PendingStart, []string{"b", "c"}) || !reflect.DeepEqual(transition.Policy.Removing, []string{r3YardGone}) ||
				!reflect.DeepEqual(transition.Policy.Peers("a"), []string{r3YardGone, "b"}) {
				t.Fatalf("transition fixture = %+v", transition.Policy)
			}
		})
	}
}

// r3IsolatedHost is an isolated, linked host whose policy and ACL labels the
// next release keyed by ID: the policy fixture, yard a's ACL labelled with its
// ID, yard b's still with its name.
func r3IsolatedHost(t *testing.T) *memoryHost {
	t.Helper()
	host := newMemoryHost()
	service := memoryService(host)
	on := true
	plan, err := service.Prepare(context.Background(), fixtureYards(host), Change{Isolation: &on, Link: &Link{A: "a", B: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	stored := r3PolicyFixture(t, "r3-policy-applied.json")
	// The fixture is the policy this release applied, keyed by ID.
	if stored.Policy.Revision != host.Stored.Policy.Revision || len(stored.Policy.Bindings) != len(host.Stored.Policy.Bindings) {
		t.Fatalf("fixture drifted from the applied policy: %+v", host.Stored.Policy)
	}
	stored.ETag = host.Stored.ETag
	host.Stored = stored
	host.Snapshot.Yards[0].ACL.Config[aclYardLabel] = r3YardA
	return host
}

func TestACLLabelledWithTheYardIDIsOwnedAndCurrent(t *testing.T) {
	ctx := context.Background()
	host := r3IsolatedHost(t)
	// Without the ID map the policy and the label belong to no yard.
	if _, err := memoryService(host).Prepare(ctx, fixtureYards(host), Change{}); err == nil {
		t.Fatal("an unmapped ID-keyed host was accepted")
	}
	cli := memoryService(host)
	cli.Host = IDKeyedHost{Host: host, IDs: r3CLIIDs}
	plan, err := cli.Prepare(ctx, fixtureYards(host), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Physical || len(plan.Updates) != 0 {
		t.Fatalf("an ID label was planned as drift: %+v", plan.Updates)
	}

	// The boot reconciler starts the isolated yard without rewriting its ACL.
	host.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	boot := memoryService(host)
	boot.UseApprovedIngress = true
	boot.Host = IDKeyedHost{Host: host, IDs: InstanceYardIDs(ctx, r3BootInventory())}
	started := false
	if err := boot.WithStart(ctx, host.Snapshot.Yards[0].Yard, func() error { started = true; return nil }); err != nil || !started {
		t.Fatalf("boot refused a yard whose ACL carries its ID: %v", err)
	}
	if label := host.Snapshot.Yards[0].ACL.Config[aclYardLabel]; label != r3YardA {
		t.Fatalf("boot rewrote the ACL label to %q", label)
	}
}

func TestACLLabelledWithAnotherYardsIDStaysForeign(t *testing.T) {
	host := r3IsolatedHost(t)
	host.Snapshot.Yards[0].ACL.Config[aclYardLabel] = r3YardB
	cli := memoryService(host)
	cli.Host = IDKeyedHost{Host: host, IDs: r3CLIIDs}
	if _, err := cli.Prepare(context.Background(), fixtureYards(host), Change{}); err == nil || !strings.Contains(err.Error(), "yard a ACL name is owned by another policy") {
		t.Fatalf("another yard's ID label was accepted: %v", err)
	}
}

// A host that never ran the next release reads no identity record for its
// network: an unreadable or duplicate record is no new failure.
func TestNameLabelsNeedNoIdentityRecords(t *testing.T) {
	host := newMemoryHost()
	service := memoryService(host)
	service.Host = IDKeyedHost{Host: host, IDs: func() (map[string]string, error) {
		return nil, errors.New("identity records must not be read")
	}}
	on := true
	plan, err := service.Prepare(context.Background(), fixtureYards(host), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Prepare(context.Background(), fixtureYards(host), Change{}); err != nil {
		t.Fatal(err)
	}
}

// Writing an ID-keyed policy back keeps each yard in the form it was stored
// in: a yard stored by name stays by name even when it has an ID here, and a
// new entry is written by name.
func TestIDKeyedPolicyWritesIDsOnlyForYardsStoredByID(t *testing.T) {
	ctx := context.Background()
	host := r3IsolatedHost(t)
	host.Snapshot.Yards[0].ACL.Config[aclYardLabel] = "a"
	service := memoryService(host)
	service.Host = IDKeyedHost{Host: host, IDs: func() (map[string]string, error) {
		return map[string]string{"a": r3YardA, "b": r3YardB, "c": r3YardC}, nil
	}}
	plan, err := service.Prepare(ctx, fixtureYards(host), Change{Link: &Link{A: "b", B: "c"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	stored, err := Decode([]byte(host.Stored.Content))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Schema != SchemaIDKeyed || strings.Contains(host.Stored.Content, r3YardC) ||
		!reflect.DeepEqual(stored.Links, []Link{{A: r3YardA, B: r3YardB}, {A: r3YardB, B: "c"}}) {
		t.Fatalf("stored = %s", host.Stored.Content)
	}
}

// A yard whose name has the ID form, and whose ACL carries that name, needs
// no identity record to plan or start.
func TestYardNamedLikeAnIDNeedsNoIdentityRecords(t *testing.T) {
	ctx := context.Background()
	const name = "5a3b2c1d-6e7f-4a81-9c2d-4e5f60718293"
	host := newMemoryHost()
	host.Snapshot.Yards[0].Name = name
	service := memoryService(host)
	on := true
	plan, err := service.Prepare(ctx, fixtureYards(host), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if label := host.Snapshot.Yards[0].ACL.Config[aclYardLabel]; label != name {
		t.Fatalf("label = %q", label)
	}
	service.Host = IDKeyedHost{Host: host, IDs: func() (map[string]string, error) {
		return nil, errors.New("identity records must not be read")
	}}
	if plan, err := service.Prepare(ctx, fixtureYards(host), Change{}); err != nil || plan.Changed {
		t.Fatalf("plan = %+v, %v", plan.Updates, err)
	}
	host.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
	if err := service.WithStart(ctx, host.Snapshot.Yards[0].Yard, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

// interruptRelabel leaves yards as the next release's ACL relabel does when it
// is killed after it detached a stopped yard's NIC from the ACL and labelled
// the ACL with the yard's ID.
func interruptRelabel(host *memoryHost, ids map[string]string, names ...string) {
	for index := range host.Snapshot.Yards {
		yard := &host.Snapshot.Yards[index]
		if !slices.Contains(names, yard.Name) {
			continue
		}
		yard.InstanceInfo.Status = "Stopped"
		delete(yard.ProfileDevices["eth0"], "security.acls")
		yard.ACL.Config[aclYardLabel] = ids[yard.Name]
	}
}

// A relabel can be killed after the detach, before or after the label write.
func TestStartRestoresTheACLReferenceAnInterruptedRelabelDetached(t *testing.T) {
	ctx := context.Background()
	labels := map[string]map[string]string{
		"ID label":   {"a": r3YardA, "b": r3YardB},
		"name label": {"a": "a", "b": "b"},
	}
	for _, path := range []string{"cli/ID label", "boot/ID label", "cli/name label", "boot/name label"} {
		t.Run(path, func(t *testing.T) {
			ids := labels[strings.SplitN(path, "/", 2)[1]]
			host := r3IsolatedHost(t)
			interruptRelabel(host, ids, "a", "b")
			service := memoryService(host)
			service.Host = IDKeyedHost{Host: host, IDs: r3CLIIDs}
			if strings.HasPrefix(path, "boot/") {
				service.Guard = nil
				service.UseApprovedIngress = true
				service.Host = IDKeyedHost{Host: host, IDs: InstanceYardIDs(ctx, r3BootInventory())}
			}
			started := false
			err := service.WithStart(ctx, host.Snapshot.Yards[0].Yard, func() error {
				for _, yard := range host.Snapshot.Yards[:2] {
					if yard.ProfileDevices["eth0"]["security.acls"] != ACLName(yard.Yard) {
						t.Fatalf("yard %s started without its ACL: %v", yard.Name, yard.ProfileDevices["eth0"])
					}
				}
				started = true
				return nil
			})
			if err != nil || !started {
				t.Fatalf("start refused an interrupted relabel: %v", err)
			}
			for _, yard := range host.Snapshot.Yards[:2] {
				if label := yard.ACL.Config[aclYardLabel]; label != ids[yard.Name] {
					t.Fatalf("yard %s ACL label rewritten to %q", yard.Name, label)
				}
			}
			if !reflect.DeepEqual(host.Events[len(host.Events)-2:], []string{"nic", "nic"}) {
				t.Fatalf("events = %v", host.Events)
			}
		})
	}
}

func TestStartRestoresNoACLReferenceBesideOtherDrift(t *testing.T) {
	ctx := context.Background()
	ids := map[string]string{"a": r3YardA}
	for name, drift := range map[string]func(*ObservedYard){
		"running":           func(yard *ObservedYard) { yard.InstanceInfo.Status = "Running" },
		"default ingress":   func(yard *ObservedYard) { delete(yard.ProfileDevices["eth0"], "security.acls.default.ingress.action") },
		"ACL rules":         func(yard *ObservedYard) { yard.ACL.Ingress = nil },
		"network access":    func(yard *ObservedYard) { yard.ProjectConfig["restricted.networks.access"] = "" },
		"foreign ACL label": func(yard *ObservedYard) { yard.ACL.Config[aclYardLabel] = r3YardB },
	} {
		t.Run(name, func(t *testing.T) {
			host := r3IsolatedHost(t)
			interruptRelabel(host, ids, "a")
			drift(&host.Snapshot.Yards[0])
			events := len(host.Events)
			service := memoryService(host)
			service.Host = IDKeyedHost{Host: host, IDs: r3CLIIDs}
			if err := service.WithStart(ctx, host.Snapshot.Yards[0].Yard, func() error {
				t.Fatal("started a yard without its ACL")
				return nil
			}); err == nil {
				t.Fatal("start accepted drift beside a detached ACL reference")
			}
			if len(host.Events) != events {
				t.Fatalf("start wrote %v", host.Events[events:])
			}
		})
	}
}

func TestStartRestoresNoACLReferenceOutsideAnAppliedPolicy(t *testing.T) {
	ctx := context.Background()
	for name, setup := range map[string]func(*memoryHost, *Service){
		// This release's own apply stopped after it detached the NIC.
		"unapplied revision": func(host *memoryHost, _ *Service) { host.Stored.Policy.Revision++ },
		"removal pending":    func(host *memoryHost, _ *Service) { host.Stored.Policy.Removing = []string{r3YardGone} },
		"guard fails": func(_ *memoryHost, service *Service) {
			service.Guard = func(context.Context) error { return errors.New("host network guard failed") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := r3IsolatedHost(t)
			interruptRelabel(host, map[string]string{"a": r3YardA}, "a")
			service := memoryService(host)
			service.Host = IDKeyedHost{Host: host, IDs: r3CLIIDs}
			setup(host, &service)
			events := len(host.Events)
			if err := service.WithStart(ctx, host.Snapshot.Yards[0].Yard, func() error {
				t.Fatal("started a yard without its ACL")
				return nil
			}); err == nil {
				t.Fatal("start restored an ACL reference outside an applied policy")
			}
			if len(host.Events) != events {
				t.Fatalf("start wrote %v", host.Events[events:])
			}
		})
	}
}
