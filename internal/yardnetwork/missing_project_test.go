package yardnetwork_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

const missingC = "yard c is missing its Incus project subyard-c; its network address 10.80.0.12 stays reserved until yard -Y c teardown removes it"

// missingProjectHost is an isolated host of a, b and c on which the Incus
// project of c was deleted outside Subyard. Its ACL, in the default project,
// and its saved binding remain.
func missingProjectHost(t *testing.T) (*memoryHost, Service, *[]string) {
	t.Helper()
	h, s, _ := isolatedEgressHost(t)
	if err := s.ApplyEgress(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	policy := cloneValue(h.Stored.Policy)
	policy.Bindings[2].ApprovedIngress = []ApprovedIngress{{Device: "sample", Listen: "udp:203.0.113.10:42000", GuestPort: 41999}}
	if _, err := h.WritePolicy(context.Background(), h.Stored, policy); err != nil {
		t.Fatal(err)
	}
	h.Snapshot.Yards[2] = ObservedYard{Yard: h.Snapshot.Yards[2].Yard, ACL: h.Snapshot.Yards[2].ACL}
	h.Events = nil
	warnings := &[]string{}
	s.Warn = func(finding error) { *warnings = append(*warnings, finding.Error()) }
	return h, s, warnings
}

// A yard starts beside one whose Incus project is gone, also at boot, and the
// saved policy stays as it is. The missing yard itself, a failed read, drift of
// an existing yard and another owner of the reserved address still refuse.
func TestStartBesideAMissingProject(t *testing.T) {
	readErr := errors.New("get yard project subyard-c: forbidden")
	for _, test := range []struct {
		name    string
		prepare func(*memoryHost, *Service)
		yard    int
		refusal string
	}{
		{name: "command"},
		{name: "boot", prepare: func(_ *memoryHost, s *Service) { s.UseApprovedIngress = true }},
		{name: "the missing yard", yard: 2, refusal: missingC},
		{name: "failed read", prepare: func(h *memoryHost, _ *Service) { h.FailInspect = readErr }, refusal: readErr.Error()},
		{name: "drift of an existing yard", prepare: func(h *memoryHost, _ *Service) { h.Snapshot.Yards[1].ACL.Ingress = nil },
			refusal: ErrNotConverged.Error()},
		{name: "address used by another instance", prepare: func(h *memoryHost, _ *Service) {
			h.Snapshot.ReservationClaims = map[string]map[string][]ReservationClaim{"incusbr0": {"10.80.0.12": {{Project: "other", Instance: "other"}}}}
		}, refusal: missingC},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, s, warnings := missingProjectHost(t)
			if test.prepare != nil {
				test.prepare(h, &s)
			}
			before := cloneValue(h.Stored)
			started := false
			err := s.WithStart(context.Background(), h.Snapshot.Yards[test.yard].Yard, func() error { started = true; return nil })
			if started != (test.refusal == "") || (err == nil) != started || err != nil && !strings.Contains(err.Error(), test.refusal) {
				t.Fatalf("started = %t, %v", started, err)
			}
			if started && !reflect.DeepEqual(*warnings, []string{missingC}) {
				t.Fatalf("warnings = %q", *warnings)
			}
			if len(h.Events) != 0 || !reflect.DeepEqual(h.Stored, before) {
				t.Fatalf("start changed the policy: %v", h.Events)
			}
		})
	}
}

// The boot reconciler reads yard IDs from instances, so it knows the missing
// yard only by its ID, which sorts before the names of its peers. The rules
// that yard start wrote stay converged; an extra or repeated one does not.
func TestBootBesideAMissingProjectOfAnIDKeyedPolicy(t *testing.T) {
	const idA, idB, idC = "aaaaaaaa-6f5a-4b8e-9a51-0c3d2e1f4a5b", "bbbbbbbb-6f5a-4b8e-9a51-0c3d2e1f4a5b", "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	ctx := context.Background()
	h, s, _ := isolatedEgressHost(t)
	ids := map[string]string{"a": idA, "b": idB, "c": idC}
	read := func() (map[string]string, error) { return ids, nil }
	s.Host = IDKeyedHost{Host: h, IDs: read, Writable: func(context.Context) (map[string]string, error) { return read() }}
	for _, peer := range []string{"b", "c"} {
		plan, err := s.Prepare(ctx, fixtureYards(h), Change{Link: &Link{A: "a", B: peer}})
		if err == nil {
			err = s.Apply(ctx, plan)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	h.Snapshot.Yards[2] = ObservedYard{Yard: h.Snapshot.Yards[2].Yard, ACL: h.Snapshot.Yards[2].ACL}
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("yard start = %v", err)
	}
	s.Host = IDKeyedHost{Host: h, IDs: func() (map[string]string, error) { return map[string]string{"a": idA, "b": idB}, nil }}
	s.UseApprovedIngress = true
	for _, yard := range fixtureYards(h)[:2] {
		if err := s.WithStart(ctx, yard, func() error { return nil }); err != nil {
			t.Fatalf("boot start of %s = %v", yard.Name, err)
		}
	}
	rules := h.Snapshot.Yards[0].ACL.Ingress
	for name, drifted := range map[string][]Rule{
		"extra":    append(slices.Clone(rules), Rule{Action: "allow", State: "enabled", Source: "10.80.0.99/32"}),
		"repeated": append(slices.Clone(rules), rules[0]),
		"replaced": append(slices.Clone(rules[1:]), rules[1]),
	} {
		h.Snapshot.Yards[0].ACL.Ingress = drifted
		if err := startRefusal(s, h); !errors.Is(err, ErrNotConverged) {
			t.Fatalf("boot start with an %s rule = %v", name, err)
		}
	}
}

// Reconcile repairs the existing yards, a new yard gets another address than
// the reserved one, and a new link cannot name the missing yard.
func TestPlansKeepTheAddressOfAMissingProject(t *testing.T) {
	ctx := context.Background()
	h, s, _ := missingProjectHost(t)
	fresh := cloneValue(h.Snapshot.Yards[1])
	fresh.Yard = Yard{Name: "d", Project: "subyard-d", Instance: "yard-d", Network: "incusbr0"}
	fresh.IPv4, fresh.MAC, fresh.ACL = "", "", ACL{Name: ACLName(fresh.Yard)}
	fresh.ProjectConfig = map[string]string{"restricted": "true"}
	fresh.ProfileDevices = map[string]map[string]string{"eth0": {"type": "nic", "network": "incusbr0", "name": "eth0"}}
	fresh.InstanceInfo.Status = "Stopped"
	h.Snapshot.Yards = append(h.Snapshot.Yards, fresh)
	h.Snapshot.Yards[1].ProjectConfig["restricted.networks.access"] = "foreign"
	// Of this bridge only .13 and .14 are free.
	h.Snapshot.Networks["incusbr0"].Config["ipv4.address"] = "10.80.0.9/29"

	status, err := s.Status(ctx, fixtureYards(h))
	if err != nil || status.Converged || !status.Drifted || !strings.HasPrefix(status.Diagnostic, missingC+"; the network settings of ") {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if _, err := s.Prepare(ctx, fixtureYards(h), Change{Link: &Link{A: "a", B: "c"}}); err == nil || err.Error() != missingC {
		t.Fatalf("link to the missing yard = %v", err)
	}
	saved := cloneValue(h.Stored.Policy.Bindings[2])
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{})
	if err == nil {
		err = s.Apply(ctx, plan)
	}
	if err != nil {
		t.Fatal(err)
	}
	policy := h.Stored.Policy
	if len(policy.Bindings) != 4 || !reflect.DeepEqual(policy.Bindings[2], saved) || policy.Bindings[3].IPv4 != "10.80.0.13" ||
		h.Snapshot.Yards[1].ProjectConfig["restricted.networks.access"] != "incusbr0" {
		t.Fatalf("reconciled bindings = %+v", policy.Bindings)
	}
}

// Disabling isolation removes the ACL of the missing yard with the others.
func TestIsolationOffBesideAMissingProject(t *testing.T) {
	ctx := context.Background()
	h, s, _ := missingProjectHost(t)
	off := false
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{Isolation: &off})
	if err == nil {
		err = s.Apply(ctx, plan)
	}
	if err != nil || h.Stored.Policy.AppliedIsolation || h.Snapshot.Yards[2].ACL.Exists {
		t.Fatalf("isolation off = %v, policy %+v", err, h.Stored.Policy)
	}
}
