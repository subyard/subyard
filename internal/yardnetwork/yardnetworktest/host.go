// Package yardnetworktest is the canonical in-memory host network for tests
// of the network policy and its callers. It enforces the Incus network ACL
// rules that TestRealIncusNetworkACLContract asserts on real Incus in the
// p0:real-incus lane, for a yard's NIC in its own restricted project:
//
//   - an ACL that a NIC references cannot be updated, whether its yard is
//     stopped or running;
//   - an ACL that a NIC references cannot be deleted.
//
// It also holds the policy service to its own discipline: it changes no ACL
// of a yard that is not stopped and no profile NIC of a running yard, and
// starts a yard only after the policy's applied revision was recorded.
//
// Tests drive state through the exported fields and injected failures; they
// do not wrap its writes to relax these rules.
package yardnetworktest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Host is an in-memory yardnetwork.Host.
type Host struct {
	Stored   yardnetwork.StoredPolicy
	Snapshot yardnetwork.Snapshot
	// Events records each write: policy, acl, nic, start:NAME and stop:NAME.
	Events []string
	// FailACL fails the next ACL write.
	FailACL bool
	// FailPolicyAfterStart fails the next policy write that follows a start.
	FailPolicyAfterStart bool
	// FailInspect fails every network inspection.
	FailInspect error
	// Inspections counts the network inspections.
	Inspections int
	version     int
}

// NewHost returns a host with an empty policy and the snapshot.
func NewHost(snapshot yardnetwork.Snapshot) *Host {
	policy, _ := yardnetwork.Decode(nil)
	return &Host{Stored: yardnetwork.StoredPolicy{Policy: policy, ETag: "0"}, Snapshot: snapshot}
}

// Clone deep-copies a value through JSON, as a host round trip does.
func Clone[T any](v T) T {
	content, _ := json.Marshal(v)
	var result T
	_ = json.Unmarshal(content, &result)
	return result
}

func (h *Host) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return Clone(h.Stored), nil
}

func (h *Host) WritePolicy(_ context.Context, old yardnetwork.StoredPolicy, p yardnetwork.Policy) (yardnetwork.StoredPolicy, error) {
	if old.ETag != h.Stored.ETag {
		return yardnetwork.StoredPolicy{}, domain.ErrPlanStale
	}
	if h.FailPolicyAfterStart && len(h.Events) > 0 && strings.HasPrefix(h.Events[len(h.Events)-1], "start:") {
		h.FailPolicyAfterStart = false
		return yardnetwork.StoredPolicy{}, errors.New("injected restart acknowledgement failure")
	}
	h.version++
	content, pairs, services, err := yardnetwork.EncodeStored(p)
	if err != nil {
		return yardnetwork.StoredPolicy{}, err
	}
	h.Stored = yardnetwork.StoredPolicy{Policy: Clone(p), Content: string(content), Pairs: string(pairs), Services: string(services), ETag: fmt.Sprint(h.version)}
	h.Events = append(h.Events, "policy")
	return h.Stored, nil
}

// InspectNetwork lists the requested yards and, as Incus does, each yard with
// an instance; it refuses a request that contradicts the instance.
func (h *Host) InspectNetwork(_ context.Context, yards []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	h.Inspections++
	if h.FailInspect != nil {
		return yardnetwork.Snapshot{}, h.FailInspect
	}
	snapshot := Clone(h.Snapshot)
	snapshot.Instances = h.Snapshot.Instances
	for _, yard := range yards {
		if slices.ContainsFunc(snapshot.Yards, func(o yardnetwork.ObservedYard) bool {
			return o.InstanceFound && o.Name == yard.Name && o.Yard != yard
		}) {
			return yardnetwork.Snapshot{}, fmt.Errorf("managed network metadata for yard %q conflicts", yard.Name)
		}
	}
	snapshot.Yards = slices.DeleteFunc(snapshot.Yards, func(o yardnetwork.ObservedYard) bool {
		return !o.InstanceFound && !slices.Contains(yards, o.Yard)
	})
	return snapshot, nil
}

// Index returns the snapshot index of yard y.
func (h *Host) Index(y yardnetwork.Yard) int {
	for i, candidate := range h.Snapshot.Yards {
		if candidate.Yard == y {
			return i
		}
	}
	panic("unknown yard")
}

func (h *Host) WriteNetworkACL(_ context.Context, a yardnetwork.ACL) error {
	if h.FailACL {
		h.FailACL = false
		return errors.New("injected ACL write failure")
	}
	for _, y := range h.Snapshot.Yards {
		if y.ProfileDevices["eth0"]["security.acls"] == a.Name || (yardnetwork.ACLName(y.Yard) == a.Name && y.InstanceInfo.Status != "Stopped") {
			return errors.New("ACL changed with running or attached NIC")
		}
	}
	for i := range h.Snapshot.Yards {
		if yardnetwork.ACLName(h.Snapshot.Yards[i].Yard) == a.Name {
			a.Exists = true
			h.Snapshot.Yards[i].ACL = Clone(a)
			h.Events = append(h.Events, "acl")
			return nil
		}
	}
	return errors.New("unknown ACL")
}

func (h *Host) DeleteNetworkACL(_ context.Context, a yardnetwork.ACL) error {
	for i := range h.Snapshot.Yards {
		if h.Snapshot.Yards[i].ACL.Name == a.Name {
			if h.Snapshot.Yards[i].ProfileDevices["eth0"]["security.acls"] != "" {
				return errors.New("ACL still referenced")
			}
			h.Snapshot.Yards[i].ACL = yardnetwork.ACL{Name: a.Name}
			return nil
		}
	}
	return errors.New("unknown ACL")
}

func (h *Host) WriteProfileNIC(_ context.Context, y yardnetwork.ObservedYard, nic map[string]string) error {
	i := h.Index(y.Yard)
	if h.Snapshot.Yards[i].InstanceInfo.Status != "Stopped" {
		return errors.New("live NIC update")
	}
	if h.Snapshot.Yards[i].ProfileDevices == nil {
		h.Snapshot.Yards[i].ProfileDevices = map[string]map[string]string{}
	}
	h.Snapshot.Yards[i].ProfileDevices["eth0"] = maps.Clone(nic)
	h.Events = append(h.Events, "nic")
	return nil
}

func (h *Host) WriteProjectNetworks(_ context.Context, y yardnetwork.ObservedYard, access string) error {
	i := h.Index(y.Yard)
	if h.Snapshot.Yards[i].ProjectConfig == nil {
		h.Snapshot.Yards[i].ProjectConfig = map[string]string{}
	}
	h.Snapshot.Yards[i].ProjectConfig["restricted.networks.access"] = access
	return nil
}

func (h *Host) NetworkPower(_ context.Context, y yardnetwork.Yard, action string) error {
	i := h.Index(y)
	if action == "start" {
		if h.Stored.Policy.AppliedRevision != h.Stored.Policy.Revision {
			return errors.New("started before verification")
		}
		h.Snapshot.Yards[i].InstanceInfo.Status = "Running"
	} else {
		h.Snapshot.Yards[i].InstanceInfo.Status = "Stopped"
	}
	h.Events = append(h.Events, action+":"+y.Name)
	return nil
}

// Lock is a non-recursive host network lock.
type Lock struct{ held bool }

// Held reports whether the lock is held.
func (l *Lock) Held() bool { return l.held }

func (l *Lock) Acquire(context.Context) (func(), error) {
	if l.held {
		return nil, errors.New("recursive lock")
	}
	l.held = true
	return func() { l.held = false }, nil
}

// Egress is an in-memory host egress table: Script is the applied nft script.
type Egress struct {
	Record  *yardnetwork.EgressRecord
	Script  string
	Applied int
	// Fail fails every apply.
	Fail error
	// Connected are the host's on-link prefixes outside the bridge.
	Connected []netip.Prefix
}

func (e *Egress) ConnectedPrefixes(string) ([]netip.Prefix, error) { return e.Connected, nil }

func (e *Egress) ReadEgress() (*yardnetwork.EgressRecord, error) {
	if e.Record == nil {
		return nil, nil
	}
	record := *e.Record
	return &record, nil
}

func (e *Egress) ApplyEgress(_ context.Context, script string, record yardnetwork.EgressRecord) error {
	if e.Fail != nil {
		return e.Fail
	}
	e.Script, e.Record = script, &record
	e.Applied++
	return nil
}

func (e *Egress) MarkEgressPending(bridge string) error {
	e.Record = &yardnetwork.EgressRecord{Bridge: bridge}
	return nil
}

// CurrentEgress is a host egress table that a root context keeps current
// with the host's policy, for tests of everything but egress itself.
type CurrentEgress struct{ Host yardnetwork.Host }

func (e CurrentEgress) ReadEgress() (*yardnetwork.EgressRecord, error) {
	applied := &Egress{}
	service := yardnetwork.Service{Host: portlessHost{e.Host}, Lock: &Lock{}, Egress: applied}
	if err := service.ApplyEgress(context.Background(), ""); err != nil {
		return nil, err
	}
	return applied.ReadEgress()
}

// portlessHost hides bridge port findings, which refuse an apply: the
// current rules were applied before they appeared.
type portlessHost struct{ yardnetwork.Host }

func (h portlessHost) InspectNetwork(ctx context.Context, yards []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	snapshot, err := h.Host.InspectNetwork(ctx, yards)
	for name, network := range snapshot.Networks {
		network.ForeignPorts, network.PortsUnknown = nil, false
		snapshot.Networks[name] = network
	}
	return snapshot, err
}

func (CurrentEgress) ConnectedPrefixes(string) ([]netip.Prefix, error) { return nil, nil }

func (CurrentEgress) ApplyEgress(context.Context, string, yardnetwork.EgressRecord) error { return nil }

func (CurrentEgress) MarkEgressPending(string) error { return nil }

// Service returns a policy service over the host with a lock, a passing
// network safety guard and host egress rules kept current.
func Service(h yardnetwork.Host) yardnetwork.Service {
	return yardnetwork.Service{Host: h, Lock: &Lock{}, Guard: func(context.Context) error { return nil },
		Egress: CurrentEgress{Host: h}}
}
