package yardnetwork

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// SchemaIDKeyed is a policy that names yards by stable yard ID instead of
// name, so a yard keeps its links, binding and network ACL across a rename.
const SchemaIDKeyed = 2

// IDKeyedHost translates a policy keyed by yard ID at the host boundary.
type IDKeyedHost struct {
	Host
	// IDs maps each local yard name to its stable yard ID.
	IDs func() (map[string]string, error)
	// Writable, when set, maps the yards this host keys by ID on write: a
	// policy write keys them by ID and a network ACL write labels their ACL
	// with the ID. Without it a write keeps the keys the stored policy has.
	Writable func(context.Context) (map[string]string, error)
}

// LocalWritableIDs keys by ID only the yards whose identity record and
// instance markers name the same ID, so the boot reconciler, which reads
// only the markers, maps every ID key back to its yard.
func LocalWritableIDs(local func() (map[string]string, error), inventory ports.InstanceInventory) func(context.Context) (map[string]string, error) {
	return func(ctx context.Context) (map[string]string, error) {
		ids, err := local()
		if err != nil {
			return nil, err
		}
		marked, err := InstanceYardIDs(ctx, inventory)()
		if err != nil {
			return nil, err
		}
		writable := map[string]string{}
		for name, id := range ids {
			if marked[name] == id {
				writable[name] = id
			}
		}
		return writable, nil
	}
}

func (host IDKeyedHost) ReadPolicy(ctx context.Context) (StoredPolicy, error) {
	stored, err := host.Host.ReadPolicy(ctx)
	if err != nil {
		return stored, err
	}
	stored.Policy, err = host.rekey(stored.Policy, true)
	return stored, err
}

// WritePolicy writes the policy keyed by ID for the yards the stored policy
// already names by ID and for the writable yards; any other yard keeps its
// name.
func (host IDKeyedHost) WritePolicy(ctx context.Context, observed StoredPolicy, desired Policy) (StoredPolicy, error) {
	writable := map[string]string{}
	if host.Writable != nil {
		var err error
		if writable, err = host.Writable(ctx); err != nil {
			return StoredPolicy{}, fmt.Errorf("read stable yard IDs for the network policy: %w", err)
		}
	}
	if desired.Schema != SchemaIDKeyed && slices.ContainsFunc(policyKeys(desired), func(name string) bool { return writable[name] != "" }) {
		desired.Schema = SchemaIDKeyed
	}
	desired, err := host.rekeyStored(desired, observed, writable)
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
// ID as labelled with its name. It reads the IDs only when an observed label
// has the ID form.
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
			observed.ACL.IDLabel = label
		}
	}
	return snapshot, nil
}

// rekeyStored maps policy back to IDs for the yards whose IDs the stored
// content already holds and for the writable ones.
func (host IDKeyedHost) rekeyStored(policy Policy, observed StoredPolicy, writable map[string]string) (Policy, error) {
	if policy.Schema != SchemaIDKeyed {
		return policy, nil
	}
	present := map[string]bool{}
	if observed.Content != "" || observed.Pairs != "" || observed.Services != "" {
		stored, err := DecodeStored([]byte(observed.Content), []byte(observed.Pairs), []byte(observed.Services))
		if err != nil {
			return Policy{}, err
		}
		for _, key := range policyKeys(stored) {
			present[key] = true
		}
	}
	return host.rekeyWith(policy, func(name, id string) bool { return present[id] || writable[name] == id })
}

// WriteNetworkACL labels a writable yard's network ACL with its stable ID.
// Without writable IDs, as at boot, it keeps the stable-ID label it read.
func (host IDKeyedHost) WriteNetworkACL(ctx context.Context, acl ACL) error {
	if name := acl.Config[aclYardLabel]; host.Writable != nil && name != "" {
		writable, err := host.Writable(ctx)
		if err != nil {
			return fmt.Errorf("read stable yard IDs for network ACL labels: %w", err)
		}
		if id := writable[name]; id != "" {
			acl.Config = maps.Clone(acl.Config)
			acl.Config[aclYardLabel] = id
		}
	} else if name != "" && acl.IDLabel != "" {
		acl.Config = maps.Clone(acl.Config)
		acl.Config[aclYardLabel] = acl.IDLabel
	}
	return host.Host.WriteNetworkACL(ctx, acl)
}

// policyKeys lists every yard key of a policy.
func policyKeys(policy Policy) []string {
	keys := slices.Concat(policy.PendingStart, policy.Removing)
	for _, link := range policy.Links {
		keys = append(keys, link.A, link.B)
	}
	for _, pair := range policy.Pairs {
		keys = append(keys, pair.From, pair.To)
	}
	for _, service := range policy.Services {
		keys = append(keys, service.From)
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
	policy.Pairs = slices.Clone(policy.Pairs)
	for index := range policy.Pairs {
		policy.Pairs[index].From, policy.Pairs[index].To = key(policy.Pairs[index].From), key(policy.Pairs[index].To)
	}
	policy.Services = slices.Clone(policy.Services)
	for index := range policy.Services {
		policy.Services[index].From = key(policy.Services[index].From)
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

// ACLLabel reports the owner label of a yard's network ACL: its ID, its name,
// or "" without an ACL, and whether the yard runs.
func (host IDKeyedHost) ACLLabel(ctx context.Context, yard Yard) (label string, running bool, err error) {
	snapshot, err := host.Host.InspectNetwork(ctx, []Yard{yard})
	if err != nil {
		return "", false, err
	}
	for _, observed := range snapshot.Yards {
		if observed.Name == yard.Name && observed.ACL.Exists {
			return observed.ACL.Config[aclYardLabel], observed.InstanceFound && strings.EqualFold(observed.InstanceInfo.Status, "running"), nil
		}
	}
	return "", false, nil
}

// RelabelStopped labels a stopped writable yard's network ACL that still
// carries the yard name with the yard's stable ID. Incus updates no ACL that
// a NIC of a restricted project references, running or not, so the yard's
// NIC drops its ACL reference for the write and gets it back afterwards; a
// NIC without a reference stays without one. guard, when set, runs before the
// first host write. A running yard keeps its label until it next starts. An
// interrupted relabel leaves the stopped yard without its ACL reference; the
// start's restore of an applied policy gives it back. The caller holds the
// host network lock.
func (host IDKeyedHost) RelabelStopped(ctx context.Context, yard Yard, guard func(context.Context) error) error {
	if host.Writable == nil {
		return nil
	}
	observed, found, err := host.observeManagedACL(ctx, yard)
	if err != nil || !found || observed.InstanceFound && !strings.EqualFold(observed.InstanceInfo.Status, "stopped") {
		return err
	}
	writable, err := host.Writable(ctx)
	if err != nil {
		return fmt.Errorf("read stable yard IDs for the network policy: %w", err)
	}
	if id := writable[yard.Name]; id == "" || observed.ACL.Config[aclYardLabel] != yard.Name {
		return nil
	}
	if guard != nil {
		if err := guard(ctx); err != nil {
			return err
		}
	}
	attached := observed.ProfileDevices["eth0"]
	detached, err := detachACLReference(ctx, host.Host, observed)
	if err != nil {
		return err
	}
	if detached {
		if observed, _, err = host.observeManagedACL(ctx, yard); err != nil {
			return err
		}
	}
	if err := host.WriteNetworkACL(ctx, observed.ACL); err != nil {
		return err
	}
	if !detached {
		return nil
	}
	if observed, _, err = host.observeManagedACL(ctx, yard); err != nil {
		return err
	}
	return host.Host.WriteProfileNIC(ctx, observed, attached)
}

// detachACLReference drops a stopped yard NIC's reference to its ACL, which
// Incus requires before it updates the ACL, and reports whether it did.
func detachACLReference(ctx context.Context, host Host, observed ObservedYard) (bool, error) {
	nic := observed.ProfileDevices["eth0"]
	if nic["security.acls"] == "" {
		return false, nil
	}
	nic = maps.Clone(nic)
	delete(nic, "security.acls")
	return true, host.WriteProfileNIC(ctx, observed, nic)
}

func (host IDKeyedHost) observeManagedACL(ctx context.Context, yard Yard) (ObservedYard, bool, error) {
	snapshot, err := host.Host.InspectNetwork(ctx, []Yard{yard})
	if err != nil {
		return ObservedYard{}, false, err
	}
	for _, observed := range snapshot.Yards {
		if observed.Name == yard.Name && observed.ACL.Exists && observed.ACL.Config["user.subyard.managed"] == "true" {
			return observed, true, nil
		}
	}
	return ObservedYard{}, false, nil
}
