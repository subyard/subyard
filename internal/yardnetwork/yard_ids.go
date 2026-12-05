package yardnetwork

import (
	"context"
	"fmt"
	"maps"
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

// WritePolicy writes an ID-keyed policy back with an ID only for the yards
// the stored policy already names by ID; a yard it names by name, and a new
// entry, keep the name. The release that keys the policy by ID decides which
// yards its readers can map, so this release never adds an ID key.
func (host IDKeyedHost) WritePolicy(ctx context.Context, observed StoredPolicy, desired Policy) (StoredPolicy, error) {
	desired, err := host.rekeyStored(desired, observed.Content)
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

// InspectNetwork reads a yard's network ACL labelled with that yard's stable
// ID as labelled with its name: the release that keys the policy by ID labels
// ACLs by ID. It reads the IDs only when an observed label has the ID form.
func (host IDKeyedHost) InspectNetwork(ctx context.Context, yards []Yard) (Snapshot, error) {
	snapshot, err := host.Host.InspectNetwork(ctx, yards)
	if err != nil {
		return snapshot, err
	}
	var ids map[string]string
	snapshot.Yards = slices.Clone(snapshot.Yards)
	for index := range snapshot.Yards {
		observed := &snapshot.Yards[index]
		label := observed.ACL.Config[aclYardLabel]
		// A label equal to the yard name needs no identity record, also for
		// a yard whose name has the ID form.
		if !observed.ACL.Exists || label == observed.Name || !domain.YardIDShape(label) {
			continue
		}
		if ids == nil {
			if ids, err = host.IDs(); err != nil {
				return Snapshot{}, fmt.Errorf("read stable yard IDs for network ACL labels: %w", err)
			}
		}
		if ids[observed.Name] == label {
			observed.ACL.Config = maps.Clone(observed.ACL.Config)
			observed.ACL.Config[aclYardLabel] = observed.Name
		}
	}
	return snapshot, nil
}

// rekeyStored maps policy back to IDs for the yards whose IDs the stored
// content already holds.
func (host IDKeyedHost) rekeyStored(policy Policy, content string) (Policy, error) {
	if policy.Schema != SchemaIDKeyed {
		return policy, nil
	}
	stored, err := Decode([]byte(content))
	if err != nil {
		return Policy{}, err
	}
	present := map[string]bool{}
	for _, key := range policyKeys(stored) {
		present[key] = true
	}
	return host.rekeyWith(policy, func(name, id string) bool { return present[id] })
}

// policyKeys lists every yard key of a policy.
func policyKeys(policy Policy) []string {
	keys := slices.Concat(policy.PendingStart, policy.Removing)
	for _, link := range policy.Links {
		keys = append(keys, link.A, link.B)
	}
	for _, binding := range policy.Bindings {
		keys = append(keys, binding.Yard.Name)
	}
	return keys
}

// rekey maps an ID-keyed policy to names, or back to IDs. A key that names no
// known yard stays as it is: yard names are refused in the ID form, so such a
// key cannot be mistaken for a name.
func (host IDKeyedHost) rekey(policy Policy, toNames bool) (Policy, error) {
	if !toNames {
		return host.rekeyWith(policy, func(string, string) bool { return true })
	}
	if policy.Schema != SchemaIDKeyed {
		return policy, nil
	}
	ids, err := host.IDs()
	if err != nil {
		return Policy{}, fmt.Errorf("read stable yard IDs for the network policy: %w", err)
	}
	keys := make(map[string]string, len(ids))
	for name, id := range ids {
		keys[id] = name
	}
	return rekeyPolicy(policy, keys)
}

// rekeyWith maps names to IDs for the yards that keep selects.
func (host IDKeyedHost) rekeyWith(policy Policy, keep func(name, id string) bool) (Policy, error) {
	if policy.Schema != SchemaIDKeyed {
		return policy, nil
	}
	ids, err := host.IDs()
	if err != nil {
		return Policy{}, fmt.Errorf("read stable yard IDs for the network policy: %w", err)
	}
	keys := make(map[string]string, len(ids))
	for name, id := range ids {
		if keep(name, id) {
			keys[name] = id
		}
	}
	return rekeyPolicy(policy, keys)
}

func rekeyPolicy(policy Policy, keys map[string]string) (Policy, error) {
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
