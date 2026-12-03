package yardnetwork

import (
	"context"
	"errors"
	"fmt"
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

type renameACLHost struct {
	*memoryHost
	labels map[string]string
	fail   bool
}

func (h *renameACLHost) InspectNetworkACLOwner(_ context.Context, name, old, renamed string) error {
	if label, ok := h.labels[name]; ok && label != old && label != renamed {
		return fmt.Errorf("network ACL %s belongs to yard %s", name, label)
	}
	return nil
}

func (h *renameACLHost) RelabelNetworkACLOwner(ctx context.Context, name, old, renamed string) error {
	if h.fail {
		h.fail = false
		return fmt.Errorf("injected ACL failure")
	}
	if err := h.InspectNetworkACLOwner(ctx, name, old, renamed); err != nil {
		return err
	}
	if _, ok := h.labels[name]; ok {
		h.labels[name] = renamed
	}
	h.events = append(h.events, "acl:"+name)
	return nil
}

func TestServiceRenameYardConvergesAcrossAnInterruptedACLRelabel(t *testing.T) {
	memory := newMemoryHost()
	memory.stored.Policy = renameFixturePolicy()
	mid := ACLName(Yard{Name: "mid", Project: "subyard-mid", Instance: "yard-mid", Network: "incusbr0"})
	host := &renameACLHost{memoryHost: memory, labels: map[string]string{mid: "mid"}, fail: true}
	lock := &memoryLock{}
	service := Service{Host: host, Lock: lock}

	found, err := service.InspectRename(context.Background(), "mid", "renamed")
	if err != nil || !found {
		t.Fatalf("preflight: found=%v err=%v", found, err)
	}
	if err := service.RenameYard(context.Background(), "mid", "renamed"); err == nil {
		t.Fatal("injected ACL failure was lost")
	}
	if lock.held {
		t.Fatal("the host network lock was not released")
	}
	if !memory.stored.Policy.Mentions("renamed") || host.labels[mid] != "mid" {
		t.Fatalf("policy write or ACL label in the wrong state: %+v %v", memory.stored.Policy, host.labels)
	}
	// A resumed rename finds the policy moved and relabels only the ACL.
	if err := service.RenameYard(context.Background(), "mid", "renamed"); err != nil {
		t.Fatal(err)
	}
	if host.labels[mid] != "renamed" || countEvents(memory.events, "policy") != 1 {
		t.Fatalf("resume did not converge with one policy write: %v %v", host.labels, memory.events)
	}
	if found, err := service.InspectRename(context.Background(), "mid", "renamed"); err != nil || found {
		t.Fatalf("finished rename still names the old yard: %v %v", found, err)
	}
}

func TestServiceInspectRenameCollectsEveryRefusal(t *testing.T) {
	memory := newMemoryHost()
	memory.stored.Policy = renameFixturePolicy()
	mid := ACLName(Yard{Name: "mid", Project: "subyard-mid", Instance: "yard-mid", Network: "incusbr0"})
	host := &renameACLHost{memoryHost: memory, labels: map[string]string{mid: "other"}}
	found, err := Service{Host: host, Lock: &memoryLock{}}.InspectRename(context.Background(), "mid", "alpha")
	if !found || err == nil || !strings.Contains(err.Error(), "already names yard alpha") || !strings.Contains(err.Error(), "belongs to yard other") {
		t.Fatalf("refusals: found=%v err=%v", found, err)
	}
	if len(memory.events) != 0 {
		t.Fatalf("preflight wrote: %v", memory.events)
	}
	if found, err := (Service{Host: host}).InspectRename(context.Background(), "unlinked", "fresh"); found || err != nil {
		t.Fatalf("an unlinked yard needs the network step: %v %v", found, err)
	}
}

func countEvents(events []string, event string) int {
	count := 0
	for _, candidate := range events {
		if candidate == event {
			count++
		}
	}
	return count
}
