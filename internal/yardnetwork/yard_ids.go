package yardnetwork

import (
	"context"
	"fmt"
	"slices"
)

// SchemaIDKeyed is a policy that names yards by stable yard ID instead of
// name. This release reads it as names and writes it back keyed by ID, so a
// later release can move the policy to IDs and still roll back here.
const SchemaIDKeyed = 2

// IDKeyedHost translates a policy keyed by yard ID at the host boundary.
type IDKeyedHost struct {
	Host
	// IDs maps each local yard name to its stable yard ID.
	IDs func() (map[string]string, error)
}

func (host IDKeyedHost) ReadPolicy(ctx context.Context) (StoredPolicy, error) {
	stored, err := host.Host.ReadPolicy(ctx)
	if err != nil {
		return stored, err
	}
	stored.Policy, err = host.rekey(stored.Policy, true)
	return stored, err
}

func (host IDKeyedHost) WritePolicy(ctx context.Context, observed StoredPolicy, desired Policy) (StoredPolicy, error) {
	desired, err := host.rekey(desired, false)
	if err != nil {
		return StoredPolicy{}, err
	}
	stored, err := host.Host.WritePolicy(ctx, observed, desired)
	if err != nil {
		return stored, err
	}
	stored.Policy, err = host.rekey(stored.Policy, true)
	return stored, err
}

// rekey maps an ID-keyed policy to names, or back to IDs. A key without a
// local yard stays as it is; a yard name never has the ID form.
func (host IDKeyedHost) rekey(policy Policy, toNames bool) (Policy, error) {
	if policy.Schema != SchemaIDKeyed {
		return policy, nil
	}
	ids, err := host.IDs()
	if err != nil {
		return Policy{}, fmt.Errorf("read stable yard IDs for the network policy: %w", err)
	}
	keys := make(map[string]string, len(ids))
	for name, id := range ids {
		if toNames {
			keys[id] = name
		} else {
			keys[name] = id
		}
	}
	key := func(value string) string {
		if mapped, found := keys[value]; found {
			return mapped
		}
		return value
	}
	policy.Links = slices.Clone(policy.Links)
	for index, link := range policy.Links {
		policy.Links[index] = Link{A: key(link.A), B: key(link.B)}
	}
	policy.Bindings = slices.Clone(policy.Bindings)
	for index := range policy.Bindings {
		policy.Bindings[index].Yard.Name = key(policy.Bindings[index].Yard.Name)
	}
	for _, names := range []*[]string{&policy.PendingStart, &policy.Removing} {
		*names = slices.Clone(*names)
		for index, name := range *names {
			(*names)[index] = key(name)
		}
	}
	return policy, policy.normalize()
}
