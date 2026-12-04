package yardnetwork

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func renameFixturePolicy() Policy {
	nic := map[string]string{"type": "nic", "network": "incusbr0"}
	return Policy{Schema: SchemaVersion, Isolation: true, AppliedIsolation: true, Revision: 4, AppliedRevision: 4,
		Links: []Link{{A: "alpha", B: "mid"}, {A: "mid", B: "zulu"}},
		Bindings: []Binding{
			{Yard: Yard{Name: "alpha", Project: "subyard-alpha", Instance: "yard-alpha", Network: "incusbr0"}, IPv4: "10.80.0.10", MAC: "00:16:3e:00:00:10", OriginalNIC: nic},
			{Yard: Yard{Name: "mid", Project: "subyard-mid", Instance: "yard-mid", Network: "incusbr0"}, IPv4: "10.80.0.11", MAC: "00:16:3e:00:00:11", OriginalNIC: nic},
		},
		PendingStart: []string{"mid"}}
}

func TestPolicyRenameYardMovesLinksBindingAndPendingNames(t *testing.T) {
	policy := renameFixturePolicy()
	changed, err := policy.RenameYard("mid", "aaa")
	if err != nil || !changed {
		t.Fatalf("rename: changed=%v err=%v", changed, err)
	}
	// Links stay canonical and sorted under the new name.
	if want := []Link{{A: "aaa", B: "alpha"}, {A: "aaa", B: "zulu"}}; !slices.Equal(policy.Links, want) {
		t.Fatalf("links = %v, want %v", policy.Links, want)
	}
	binding, found := policy.binding("aaa")
	if !found || binding.Yard.Project != "subyard-mid" || binding.Yard.Instance != "yard-mid" || binding.IPv4 != "10.80.0.11" {
		t.Fatalf("binding did not keep its native identity: %+v %v", binding, found)
	}
	if policy.Mentions("mid") || !slices.Equal(policy.PendingStart, []string{"aaa"}) {
		t.Fatalf("old name survived: %+v", policy)
	}
	if policy.Revision != 4 || policy.AppliedRevision != 4 {
		t.Fatalf("a relabel changed the enforced revision: %+v", policy)
	}
	again, err := policy.RenameYard("mid", "aaa")
	if err != nil || again {
		t.Fatalf("a renamed policy changed again: %v %v", again, err)
	}
}

func TestPolicyRenameRefusesAnOccupiedNameAndARemovedYard(t *testing.T) {
	policy := renameFixturePolicy()
	policy.Removing = []string{"alpha"}
	err := policy.RenameRefusal("alpha", "zulu")
	if err == nil || !strings.Contains(err.Error(), "already names yard zulu") || !strings.Contains(err.Error(), "yard alpha is being removed") {
		t.Fatalf("refusals = %v", err)
	}
	if err := policy.RenameRefusal("mid", "fresh"); err != nil {
		t.Fatalf("free name refused: %v", err)
	}
	var conflict *RenameConflict
	if changed, err := policy.RenameYard("mid", "zulu"); changed || !errors.As(err, &conflict) || conflict.Old != "mid" || conflict.Renamed != "zulu" {
		t.Fatalf("rename onto a linked name = %v, %v", changed, err)
	}
}

// renameIsolated applies isolation with a link from a to b, as a running
// host has it: every ACL is referenced by its yard's restricted-project NIC,
// so the memory host refuses any ACL write while the yard runs.
func renameIsolated(t *testing.T) (*memoryHost, Service) {
	t.Helper()
	h := newMemoryHost()
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on, Link: &Link{A: "a", B: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if h.snapshot.Yards[1].ProfileDevices["eth0"]["security.acls"] != ACLName(h.snapshot.Yards[1].Yard) {
		t.Fatalf("isolated NIC does not reference its ACL: %v", h.snapshot.Yards[1].ProfileDevices)
	}
	h.events = nil
	return h, s
}

// renameRegistration renames the yard as its registration does at the commit
// point, before the network step; its native project, instance and ACL stay.
func renameRegistration(h *memoryHost, old, renamed string) {
	for index := range h.snapshot.Yards {
		if h.snapshot.Yards[index].Name == old {
			h.snapshot.Yards[index].Name = renamed
		}
	}
}

func TestServiceRenameOfAnIsolatedYardLeavesItsAttachedACLAlone(t *testing.T) {
	h, s := renameIsolated(t)
	ctx := context.Background()
	if found, err := s.InspectRename(ctx, "b", "r"); err != nil || !found {
		t.Fatalf("preflight: found=%v err=%v", found, err)
	}
	renameRegistration(h, "b", "r")
	if err := s.RenameYard(ctx, "b", "r"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(h.events, ",") != "policy" {
		t.Fatalf("rename changed more than the policy: %v", h.events)
	}
	if binding, _ := h.stored.Policy.binding("r"); binding.ACLLabel != "b" || h.snapshot.Yards[1].ACL.Config["user.subyard.yard"] != "b" {
		t.Fatalf("binding %+v, ACL %v", binding, h.snapshot.Yards[1].ACL.Config)
	}
	// A resumed rename converges without another write.
	if err := s.RenameYard(ctx, "b", "r"); err != nil || len(h.events) != 1 {
		t.Fatalf("resume = %v, events %v", err, h.events)
	}
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{})
	if err != nil || plan.Changed {
		t.Fatalf("renamed isolated yard is not converged: changed=%v err=%v", plan.Changed, err)
	}
	if err := s.Check(ctx, h.snapshot.Yards[1].Yard); err != nil {
		t.Fatalf("start check of the renamed yard = %v", err)
	}
	// Reconcile rewrites the ACL with the yard stopped and detached, moves the
	// label and forgets the former one; a later rename records the label the
	// ACL then carries.
	reconcile := func(name string) {
		t.Helper()
		plan, err := s.Prepare(ctx, fixtureYards(h), Change{RewriteFormerACLLabels: true})
		if err != nil || !plan.Physical || len(plan.Updates) != 1 || plan.Updates[0].Yard.Name != name {
			t.Fatalf("reconcile plan = %+v, %v", plan.Updates, err)
		}
		if err := s.Apply(ctx, plan); err != nil {
			t.Fatal(err)
		}
		binding, _ := h.stored.Policy.binding(name)
		if label := h.snapshot.Yards[1].ACL.Config["user.subyard.yard"]; label != name || binding.ACLLabel != "" {
			t.Fatalf("rewritten ACL label = %q, binding %+v", label, binding)
		}
		if plan, err := s.Prepare(ctx, fixtureYards(h), Change{RewriteFormerACLLabels: true}); err != nil || plan.Changed {
			t.Fatalf("second reconcile changed = %v, %v", plan.Changed, err)
		}
	}
	reconcile("r")
	h.events = nil
	renameRegistration(h, "r", "b")
	if err := s.RenameYard(ctx, "r", "b"); err != nil {
		t.Fatal(err)
	}
	if binding, _ := h.stored.Policy.binding("b"); binding.ACLLabel != "r" {
		t.Fatalf("rename back recorded %+v", binding)
	}
	if plan, err := s.Prepare(ctx, fixtureYards(h), Change{}); err != nil || plan.Changed {
		t.Fatalf("renamed back yard is not converged: changed=%v err=%v", plan.Changed, err)
	}
	reconcile("b")
}

func TestServiceInspectRenameCollectsEveryRefusal(t *testing.T) {
	h, s := renameIsolated(t)
	h.snapshot.Yards[1].ACL.Config["user.subyard.yard"] = "other"
	found, err := s.InspectRename(context.Background(), "b", "a")
	if !found || err == nil || !strings.Contains(err.Error(), "already names yard a") || !strings.Contains(err.Error(), "ACL name is owned by another policy") {
		t.Fatalf("refusals: found=%v err=%v", found, err)
	}
	if len(h.events) != 0 {
		t.Fatalf("preflight wrote: %v", h.events)
	}
	if found, err := s.InspectRename(context.Background(), "c", "fresh"); !found || err != nil {
		t.Fatalf("bound yard c: found=%v err=%v", found, err)
	}
	if found, err := s.InspectRename(context.Background(), "unlinked", "fresh"); found || err != nil {
		t.Fatalf("an unlinked yard needs the network step: %v %v", found, err)
	}
}

// An apply that rewrote the ACL under the new name but stopped before its
// policy write leaves a resolved label: starts stay converged, and reconcile
// forgets it with a policy write alone.
func TestReconcileForgetsAFormerACLLabelTheACLNoLongerCarries(t *testing.T) {
	h, s := renameIsolated(t)
	ctx := context.Background()
	renameRegistration(h, "b", "r")
	if err := s.RenameYard(ctx, "b", "r"); err != nil {
		t.Fatal(err)
	}
	h.snapshot.Yards[1].ACL.Config["user.subyard.yard"] = "r"
	if plan, err := s.Prepare(ctx, fixtureYards(h), Change{}); err != nil || plan.Changed {
		t.Fatalf("start check with a resolved label: changed=%v err=%v", plan.Changed, err)
	}
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{RewriteFormerACLLabels: true})
	if err != nil || !plan.Changed || plan.Physical {
		t.Fatalf("reconcile plan: changed=%v physical=%v err=%v", plan.Changed, plan.Physical, err)
	}
	h.events = nil
	if err := s.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if binding, _ := h.stored.Policy.binding("r"); binding.ACLLabel != "" || strings.Contains(strings.Join(h.events, ","), "stop") {
		t.Fatalf("binding %+v, events %v", binding, h.events)
	}
	if plan, err := s.Prepare(ctx, fixtureYards(h), Change{RewriteFormerACLLabels: true}); err != nil || plan.Changed {
		t.Fatalf("second reconcile changed=%v err=%v", plan.Changed, err)
	}
}
