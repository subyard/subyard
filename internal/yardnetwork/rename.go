package yardnetwork

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Subyard/Subyard/internal/domain"
)

// Mentions reports whether the policy names the yard in a link, a binding or
// a pending start or removal.
func (policy Policy) Mentions(name string) bool {
	return slices.ContainsFunc(policy.Links, func(link Link) bool { return link.A == name || link.B == name }) ||
		slices.ContainsFunc(policy.Bindings, func(binding Binding) bool { return binding.Yard.Name == name }) ||
		slices.Contains(policy.PendingStart, name) || slices.Contains(policy.Removing, name)
}

// aclLabel is the former name a yard's network ACL may still carry.
func (policy Policy) aclLabel(name string) string {
	binding, _ := policy.binding(name)
	return binding.ACLLabel
}

// binding returns the saved binding of a yard.
func (policy Policy) binding(name string) (Binding, bool) {
	index := slices.IndexFunc(policy.Bindings, func(binding Binding) bool { return binding.Yard.Name == name })
	if index < 0 {
		return Binding{}, false
	}
	return policy.Bindings[index], true
}

// RenameRefusal is the rename preflight: the new name must be free in the
// policy and the yard must not be leaving it.
func (policy Policy) RenameRefusal(old, renamed string) error {
	var refusals []error
	if policy.Mentions(renamed) {
		refusals = append(refusals, fmt.Errorf("the network policy already names yard %s; run yard network unlink or finish its teardown first", renamed))
	}
	if slices.Contains(policy.Removing, old) {
		refusals = append(refusals, fmt.Errorf("yard %s is being removed from the network policy; finish its teardown first", old))
	}
	return domain.CollectRefusals(refusals...)
}

// RenameConflict is a policy that names both the old and the new name of a
// renamed yard. Prepare refuses it; after the commit point only an
// out-of-band policy edit leads here, and the rename records it as a finding.
type RenameConflict struct{ Old, Renamed string }

func (conflict *RenameConflict) Error() string {
	return fmt.Sprintf("the network policy names both yard %s and yard %s", conflict.Old, conflict.Renamed)
}

// RenameYard moves every policy reference of old to renamed. Links stay
// canonical, and the enforced revision is unchanged: the native project,
// instance, address and ACL a binding enforces keep their identity. A policy
// that already names only renamed is unchanged.
func (policy *Policy) RenameYard(old, renamed string) (bool, error) {
	if !policy.Mentions(old) {
		return false, nil
	}
	if policy.Mentions(renamed) {
		return false, &RenameConflict{Old: old, Renamed: renamed}
	}
	next := *policy
	next.Links = make([]Link, 0, len(policy.Links))
	for _, link := range policy.Links {
		a, b := link.A, link.B
		if a == old {
			a = renamed
		}
		if b == old {
			b = renamed
		}
		next.Links = append(next.Links, Link{A: a, B: b})
	}
	next.Bindings = slices.Clone(policy.Bindings)
	for index := range next.Bindings {
		if next.Bindings[index].Yard.Name == old {
			// The ACL keeps the label it was written with until its next
			// rewrite; a rename back to that name needs none.
			binding := &next.Bindings[index]
			binding.Yard.Name = renamed
			binding.ACLLabel = old
		}
	}
	rename := func(names []string) []string {
		names = slices.Clone(names)
		for index, name := range names {
			if name == old {
				names[index] = renamed
			}
		}
		return names
	}
	next.PendingStart, next.Removing = rename(policy.PendingStart), rename(policy.Removing)
	if err := next.normalize(); err != nil {
		return false, err
	}
	*policy = next
	return true, nil
}

// InspectRename is the read-only preflight of RenameYard: whether the policy
// names old, and every refusal the rename would meet, collected
// independently.
func (s Service) InspectRename(ctx context.Context, old, renamed string) (bool, error) {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return false, fmt.Errorf("read the network policy: %w", err)
	}
	if !stored.Policy.Mentions(old) {
		return false, nil
	}
	refusals := []error{stored.Policy.RenameRefusal(old, renamed)}
	if binding, found := stored.Policy.binding(old); found {
		observed, err := s.observeRaw(ctx, binding.Yard)
		if err != nil {
			err = fmt.Errorf("inspect the network of yard %s: %w", old, err)
		} else {
			err = validateACLOwner(observed, binding.ACLLabel)
		}
		refusals = append(refusals, err)
	}
	return true, domain.CollectRefusals(refusals...)
}

// RenameYard moves the policy references of a renamed yard under the host
// network lock, with a write guarded by the policy ETag; a rerun after an
// interruption converges. It changes nothing in Incus: the ACL keeps its
// name and rules, and the binding records the label it still carries.
func (s Service) RenameYard(ctx context.Context, old, renamed string) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return fmt.Errorf("read the network policy: %w", err)
	}
	policy := stored.Policy
	former := policy.aclLabel(old)
	changed, err := policy.RenameYard(old, renamed)
	if err != nil {
		return err
	}
	// The binding records the label the ACL actually carries, which an ACL
	// rewrite since an earlier rename may have moved.
	if index := slices.IndexFunc(policy.Bindings, func(binding Binding) bool { return binding.Yard.Name == renamed }); index >= 0 {
		binding := &policy.Bindings[index]
		observed, err := s.observeRaw(ctx, binding.Yard)
		if err != nil {
			return fmt.Errorf("inspect the network of yard %s: %w", renamed, err)
		}
		// A label edited out of band to another name stays the old name's,
		// so the network planner reports the foreign ACL.
		label := binding.ACLLabel
		switch current := observed.ACL.Config["user.subyard.yard"]; {
		case !observed.ACL.Exists || current == renamed:
			label = ""
		case current == old || current != "" && current == former:
			label = current
		}
		if label != binding.ACLLabel {
			binding.ACLLabel = label
			changed = true
		}
	}
	if !changed {
		return nil
	}
	_, err = s.Host.WritePolicy(ctx, stored, policy)
	return err
}
