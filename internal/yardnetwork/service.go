package yardnetwork

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/previewroute"
	"github.com/Subyard/Subyard/internal/resource"
)

type Service struct {
	Host  Host
	Lock  Locker
	Guard func(context.Context) error
	// ContractSource resolves selected, registry-validated resource contracts for
	// each yard. An error aborts planning before any network mutation.
	ContractSource func(Yard) ([]resource.ProxyContract, error)
	// PairSource resolves the pairs a yard's selected profiles declare; the
	// yard is their source. Network commands set it, and only Prepare
	// consults it: a start or removal enforces the saved pairs.
	// A yard it does not find keeps its saved profile pairs.
	PairSource func(Yard) (pairs []Pair, found bool, err error)
	// Registered names the host's local yards. With a PairSource, Prepare
	// observes them too, so a declared pair to a yard that isolation has
	// not bound yet is saved.
	Registered []Yard
	// Notice receives what a start tells the operator: a yard that starts
	// not isolated yet, and why.
	Notice func(string)
	// YardBridges reads the bridges of the host's managed yard instances; a
	// default isolation refuses yards on more than one bridge.
	YardBridges func(context.Context) ([]string, error)
	// UseApprovedIngress verifies the exact previously applied ingress projection
	// without reading yard settings. Boot restore and post-activation recovery use it.
	UseApprovedIngress bool
	// ClearStaleUDP removes only stale connection tracking for a verified,
	// owned public UDP endpoint after boot or resource activation.
	ClearStaleUDP func(context.Context, netip.AddrPort) error
	// Egress reads the applied host egress rules; a start of a yard under
	// active isolation refuses without it.
	Egress EgressHost
}

type Status struct {
	Policy
	Converged bool `json:"converged"`
	// Pending names the yards isolation covers but has not isolated yet.
	Pending    []string `json:"pending,omitempty"`
	Diagnostic string   `json:"diagnostic,omitempty"`
}

// Status retains the saved policy when the host cannot be reconciled or inspected.
// ErrPairsNotSaved reports network pairs that selected profiles declare
// differently from the saved ones.
var ErrPairsNotSaved = errors.New("network pairs declared by profiles are not saved; run yard network reconcile")

func (s Service) Status(ctx context.Context, yards []Yard) (Status, error) {
	plan, err := s.Prepare(ctx, yards, Change{})
	if err == nil {
		status := Status{Policy: plan.Before.Policy, Converged: !plan.Changed, Pending: plan.Pending}
		if !slices.Equal(plan.Before.Policy.Pairs, plan.Policy.Pairs) {
			status.Diagnostic = ErrPairsNotSaved.Error()
		}
		return status, nil
	}
	stored, readErr := s.Host.ReadPolicy(ctx)
	if readErr != nil {
		return Status{}, readErr
	}
	return Status{Policy: stored.Policy, Diagnostic: err.Error()}, nil
}

func (s Service) Prepare(ctx context.Context, yards []Yard, change Change) (Plan, error) {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return Plan{}, err
	}
	if s.PairSource != nil {
		yards = append(slices.Clone(yards), s.Registered...)
	}
	yards, err = mergeYards(yards, stored.Policy)
	if err != nil {
		return Plan{}, err
	}
	snapshot, err := s.inspectNetwork(ctx, yards)
	if err != nil {
		return Plan{}, err
	}
	if s.PairSource != nil {
		snapshot.DeclaredPairs = map[string][]Pair{}
		for _, observed := range snapshot.Yards {
			pairs, found, resolveErr := s.PairSource(observed.Yard)
			if resolveErr != nil {
				return Plan{}, fmt.Errorf("resolve network pairs for yard %s: %w", observed.Name, resolveErr)
			}
			if found {
				snapshot.DeclaredPairs[observed.Name] = pairs
			}
		}
	}
	if s.UseApprovedIngress {
		if s.ContractSource != nil || s.PairSource != nil {
			return Plan{}, errors.New("boot ingress verification cannot use a resource contract or pair source")
		}
		if err := applyApprovedBootIngress(&snapshot, stored.Policy); err != nil {
			return Plan{}, err
		}
	}
	return buildPlan(stored, snapshot, change)
}

func applyApprovedBootIngress(snapshot *Snapshot, policy Policy) error {
	bindings := make(map[Yard]Binding, len(policy.Bindings))
	for _, binding := range policy.Bindings {
		bindings[binding.Yard] = binding
	}
	for index := range snapshot.Yards {
		yard := &snapshot.Yards[index]
		binding, exists := bindings[yard.Yard]
		if !exists {
			continue
		}
		approvedDevices := make(map[string]bool, len(binding.ApprovedIngress))
		for _, approved := range binding.ApprovedIngress {
			expected := approved.proxy(binding)
			if approved.Device == previewroute.DeviceName {
				if approved.Transport() != "tcp" || approved.GuestPort != 8765 || !ownedPreviewIngress(*yard, binding) ||
					!maps.Equal(yard.InstanceInfo.Devices[approved.Device], expected) {
					return fmt.Errorf("%w: approved static preview ingress for yard %s changed", ErrNotConverged, yard.Name)
				}
				approvedDevices[approved.Device] = true
				continue
			}
			if !yard.InstanceFound || yard.InstanceInfo.Type != domain.YardVM ||
				!maps.Equal(yard.InstanceInfo.LocalDevices[approved.Device], expected) ||
				!maps.Equal(yard.InstanceInfo.Devices[approved.Device], expected) ||
				yard.InstanceInfo.LocalConfig["user.subyard.resource."+approved.Device] != (resource.ProxyContract{}).OwnershipValue(expected) {
				return fmt.Errorf("%w: approved public ingress for yard %s changed", ErrNotConverged, yard.Name)
			}
			approvedDevices[approved.Device] = true
			yard.IngressContracts = append(yard.IngressContracts, resource.ProxyContract{
				Profile: approved.Device, Resource: approved.Device, Device: approved.Device,
				Connect:       fmt.Sprintf("%s:guest:%d", approved.Transport(), approved.GuestPort),
				AddressPolicy: resource.ProxyAddressPolicy("owner-ipv4-" + approved.Transport()), OwnershipMetadata: true,
			})
		}
		if len(yard.InstanceInfo.Devices[previewroute.DeviceName]) != 0 &&
			yard.InstanceInfo.Devices[previewroute.DeviceName]["nat"] == "true" && !approvedDevices[previewroute.DeviceName] {
			return fmt.Errorf("%w: unapproved static preview ingress in yard %s", ErrNotConverged, yard.Name)
		}
		if len(approvedDevices) != 0 {
			for name, device := range yard.InstanceInfo.Devices {
				if device["type"] == "proxy" && device["bind"] != "instance" &&
					(strings.HasPrefix(device["listen"], "udp:") || strings.HasPrefix(device["connect"], "udp:") ||
						(device["nat"] == "true" || strings.HasPrefix(device["connect"], "tcp:"+binding.IPv4+":")) &&
							(strings.HasPrefix(device["listen"], "tcp:") || strings.HasPrefix(device["connect"], "tcp:"))) &&
					!approvedDevices[name] {
					return fmt.Errorf("%w: unapproved host ingress proxy in yard %s", ErrNotConverged, yard.Name)
				}
			}
		}
	}
	return nil
}

func (s Service) inspectNetwork(ctx context.Context, yards []Yard) (Snapshot, error) {
	snapshot, err := s.Host.InspectNetwork(ctx, yards)
	if err != nil || s.ContractSource == nil {
		return snapshot, err
	}
	for i := range snapshot.Yards {
		contracts, resolveErr := s.ContractSource(snapshot.Yards[i].Yard)
		if resolveErr != nil {
			return Snapshot{}, fmt.Errorf("resolve resource contracts for yard %s: %w", snapshot.Yards[i].Name, resolveErr)
		}
		snapshot.Yards[i].IngressContracts = contracts
	}
	return snapshot, nil
}

func mergeYards(yards []Yard, p Policy) ([]Yard, error) {
	byName := map[string]Yard{}
	for _, y := range yards {
		if !domain.SafeName(y.Name) || !domain.SafeName(y.Project) || !domain.SafeName(y.Instance) || !domain.SafeName(y.Network) {
			return nil, errors.New("invalid local yard network identity")
		}
		if old, ok := byName[y.Name]; ok && old != y {
			return nil, errors.New("ambiguous local yard name")
		}
		byName[y.Name] = y
	}
	for _, b := range p.Bindings {
		if old, ok := byName[b.Yard.Name]; ok && old != b.Yard {
			return nil, fmt.Errorf("yard %s registration differs from its network binding", b.Yard.Name)
		}
		byName[b.Yard.Name] = b.Yard
	}
	result := make([]Yard, 0, len(byName))
	for _, y := range byName {
		result = append(result, y)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

func (s Service) Apply(ctx context.Context, approved Plan) error {
	if s.UseApprovedIngress {
		return errors.New("boot ingress verification is read-only")
	}
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, lockErr := s.Lock.Acquire(ctx)
	// Before the first init creates the lock, a plan that only saves the
	// policy, such as the opt-out, needs no lock: the ETag-checked write
	// refuses a concurrent change, and nothing on the host changes.
	if lockErr != nil && (!errors.Is(lockErr, ErrLockNotInitialized) || !policyOnly(approved)) {
		return lockErr
	}
	if lockErr == nil {
		defer release()
	}
	current, err := s.Prepare(ctx, approved.Yards, approved.Change)
	if err != nil {
		return err
	}
	if err := CheckApproved(approved, current); err != nil {
		return err
	}
	if lockErr != nil && !policyOnly(current) {
		return lockErr
	}
	if !current.Changed {
		return nil
	}
	return s.applyLocked(ctx, current)
}

// ErrLockNotInitialized reports a host whose network policy lock the first
// yard init has not created yet.
var ErrLockNotInitialized = errors.New("host network policy lock is not initialized")

// policyOnly reports a plan that changes only the saved policy.
func policyOnly(plan Plan) bool {
	return !plan.Physical && len(plan.Updates) == 0 && len(plan.Policy.Bindings) == 0 && len(plan.Policy.PendingStart) == 0
}

func (s Service) applyLocked(ctx context.Context, plan Plan) error {
	p := plan.Policy
	if plan.Physical {
		liveChange := false
		for _, u := range plan.Updates {
			liveChange = liveChange || u.Yard.InstanceFound
		}
		if liveChange {
			if s.Guard == nil {
				return errors.New("host network safety guard is required")
			}
			if err := s.Guard(ctx); err != nil {
				return err
			}
		}
		for _, u := range plan.Updates {
			if u.Yard.InstanceFound && strings.EqualFold(u.Yard.InstanceInfo.Status, "running") && !slices.Contains(p.PendingStart, u.Yard.Name) {
				p.PendingStart = append(p.PendingStart, u.Yard.Name)
			}
		}
		sort.Strings(p.PendingStart)
	}
	stored, err := s.Host.WritePolicy(ctx, plan.Before, p)
	if err != nil {
		return err
	}
	// Persist intent first. A failed apply remains visible and prevents managed starts.
	if plan.Physical {
		for _, u := range plan.Updates {
			if u.Yard.InstanceFound && !strings.EqualFold(u.Yard.InstanceInfo.Status, "stopped") {
				if err = s.Host.NetworkPower(ctx, u.Yard.Yard, "stop"); err != nil {
					return fmt.Errorf("stop %s before changing network policy: %w; %s", u.Yard.Name, err, s.stopRecovery(ctx, u.Yard.Yard))
				}
				observed, err := s.observe(ctx, u.Yard.Yard)
				if err != nil {
					return err
				}
				if !strings.EqualFold(observed.InstanceInfo.Status, "stopped") {
					return errors.New("network stop postcondition failed")
				}
			}
		}
		for _, u := range plan.Updates {
			observed, err := s.observe(ctx, u.Yard.Yard)
			if err != nil {
				return err
			}
			// Detach only after every affected instance has stopped.
			if _, err = detachACLReference(ctx, s.Host, observed); err != nil {
				return err
			}
		}
		for _, u := range plan.Updates {
			observed, err := s.observe(ctx, u.Yard.Yard)
			if err != nil {
				return err
			}
			if !u.RemoveACL {
				acl := u.ACL
				acl.Exists = observed.ACL.Exists
				acl.ETag = observed.ACL.ETag
				if err = s.Host.WriteNetworkACL(ctx, acl); err != nil {
					return err
				}
			}
			if observed.ProjectFound && observed.ProjectConfig["restricted.networks.access"] != u.Access {
				if err = s.Host.WriteProjectNetworks(ctx, observed, u.Access); err != nil {
					return err
				}
			}
			if observed.ProfileFound && !maps.Equal(observed.ProfileDevices["eth0"], u.NIC) {
				if err = s.Host.WriteProfileNIC(ctx, observed, u.NIC); err != nil {
					return err
				}
			}
			if u.RemoveACL && observed.ACL.Exists {
				if err = s.Host.DeleteNetworkACL(ctx, observed.ACL); err != nil {
					return err
				}
			}
		}
	}
	verification, err := s.Prepare(ctx, plan.Yards, Change{})
	if err != nil {
		return err
	}
	if verification.Physical {
		return fmt.Errorf("%w: applied network settings differ from the plan", ErrNotConverged)
	}
	p.AppliedRevision = p.Revision
	p.AppliedIsolation = p.Isolation
	for _, name := range p.Removing {
		p.Forget(name)
	}
	p.Removing = nil
	if !p.Isolation {
		p.Bindings = nil
	}
	stored, err = s.Host.WritePolicy(ctx, stored, p)
	if err != nil {
		return err
	}
	for len(p.PendingStart) > 0 {
		name := p.PendingStart[0]
		var target Yard
		for _, y := range plan.Yards {
			if y.Name == name {
				target = y
				break
			}
		}
		if target.Name == "" {
			return fmt.Errorf("pending yard %s is not registered", name)
		}
		if s.Guard == nil {
			return errors.New("host network safety guard is required")
		}
		if err = s.Guard(ctx); err != nil {
			return err
		}
		observed, observeErr := s.observe(ctx, target)
		if observeErr != nil {
			return observeErr
		}
		if !strings.EqualFold(observed.InstanceInfo.Status, "running") {
			err = s.Host.NetworkPower(ctx, target, "start")
		} else {
			err = nil
		}
		if err != nil {
			return fmt.Errorf("restart %s: %w; run yard network reconcile", name, err)
		}
		verified, verifyErr := s.observe(ctx, target)
		if verifyErr != nil {
			return verifyErr
		}
		if !strings.EqualFold(verified.InstanceInfo.Status, "running") {
			return errors.New("network restart postcondition failed")
		}
		if err = s.Guard(ctx); err != nil {
			_, stopWait := NetworkPowerTimeouts("stop")
			stopContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopWait)
			stopErr := s.Host.NetworkPower(stopContext, target, "stop")
			cancel()
			if stopErr != nil {
				return errors.Join(err, fmt.Errorf("stop %s after the host network guard failed: %w; %s",
					name, stopErr, s.stopRecovery(ctx, target)))
			}
			return err
		}
		p.PendingStart = p.PendingStart[1:]
		stored, err = s.Host.WritePolicy(ctx, stored, p)
		if err != nil {
			return err
		}
	}
	return nil
}

// stopRecovery names what recovers a failed clean stop from the yard's current
// power state. Reconcile repeats the same clean stop; only a forced Incus stop
// ends a guest that never powers off. yard stop --force only bypasses session
// guards, so it is never suggested here.
func (s Service) stopRecovery(ctx context.Context, y Yard) string {
	observeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	observed, err := s.observe(observeContext, y)
	if err != nil {
		return fmt.Sprintf("could not read the power state of %s: %v; run yard network reconcile", y.Name, err)
	}
	status := observed.InstanceInfo.Status
	if strings.EqualFold(status, "stopped") {
		return "run yard network reconcile"
	}
	// Running, Ready and Error all keep a QEMU process that a clean stop has not ended.
	return fmt.Sprintf("%s is still %s; run yard network reconcile to retry the clean stop; if it does not stop, "+
		"force it off with incus stop --force %s --project %s (this can lose data the guest has not written), "+
		"then run yard network reconcile", y.Name, status, y.Instance, y.Project)
}

func (s Service) observe(ctx context.Context, y Yard) (ObservedYard, error) {
	snapshot, err := s.Host.InspectNetwork(ctx, []Yard{y})
	if err != nil {
		return ObservedYard{}, err
	}
	for _, observed := range snapshot.Yards {
		if observed.Yard == y {
			if err := validateACLOwner(observed); err != nil {
				return ObservedYard{}, err
			}
			return observed, nil
		}
	}
	return ObservedYard{}, errors.New("network observation omitted target yard")
}

func (s Service) Check(ctx context.Context, y Yard) error {
	// A start enforces the saved pairs: saving a newly declared pair may
	// restart its target, which only an applied network plan does.
	s.PairSource = nil
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return err
	}
	if !stored.Policy.Isolation && !stored.Policy.AppliedIsolation && stored.Policy.AppliedRevision == stored.Policy.Revision && len(stored.Policy.PendingStart) == 0 && len(stored.Policy.Removing) == 0 {
		return nil
	}
	change, _, err := s.startChange(ctx, y)
	if err != nil {
		return err
	}
	plan, err := s.Prepare(ctx, []Yard{y}, change)
	if err != nil {
		return err
	}
	var refusals []error
	if plan.Changed || len(plan.Policy.PendingStart) > 0 {
		refusals = append(refusals, ErrNotConverged)
	}
	if egressActive(plan.Before.Policy) {
		refusals = append(refusals, checkEgress(s.Egress, plan.Snapshot.Networks, y.Network, false))
	}
	// A lone ErrNotConverged keeps its identity for the ACL restore in WithStart.
	return domain.CollectRefusals(refusals...)
}

// PairChanges reports, under isolation, the pairs from yard y that its
// profiles declare and the saved policy lacks, and the saved profile pairs
// from y that they no longer declare. Ensure saves both; saving one changes
// and restarts its target.
func (s *Service) PairChanges(ctx context.Context, y Yard) (added, removed []Pair, err error) {
	if s == nil || s.PairSource == nil {
		return nil, nil, nil
	}
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil || !stored.Policy.Isolation {
		return nil, nil, err
	}
	plan, err := s.Prepare(ctx, []Yard{y}, Change{})
	if err != nil {
		return nil, nil, err
	}
	added, removed = pairDiff(plan, y)
	return added, removed, nil
}

func pairDiff(plan Plan, y Yard) (added, removed []Pair) {
	for _, pair := range plan.Policy.Pairs {
		if pair.From == y.Name && !slices.Contains(plan.Before.Policy.Pairs, pair) {
			added = append(added, pair)
		}
	}
	for _, pair := range plan.Before.Policy.Pairs {
		if pair.From == y.Name && pair.Profile != "" && !slices.Contains(plan.Policy.Pairs, pair) {
			removed = append(removed, pair)
		}
	}
	return added, removed
}

// PairPlan saves the pairs that one yard's profiles declare.
type PairPlan struct {
	Added, Removed []Pair
	// Restarts names the running yards whose network ACL the saving changes.
	Restarts []string
	plan     Plan
}

// Empty reports that the saved pairs already match the declared ones.
func (p PairPlan) Empty() bool { return len(p.Added) == 0 && len(p.Removed) == 0 }

// Same reports that two plans save the same pairs and restart the same yards.
func (p PairPlan) Same(other PairPlan) bool {
	return slices.Equal(p.Added, other.Added) && slices.Equal(p.Removed, other.Removed) && slices.Equal(p.Restarts, other.Restarts)
}

// PreparePairs plans saving, under isolation, the pairs yard y's profiles
// declare without isolating y. Other unapplied network changes belong to
// yard network reconcile, so the plan refuses them.
func (s Service) PreparePairs(ctx context.Context, y Yard) (PairPlan, error) {
	if s.PairSource == nil {
		return PairPlan{}, nil
	}
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil || !stored.Policy.Isolation {
		return PairPlan{}, err
	}
	plan, err := s.Prepare(ctx, []Yard{y}, Change{})
	if err != nil {
		return PairPlan{}, err
	}
	result := PairPlan{plan: plan}
	result.Added, result.Removed = pairDiff(plan, y)
	if result.Empty() {
		return PairPlan{}, nil
	}
	affected := []string{y.Name}
	for _, pair := range append(slices.Clone(result.Added), result.Removed...) {
		affected = append(affected, pair.To)
	}
	before := plan.Before.Policy
	var refusals []error
	if before.AppliedRevision != before.Revision || len(before.PendingStart) > 0 || len(before.Removing) > 0 {
		refusals = append(refusals, errors.New("the saved network policy is not applied yet; run yard network reconcile first"))
	}
	for _, update := range plan.Updates {
		if !slices.Contains(affected, update.Yard.Name) {
			refusals = append(refusals, fmt.Errorf("network settings of yard %s differ from the policy; run yard network reconcile first", update.Yard.Name))
			continue
		}
		if update.Yard.InstanceFound && !strings.EqualFold(update.Yard.InstanceInfo.Status, "stopped") {
			result.Restarts = append(result.Restarts, update.Yard.Name)
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return PairPlan{}, err
	}
	sort.Strings(result.Restarts)
	return result, nil
}

// ApplyPairs saves the approved pairs and restarts the yards it names.
func (s Service) ApplyPairs(ctx context.Context, approved PairPlan) error {
	if approved.Empty() {
		return nil
	}
	return s.Apply(ctx, approved.plan)
}

func (s Service) Ensure(ctx context.Context, y Yard) error {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return err
	}
	if !stored.Policy.Isolation && !stored.Policy.AppliedIsolation && stored.Policy.AppliedRevision == stored.Policy.Revision && len(stored.Policy.PendingStart) == 0 && len(stored.Policy.Removing) == 0 {
		return nil
	}
	plan, err := s.Prepare(ctx, []Yard{y}, Change{Bind: y.Name})
	if err != nil {
		return err
	}
	return s.Apply(ctx, plan)
}

// RestartsToIsolate reports a running yard that isolation covers but has not
// isolated: yard init isolates it, which restarts it.
func (s Service) RestartsToIsolate(ctx context.Context, y Yard) (bool, error) {
	s.PairSource = nil
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil || !stored.Policy.Isolation {
		return false, err
	}
	plan, err := s.Prepare(ctx, []Yard{y}, Change{})
	if err != nil || !slices.Contains(plan.Pending, y.Name) {
		return false, err
	}
	for _, observed := range plan.Snapshot.Yards {
		if observed.Yard == y {
			return observed.InstanceFound && !strings.EqualFold(observed.InstanceInfo.Status, "stopped"), nil
		}
	}
	return false, nil
}

// startChange isolates a pending yard at its start, never while it runs:
// starts and publication retries also guard running yards, which yard init
// or reconcile isolate. The boot reconciler verifies host ingress only
// against approved routes, which a VM yard's published ports need from the
// operator's contracts, so it starts a pending VM yard as it is.
//
// It also names the running link or pair peers that keep a pending yard
// from being isolated at its start.
func (s Service) startChange(ctx context.Context, y Yard) (Change, []string, error) {
	observed, err := s.observe(ctx, y)
	if err != nil || observed.InstanceFound && !strings.EqualFold(observed.InstanceInfo.Status, "stopped") {
		return Change{}, nil, err
	}
	if s.UseApprovedIngress && (!observed.InstanceFound || observed.InstanceInfo.Type == domain.YardVM) {
		return Change{}, nil, nil
	}
	change := Change{Bind: y.Name}
	plan, err := s.Prepare(ctx, []Yard{y}, change)
	if err != nil {
		return Change{}, nil, err
	}
	// Incus updates no ACL that a NIC references, so admitting this yard
	// into the ACL of a running link or pair peer restarts the peer, which
	// only yard network reconcile or init discloses. Until then the yard
	// starts pending.
	if slices.ContainsFunc(plan.Before.Policy.Bindings, func(binding Binding) bool { return binding.Yard == y }) {
		return change, nil, nil
	}
	var peers []string
	for _, update := range plan.Updates {
		if update.Yard.Yard != y && update.Yard.InstanceFound && !strings.EqualFold(update.Yard.InstanceInfo.Status, "stopped") {
			peers = append(peers, update.Yard.Name)
		}
	}
	if len(peers) != 0 {
		sort.Strings(peers)
		return Change{}, peers, nil
	}
	return change, nil, nil
}

// noticePendingStart tells the operator when isolation leaves yard y
// pending at its start because of running peers.
func (s Service) noticePendingStart(ctx context.Context, y Yard) error {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil || !stored.Policy.Isolation {
		return err
	}
	s.PairSource = nil
	_, peers, err := s.startChange(ctx, y)
	if err == nil && len(peers) != 0 {
		s.Notice(PendingStartNotice(y.Name, peers))
	}
	return err
}

// PendingStartNotice tells the operator that yard y started not isolated
// yet because isolating it restarts the running peers.
func PendingStartNotice(y string, peers []string) string {
	return fmt.Sprintf("yard %s starts not isolated yet: isolating it restarts running yards %s, which it links or pairs with; yard network reconcile isolates it and restarts them",
		y, strings.Join(peers, ", "))
}

// IsolateStopped isolates the stopped pending container yards among yards
// in one apply before the boot reconciler starts any of them, so stopped
// link and pair peers admit each other without a restart. It isolates
// nothing when the saved policy is not applied or the apply would change a
// running yard; each start then decides alone.
func (s Service) IsolateStopped(ctx context.Context, yards []Yard) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	s.PairSource = nil
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil || !stored.Policy.Isolation {
		return err
	}
	current, err := s.Prepare(ctx, yards, Change{})
	if err != nil {
		return err
	}
	var names []string
	for _, observed := range current.Snapshot.Yards {
		if slices.Contains(current.Pending, observed.Name) && slices.Contains(yards, observed.Yard) && observed.InstanceFound &&
			strings.EqualFold(observed.InstanceInfo.Status, "stopped") && observed.InstanceInfo.Type != domain.YardVM {
			names = append(names, observed.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	plan, err := s.Prepare(ctx, yards, Change{BindStopped: names})
	if err != nil {
		return err
	}
	before := plan.Before.Policy
	if !plan.Changed || before.AppliedRevision != before.Revision || len(before.PendingStart) > 0 || len(before.Removing) > 0 {
		return nil
	}
	for _, update := range plan.Updates {
		if update.Yard.InstanceFound && !strings.EqualFold(update.Yard.InstanceInfo.Status, "stopped") || update.RemoveACL ||
			!slices.Contains(names, update.Yard.Name) && !update.addsIngressOnly() {
			return nil
		}
	}
	return s.applyLocked(ctx, plan)
}

// isolateStopped binds a stopped pending yard before its start, when the
// saved policy is otherwise applied. Besides the yard's own settings, the
// plan may only add ingress rules for it to the ACLs of stopped isolated
// link and pair peers. The caller holds the host network lock.
func (s Service) isolateStopped(ctx context.Context, y Yard) (bool, error) {
	s.PairSource = nil
	change, _, err := s.startChange(ctx, y)
	if err != nil || change.Bind == "" {
		return false, err
	}
	plan, err := s.Prepare(ctx, []Yard{y}, change)
	if err != nil {
		return false, err
	}
	before := plan.Before.Policy
	if !plan.Changed || !plan.Policy.Isolation || before.AppliedRevision != before.Revision ||
		len(before.PendingStart) > 0 || len(before.Removing) > 0 {
		return false, nil
	}
	bound := func(policy Policy) bool {
		return slices.ContainsFunc(policy.Bindings, func(binding Binding) bool { return binding.Yard == y })
	}
	if bound(before) || !bound(plan.Policy) {
		return false, nil
	}
	own := 0
	for _, update := range plan.Updates {
		if update.Yard.Yard != y {
			if !update.addsIngressOnly() || (update.Yard.InstanceFound && !strings.EqualFold(update.Yard.InstanceInfo.Status, "stopped")) {
				return false, nil
			}
			continue
		}
		own++
		if update.RemoveACL || (update.Yard.InstanceFound && !strings.EqualFold(update.Yard.InstanceInfo.Status, "stopped")) {
			return false, nil
		}
	}
	if own != 1 {
		return false, nil
	}
	return true, s.applyLocked(ctx, plan)
}

func (s Service) WithStart(ctx context.Context, y Yard, start func() error) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	keyed, ok := s.Host.(IDKeyedHost)
	if !ok {
		return errors.New("starting a yard requires the stable-ID network policy host")
	}
	if err := keyed.RelabelStopped(ctx, y, s.Guard); err != nil {
		return fmt.Errorf("label the network ACL of yard %s with its stable ID: %w", y.Name, err)
	}
	err = s.Check(ctx, y)
	// Only a planned change can be a detached ACL reference; a planning
	// error that wraps ErrNotConverged stays as it is.
	if err == ErrNotConverged {
		restored, restoreErr := s.restoreACLReferences(ctx, y)
		if restoreErr != nil {
			return restoreErr
		}
		if restored {
			err = s.Check(ctx, y)
		}
	}
	if err == ErrNotConverged {
		isolated, isolateErr := s.isolateStopped(ctx, y)
		if isolateErr != nil {
			return isolateErr
		}
		if isolated {
			err = s.Check(ctx, y)
		}
	}
	if err != nil {
		return err
	}
	if s.Notice != nil {
		if err := s.noticePendingStart(ctx, y); err != nil {
			return err
		}
	}
	return start()
}

// restoreACLReferences completes an ACL relabel by the next release that
// stopped after it detached a stopped isolated yard's NIC from the yard's own
// ACL: Incus refuses ACL writes while a NIC references the ACL. It reattaches
// each such NIC whose ACL and other settings are current, so the start check
// can pass; a yard never starts without its ACL. Any other drift stays for
// yard network reconcile. The caller holds the host network lock.
func (s Service) restoreACLReferences(ctx context.Context, y Yard) (bool, error) {
	s.PairSource = nil
	plan, err := s.Prepare(ctx, []Yard{y}, Change{})
	if err != nil {
		return false, err
	}
	if p := plan.Before.Policy; !p.Isolation || !p.AppliedIsolation || p.AppliedRevision != p.Revision || len(p.Removing) > 0 {
		return false, nil
	}
	restored := false
	for _, update := range plan.Updates {
		observed := update.Yard
		nic := maps.Clone(observed.ProfileDevices["eth0"])
		if update.RemoveACL || !observed.InstanceFound || !strings.EqualFold(observed.InstanceInfo.Status, "stopped") ||
			nic == nil || nic["security.acls"] != "" || !sameACL(observed.ACL, update.ACL) ||
			observed.ProjectConfig["restricted.networks.access"] != update.Access {
			continue
		}
		nic["security.acls"] = ACLName(observed.Yard)
		if !maps.Equal(nic, update.NIC) {
			continue
		}
		if s.Guard != nil {
			if err := s.Guard(ctx); err != nil {
				return restored, err
			}
		}
		if err := s.Host.WriteProfileNIC(ctx, observed, nic); err != nil {
			return restored, fmt.Errorf("restore the network ACL reference of yard %s: %w", observed.Name, err)
		}
		restored = true
	}
	return restored, nil
}

// Keep cleanup intent pending on failure so reconcile can remove stale allow
// rules before any managed start. The caller holds the host network lock.

type RemovalPlan struct {
	Yard         Yard
	Stored       StoredPolicy
	Cleanup      bool
	Consequences []string
}

func (s Service) PrepareRemoval(ctx context.Context, y Yard) (RemovalPlan, error) {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return RemovalPlan{}, err
	}
	plan := RemovalPlan{Yard: y, Stored: stored}
	bound := false
	for _, b := range stored.Policy.Bindings {
		if b.Yard.Name == y.Name {
			if b.Yard != y {
				return RemovalPlan{}, errors.New("teardown yard differs from network identity")
			}
			bound = true
			break
		}
	}
	paired := slices.ContainsFunc(stored.Policy.Pairs, func(pair Pair) bool { return pair.From == y.Name || pair.To == y.Name })
	plan.Cleanup = bound || paired || len(stored.Policy.Peers(y.Name)) > 0 || slices.Contains(stored.Policy.Removing, y.Name)
	if plan.Cleanup {
		plan.Consequences = []string{"remove this yard's saved network links, pairs and owned ACL"}
		if bound && stored.Policy.Isolation {
			names := []string{}
			for _, b := range stored.Policy.Bindings {
				if b.Yard.Name != y.Name {
					names = append(names, b.Yard.Name)
				}
			}
			if len(names) > 0 {
				plan.Consequences = append(plan.Consequences, "reconcile network policy and briefly restart affected running yards: "+strings.Join(names, ", "))
			}
		}
	}
	return plan, nil
}

// WithRemoval serializes deletion and policy cleanup with every policy apply/start.
func (s Service) WithRemoval(ctx context.Context, approved RemovalPlan, remove func() error) error {
	return s.WithRemovals(ctx, []RemovalPlan{approved}, remove, nil)
}

// WithRemovals validates one original policy under the real host lock, removes
// the approved yards, then reconciles their combined removal intent once.
func (s Service) WithRemovals(ctx context.Context, approved []RemovalPlan, remove, after func() error) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if len(approved) == 0 {
		if err := remove(); err != nil {
			return err
		}
		if after != nil {
			return after()
		}
		return nil
	}
	before := approved[0].Stored
	targets := []string{}
	seen := map[string]bool{}
	for _, plan := range approved {
		if !plan.Stored.SameContent(before) || plan.Stored.ETag != before.ETag || seen[plan.Yard.Name] {
			return domain.ErrPlanStale
		}
		seen[plan.Yard.Name] = true
		bound := slices.Contains(before.Policy.Removing, plan.Yard.Name) || len(before.Policy.Peers(plan.Yard.Name)) > 0 ||
			slices.ContainsFunc(before.Policy.Pairs, func(pair Pair) bool { return pair.From == plan.Yard.Name || pair.To == plan.Yard.Name })
		for _, binding := range before.Policy.Bindings {
			if binding.Yard.Name == plan.Yard.Name {
				if binding.Yard != plan.Yard {
					return domain.ErrPlanStale
				}
				bound = true
			}
		}
		if plan.Cleanup != bound {
			return domain.ErrPlanStale
		}
		if plan.Cleanup {
			targets = append(targets, plan.Yard.Name)
		}
	}
	current, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return err
	}
	pending, applying, complete, err := removalPolicies(before.Policy, targets)
	if err != nil {
		return err
	}
	progress := !current.SameContent(before)
	if !progress {
		if current.ETag != before.ETag {
			return domain.ErrPlanStale
		}
	} else if len(targets) == 0 || !removalProgress(current.Policy, pending, applying, complete, before.Policy, targets) {
		return domain.ErrPlanStale
	}
	if len(targets) > 0 {
		yards := []Yard{}
		for _, plan := range approved {
			yards = append(yards, plan.Yard)
		}
		yards, err = mergeYards(yards, current.Policy)
		if err != nil {
			return err
		}
		snapshot, inspectErr := s.inspectNetwork(ctx, yards)
		if inspectErr != nil {
			return inspectErr
		}
		for _, observed := range snapshot.Yards {
			if seen[observed.Name] || slices.ContainsFunc(before.Policy.Bindings, func(binding Binding) bool { return binding.Yard == observed.Yard }) {
				if err = validateACLOwner(observed); err != nil {
					return err
				}
			}
		}
		if err != nil {
			return err
		}
	}
	if err = remove(); err != nil {
		return err
	}
	if len(targets) > 0 {
		yards := []Yard{}
		for _, plan := range approved {
			yards = append(yards, plan.Yard)
		}
		yards, err = mergeYards(yards, current.Policy)
		if err != nil {
			return err
		}
		snapshot, inspectErr := s.inspectNetwork(ctx, yards)
		if inspectErr != nil {
			return inspectErr
		}
		for _, target := range approved {
			found := false
			for _, observed := range snapshot.Yards {
				if observed.Yard == target.Yard {
					found = true
					if err = validateACLOwner(observed); err != nil {
						return err
					}
					if observed.InstanceFound {
						return errors.New("cannot forget a network endpoint before its instance is deleted")
					}
				}
			}
			if !found {
				return errors.New("network observation omitted target yard")
			}
		}
		if !progress {
			current, err = s.Host.WritePolicy(ctx, current, pending)
			if err != nil {
				return err
			}
		}
		plan, planErr := buildPlan(current, snapshot, Change{})
		if planErr != nil {
			return planErr
		}
		// Retrying the same intent does not allocate another desired revision.
		plan.Policy.Revision = applying.Revision
		if !removalProgress(plan.Policy, pending, applying, complete, before.Policy, targets) {
			return domain.ErrPlanStale
		}
		if err = s.applyLocked(ctx, plan); err != nil {
			return err
		}
	}
	if after != nil {
		return after()
	}
	return nil
}

func removalPolicies(before Policy, targets []string) (Policy, Policy, Policy, error) {
	pending := before
	pending.PendingStart = slices.Clone(before.PendingStart)
	for _, name := range pending.Removing {
		if !slices.Contains(targets, name) {
			return Policy{}, Policy{}, Policy{}, domain.ErrPlanStale
		}
	}
	if len(targets) == 0 {
		return pending, pending, pending, nil
	}
	if before.Revision > ^uint64(0)-2 {
		return Policy{}, Policy{}, Policy{}, errors.New("network policy revision exhausted")
	}
	pending.Removing = slices.Clone(targets)
	sort.Strings(pending.Removing)
	pending.PendingStart = slices.DeleteFunc(pending.PendingStart, func(name string) bool { return slices.Contains(targets, name) })
	pending.Revision++
	applying := pending
	applying.Links = slices.Clone(pending.Links)
	applying.Pairs = slices.Clone(pending.Pairs)
	for _, name := range targets {
		applying.Links = slices.DeleteFunc(applying.Links, func(link Link) bool { return link.A == name || link.B == name })
		applying.forgetPairs(name)
	}
	applying.Revision++
	complete := applying
	complete.Links = slices.Clone(applying.Links)
	complete.Pairs = slices.Clone(applying.Pairs)
	complete.Bindings = slices.Clone(applying.Bindings)
	for _, name := range targets {
		complete.Forget(name)
	}
	complete.Removing, complete.PendingStart = nil, nil
	if !complete.Isolation {
		complete.Bindings = nil
	}
	complete.AppliedRevision, complete.AppliedIsolation = complete.Revision, complete.Isolation
	return pending, applying, complete, nil
}

func removalProgress(actual, pending, applying, complete, original Policy, targets []string) bool {
	// Existing applyLocked may persist restart acknowledgements for surviving
	// peers whose owned ACL lost an approved link. No unrelated name is admitted.
	allowed := slices.Clone(original.PendingStart)
	for _, link := range original.Links {
		if slices.Contains(targets, link.A) && !slices.Contains(targets, link.B) {
			allowed = append(allowed, link.B)
		}
		if slices.Contains(targets, link.B) && !slices.Contains(targets, link.A) {
			allowed = append(allowed, link.A)
		}
	}
	for _, pair := range original.Pairs {
		if slices.Contains(targets, pair.From) && !slices.Contains(targets, pair.To) {
			allowed = append(allowed, pair.To)
		}
	}
	for _, name := range actual.PendingStart {
		if !slices.Contains(allowed, name) || slices.Contains(targets, name) {
			return false
		}
	}
	actual.PendingStart = nil
	body, err := Encode(actual)
	if err != nil {
		return false
	}
	for _, expected := range []Policy{pending, applying, complete} {
		expected.PendingStart = nil
		encoded, err := Encode(expected)
		if err == nil && string(body) == string(encoded) {
			return true
		}
	}
	return false
}
