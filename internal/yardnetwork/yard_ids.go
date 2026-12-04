package yardnetwork

import (
	"context"
	"fmt"
	"slices"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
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

// InstanceYardIDs maps yard names to stable IDs from the markers on managed
// instances, for the boot reconciler, which reads no operator settings. A
// name whose instances carry different IDs is left out.
func InstanceYardIDs(ctx context.Context, inventory ports.InstanceInventory) func() (map[string]string, error) {
	return func() (map[string]string, error) {
		instances, err := inventory.ListInstances(ctx)
		if err != nil {
			return nil, err
		}
		ids, conflicting := map[string]string{}, map[string]bool{}
		for _, instance := range instances {
			name, id := instance.Config["user.subyard.name"], instance.Config[domain.YardIDKey]
			if instance.Config["user.subyard.managed"] != "true" || name == "" || !domain.YardIDShape(id) {
				continue
			}
			if known, found := ids[name]; found && known != id {
				conflicting[name] = true
			}
			ids[name] = id
		}
		for name := range conflicting {
			delete(ids, name)
		}
		return ids, nil
	}
}

// rekey maps an ID-keyed policy to names, or back to IDs. A key that names no
// known yard stays as it is: yard names are refused in the ID form, so such a
// key cannot be mistaken for a name.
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
