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
	"github.com/Subyard/Subyard/internal/ports"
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
	// ServiceSource resolves the host and LAN services a yard's selected
	// profiles declare, like PairSource. Saving them changes the host egress
	// rules, which only a root context applies.
	ServiceSource func(Yard) (services []HostService, found bool, err error)
	// ApplyEgressAsRoot applies the host egress rules through the root
	// helper after an apply saved changed services and after each removal
	// under isolation; without it, a start refuses until yard network
	// reconcile applies them.
	ApplyEgressAsRoot func(context.Context) error
	// HostFirewallActive reports an active host firewall (UFW), which must
	// admit services on the bridge gateway itself.
	HostFirewallActive func() bool
	// UseApprovedIngress verifies the exact previously applied ingress projection
	// without reading yard settings. Boot restore and post-activation recovery use it.
	UseApprovedIngress bool
	// ClearStaleUDP removes only stale connection tracking for a verified,
	// owned public UDP endpoint after boot or resource activation.
	ClearStaleUDP func(context.Context, netip.AddrPort) error
	// Egress reads the applied host egress rules; a start of a yard under
	// active isolation refuses without it.
	Egress EgressHost
	// UnreadIDs are the yards whose stable ID is unknown, for a report whose
	// Host leaves them out of its IDs. Only StatusOf consults it.
	UnreadIDs func() ([]UnreadYard, error)
	// Warn, when set, reports findings that do not refuse a start.
	Warn func(error)
	// DefaultOn lets the network-policy stage of yard init turn isolation on
	// for a new host: one without a saved policy or any Incus instance.
	DefaultOn bool
}

type Status struct {
	Policy
	Converged  bool   `json:"converged"`
	Diagnostic string `json:"diagnostic,omitempty"`
	// HostFirewall are the commands an active host firewall needs to admit
	// the saved services on the bridge gateway.
	HostFirewall []string `json:"hostFirewall,omitempty"`
	// Unread are the yards left out of the check, once per reason.
	// Converged is then false, and Diagnostic covers only the other yards.
	Unread []UnreadYard `json:"-"`
	// Drifted reports a finding among the yards that were checked. Without
	// one, a status with Unread yards is unknown rather than not converged.
	Drifted bool `json:"-"`
	// Unchecked is why the host could not be compared with the policy, also
	// when another part of the check found drift. Converged is then false.
	Unchecked error `json:"-"`
}

// The values of Convergence.
const (
	Converged          = "converged"
	Drifted            = "drifted"
	ConvergenceUnknown = "unknown"
)

// Convergence says whether the policy is applied. A finding among the checked
// yards counts whatever the unread ones hold; without one they are unknown.
func (status Status) Convergence() string {
	switch {
	case status.Drifted:
		return Drifted
	case len(status.Unread) != 0 || status.Unchecked != nil:
		return ConvergenceUnknown
	}
	return Converged
}

// OnlyUnread reports that nothing but the unread yards keeps Converged false.
func (status Status) OnlyUnread() bool {
	return len(status.Unread) != 0 && !status.Drifted && status.Unchecked == nil
}

// UnreadYard is a registered yard whose settings or saved binding could not
// be read.
type UnreadYard struct {
	Name string
	Err  error
	// Cause tells apart causes whose Err reads alike.
	Cause string
}

// UnreadRefusals returns one refusal per cause that names every yard it
// breaks, the default yard first, then by name.
func UnreadRefusals(unread []UnreadYard, refusal func(names []string, cause error) error) []error {
	unread = slices.Clone(unread)
	slices.SortStableFunc(unread, func(a, b UnreadYard) int {
		if (a.Name == "default") != (b.Name == "default") {
			if a.Name == "default" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	var refusals []error
	for len(unread) != 0 {
		first := unread[0]
		var names []string
		unread = slices.DeleteFunc(unread, func(yard UnreadYard) bool {
			same := yard.Err.Error() == first.Err.Error() && yard.Cause == first.Cause
			if same {
				names = append(names, yard.Name)
			}
			return same
		})
		refusals = append(refusals, refusal(names, first.Err))
	}
	return refusals
}

// NotChecked is the refusal of a status that left yards out.
func NotChecked(names []string, cause error) error {
	return fmt.Errorf("%s could not be checked: %w", yardList(names), cause)
}

func yardList(names []string) string {
	if len(names) == 1 {
		return "yard " + names[0]
	}
	return "yards " + strings.Join(names, ", ")
}

// Status retains the saved policy when the host cannot be reconciled or inspected.
// ErrPairsNotSaved reports network pairs that selected profiles declare
// differently from the saved ones.
var ErrPairsNotSaved = errors.New("network pairs declared by profiles are not saved; run yard network reconcile")

// ErrServicesNotSaved reports host and LAN services that selected profiles
// declare differently from the saved ones.
var ErrServicesNotSaved = errors.New("network services declared by profiles are not saved; run yard network reconcile")

func (s Service) Status(ctx context.Context, yards []Yard, unread ...UnreadYard) (Status, error) {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return Status{}, err
	}
	return s.StatusOf(ctx, stored, yards, unread...)
}

// StatusOf is Status of a policy the caller read, so that checks of the same
// policy agree on its revision. It checks every yard but the unread ones and
// those whose saved binding or resource contracts it cannot read itself.
func (s Service) StatusOf(ctx context.Context, stored StoredPolicy, yards []Yard, unread ...UnreadYard) (Status, error) {
	// With isolation off, pairs restrict nothing and yard init leaves the
	// declared ones unsaved, so status neither resolves nor reports them.
	if !stored.Policy.Isolation && !stored.Policy.AppliedIsolation {
		s.PairSource, s.ServiceSource = nil, nil
	}
	// The host firewall commands come from the saved policy alone, so no
	// planner refusal hides them.
	var hostFirewall []string
	if s.HostFirewallActive != nil && slices.ContainsFunc(stored.Policy.Services, func(service HostService) bool {
		return service.Destination == ServiceGateway
	}) && s.HostFirewallActive() {
		if snapshot, err := s.Host.InspectNetwork(ctx, nil); err == nil {
			hostFirewall = HostFirewallRules(stored.Policy, snapshot.Networks)
		}
	}
	snapshot, unread, err := s.inspectReadable(ctx, stored.Policy, yards, unread)
	unchecked := err
	var plan Plan
	if err == nil {
		s.PairSource = s.keepUnnamedPairs(stored.Policy, snapshot.Unread)
		plan, err = s.prepareFrom(stored, snapshot, Change{})
	}
	if err != nil {
		// A failed declaration does not hide those that resolved unsaved.
		diagnostics := append([]string{err.Error()}, unsavedDeclarations(stored.Policy, plan.Snapshot)...)
		return Status{Policy: stored.Policy, Diagnostic: strings.Join(diagnostics, "; "), HostFirewall: hostFirewall,
			Unread: unread, Drifted: unchecked == nil, Unchecked: unchecked}, nil
	}
	status := Status{Policy: plan.Before.Policy, Converged: !plan.Changed && len(plan.Missing) == 0 && len(unread) == 0, HostFirewall: hostFirewall,
		Unread: unread, Drifted: plan.Changed || len(plan.Missing) != 0}
	var diagnostics []string
	for _, binding := range plan.Missing {
		diagnostics = append(diagnostics, MissingProject(binding).Error())
	}
	if s.PairSource != nil && !slices.Equal(plan.Before.Policy.Pairs, plan.Policy.Pairs) {
		diagnostics = append(diagnostics, ErrPairsNotSaved.Error())
	}
	if s.ServiceSource != nil && !slices.Equal(plan.Before.Policy.Services, plan.Policy.Services) {
		diagnostics = append(diagnostics, ErrServicesNotSaved.Error())
	}
	// Beside unread or missing yards, Converged alone does not tell that others drifted.
	if len(unread)+len(plan.Missing) != 0 && plan.Changed {
		drifted := "the saved network policy is not fully applied"
		if names := plan.updatedYards(); len(names) != 0 {
			drifted = "the network settings of " + yardList(names) + " are not converged"
		}
		if len(unread) != 0 {
			drifted += "; repair the yards that could not be checked, then"
		} else {
			drifted += ";"
		}
		diagnostics = append(diagnostics, drifted+" run yard network reconcile")
	}
	status.Diagnostic = strings.Join(diagnostics, "; ")
	return status, nil
}

func (plan Plan) updatedYards() []string {
	var names []string
	for _, update := range plan.Updates {
		names = append(names, update.Yard.Name)
	}
	return names
}

// inspectReadable observes the yards a status can check and leaves the others
// out of the snapshot: the unread ones, a yard registered differently from its
// saved binding, and one whose stable ID or resource contracts do not resolve.
// Plans that apply anything use inspectNetwork, which refuses each of these.
func (s Service) inspectReadable(ctx context.Context, policy Policy, yards []Yard, unread []UnreadYard) (Snapshot, []UnreadYard, error) {
	broken := map[string]bool{}
	leaveOut := func(yard UnreadYard) {
		broken[yard.Name] = true
		unread = append(unread, yard)
	}
	for _, yard := range unread {
		broken[yard.Name] = true
	}
	var unreadIDs []UnreadYard
	if s.UnreadIDs != nil {
		var err error
		if unreadIDs, err = s.UnreadIDs(); err != nil {
			return Snapshot{}, unread, fmt.Errorf("read stable yard IDs for the network policy: %w", err)
		}
	}
	// Every policy write needs all IDs, also while the policy names no yard by ID.
	for _, yard := range unreadIDs {
		leaveOut(yard)
	}
	if policy.Schema == SchemaIDKeyed && len(unreadIDs) != 0 {
		// An ID that maps to no yard may be one of theirs.
		for _, key := range policyKeys(policy) {
			if domain.YardIDShape(key) && !slices.ContainsFunc(yards, func(y Yard) bool { return y.Name == key }) {
				broken[key] = true
			}
		}
	}
	bindings := map[string]Yard{}
	for _, b := range policy.Bindings {
		bindings[b.Yard.Name] = b.Yard
	}
	yards = slices.DeleteFunc(slices.Clone(yards), func(y Yard) bool {
		saved, bound := bindings[y.Name]
		if !bound || saved == y {
			return false
		}
		leaveOut(UnreadYard{Name: y.Name, Err: fmt.Errorf("its registration differs from its saved network binding, instance %s in project %s on bridge %s (next: restore these settings)",
			saved.Instance, saved.Project, saved.Network)})
		return true
	})
	yards, err := mergeYards(yards, policy)
	if err != nil {
		return Snapshot{}, unread, err
	}
	leftOut := func(name string) bool { return broken[name] }
	// A saved identity of a left out yard may conflict with its instance.
	snapshot, err := s.Host.InspectNetwork(ctx, slices.DeleteFunc(yards, func(y Yard) bool { return leftOut(y.Name) }))
	if err != nil {
		return Snapshot{}, unread, err
	}
	for i := range snapshot.Yards {
		yard := &snapshot.Yards[i]
		if leftOut(yard.Name) {
			continue
		}
		if s.ContractSource != nil {
			if yard.IngressContracts, err = s.ContractSource(yard.Yard); err != nil {
				leaveOut(UnreadYard{Name: yard.Name, Err: fmt.Errorf("resolve its resource contracts: %w", err)})
			}
		}
	}
	// The host also lists the instances of yards it was not asked for.
	snapshot.Yards = slices.DeleteFunc(snapshot.Yards, func(y ObservedYard) bool { return leftOut(y.Name) })
	snapshot.Unread = broken
	return snapshot, unread, nil
}

// keepUnnamedPairs has a report compare no pair to a yard whose stable ID is
// unknown: the saved pair may name it by an ID that maps to no yard.
func (s Service) keepUnnamedPairs(policy Policy, unread map[string]bool) func(Yard) ([]Pair, bool, error) {
	source := s.PairSource
	if source == nil || policy.Schema != SchemaIDKeyed || !slices.ContainsFunc(slices.Collect(maps.Keys(unread)), domain.YardIDShape) {
		return source
	}
	return func(y Yard) ([]Pair, bool, error) {
		pairs, found, err := source(y)
		pairs = slices.DeleteFunc(slices.Clone(pairs), func(pair Pair) bool { return unread[pair.To] })
		for _, pair := range policy.Pairs {
			if pair.From == y.Name && pair.Profile != "" && unread[pair.To] {
				pairs = append(pairs, pair)
			}
		}
		return pairs, found, err
	}
}

// unsavedDeclarations reports the declarations that resolved in snapshot and
// differ from the saved policy.
func unsavedDeclarations(policy Policy, snapshot Snapshot) []string {
	var findings []string
	declared := policy
	known := snapshot.knownYards()
	for _, name := range slices.Sorted(maps.Keys(snapshot.DeclaredPairs)) {
		// As the planner does, pairs to a yard this host no longer has are not saved.
		pairs := slices.DeleteFunc(slices.Clone(snapshot.DeclaredPairs[name]), func(pair Pair) bool { return !known[pair.To] })
		if err := declared.DeclarePairs(name, pairs); err != nil {
			findings = append(findings, err.Error())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(snapshot.DeclaredServices)) {
		if err := declared.DeclareServices(name, snapshot.DeclaredServices[name]); err != nil {
			findings = append(findings, err.Error())
		}
	}
	if !slices.Equal(declared.Pairs, policy.Pairs) {
		findings = append(findings, ErrPairsNotSaved.Error())
	}
	if !slices.Equal(declared.Services, policy.Services) {
		findings = append(findings, ErrServicesNotSaved.Error())
	}
	return findings
}

func (s Service) Prepare(ctx context.Context, yards []Yard, change Change) (Plan, error) {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return Plan{}, err
	}
	return s.prepare(ctx, stored, yards, change)
}

// prepare plans the change against the policy the caller read.
func (s Service) prepare(ctx context.Context, stored StoredPolicy, yards []Yard, change Change) (Plan, error) {
	yards, err := mergeYards(yards, stored.Policy)
	if err != nil {
		return Plan{}, err
	}
	snapshot, err := s.inspectNetwork(ctx, yards)
	if err != nil {
		return Plan{}, err
	}
	return s.prepareFrom(stored, snapshot, change)
}

// prepareFrom plans the change from snapshot.
func (s Service) prepareFrom(stored StoredPolicy, snapshot Snapshot, change Change) (Plan, error) {
	// Declarations resolve independently: every failure is reported.
	var resolveErrs []error
	if s.PairSource != nil {
		snapshot.DeclaredPairs = map[string][]Pair{}
		for _, observed := range snapshot.Yards {
			pairs, found, resolveErr := s.PairSource(observed.Yard)
			if resolveErr != nil {
				resolveErrs = append(resolveErrs, fmt.Errorf("resolve network pairs for yard %s: %w", observed.Name, resolveErr))
			} else if found {
				snapshot.DeclaredPairs[observed.Name] = pairs
			}
		}
	}
	if s.ServiceSource != nil {
		snapshot.DeclaredServices = map[string][]HostService{}
		for _, observed := range snapshot.Yards {
			services, found, resolveErr := s.ServiceSource(observed.Yard)
			if resolveErr != nil {
				resolveErrs = append(resolveErrs, fmt.Errorf("resolve network services for yard %s: %w", observed.Name, resolveErr))
			} else if found {
				snapshot.DeclaredServices[observed.Name] = services
			}
		}
	}
	if len(resolveErrs) != 0 {
		// The host refusals of the planner do not depend on the declarations.
		_, planErr := buildPlan(stored, snapshot, change)
		return Plan{Snapshot: snapshot}, domain.CollectRefusals(append(resolveErrs, planErr)...)
	}
	if s.UseApprovedIngress {
		if s.ContractSource != nil || s.PairSource != nil || s.ServiceSource != nil {
			return Plan{}, errors.New("boot ingress verification cannot use a resource contract or pair source")
		}
		if err := applyApprovedBootIngress(&snapshot, stored.Policy); err != nil {
			return Plan{}, err
		}
	}
	plan, err := buildPlan(stored, snapshot, change)
	if err != nil {
		// Status still reports the declarations that resolved.
		return Plan{Snapshot: snapshot}, err
	}
	return plan, nil
}

func applyApprovedBootIngress(snapshot *Snapshot, policy Policy) error {
	bindings := make(map[Yard]Binding, len(policy.Bindings))
	for _, binding := range policy.Bindings {
		bindings[binding.Yard] = binding
	}
	for index := range snapshot.Yards {
		yard := &snapshot.Yards[index]
		binding, exists := bindings[yard.Yard]
		if !exists || !yard.ProjectFound {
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
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	current, err := s.Prepare(ctx, approved.Yards, approved.Change)
	if err == nil {
		err = CheckApproved(approved, current)
	}
	if err == nil && current.Changed {
		err = s.applyLocked(ctx, current)
	}
	release()
	// Services only add exceptions, so rules that lag behind fail closed
	// until the root helper runs.
	if err == nil {
		err = s.convergeEgress(ctx)
	}
	return err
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
	// A start enforces the saved pairs and services: saving a newly declared
	// pair may restart its target, which only an applied network plan does.
	s.PairSource, s.ServiceSource = nil, nil
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return err
	}
	if !stored.Policy.Isolation && !stored.Policy.AppliedIsolation && stored.Policy.AppliedRevision == stored.Policy.Revision && len(stored.Policy.PendingStart) == 0 && len(stored.Policy.Removing) == 0 {
		return nil
	}
	plan, err := s.Prepare(ctx, []Yard{y}, Change{})
	if err != nil {
		return err
	}
	refusals := []error{plan.missingYard(y)}
	if plan.Changed || len(plan.Policy.PendingStart) > 0 {
		refusals = append(refusals, ErrNotConverged)
	}
	if egressActive(plan.Before.Policy) {
		target, err := targetFor(plan.Before.Policy, y.Network)
		if err == nil {
			err = target.drift(s.Egress, plan.Snapshot.Networks, false)
		}
		refusals = append(refusals, err)
	}
	// A lone ErrNotConverged keeps its identity for the ACL restore in WithStart.
	err = domain.CollectRefusals(refusals...)
	if err == nil && s.Warn != nil {
		for _, binding := range plan.Missing {
			s.Warn(MissingProject(binding))
		}
	}
	return err
}

// pairChanges are the pairs from yard name that the plan saves and the saved
// profile pairs from it that the plan removes.
func (plan Plan) pairChanges(name string) (added, removed []Pair) {
	for _, pair := range plan.Policy.Pairs {
		if pair.From == name && !slices.Contains(plan.Before.Policy.Pairs, pair) {
			added = append(added, pair)
		}
	}
	for _, pair := range plan.Before.Policy.Pairs {
		if pair.From == name && pair.Profile != "" && !slices.Contains(plan.Policy.Pairs, pair) {
			removed = append(removed, pair)
		}
	}
	return added, removed
}

// serviceChanges are the services of yard name that the plan saves and the
// saved ones it removes.
func (plan Plan) serviceChanges(name string) (added, removed []HostService) {
	for _, service := range plan.Policy.Services {
		if service.From == name && !slices.Contains(plan.Before.Policy.Services, service) {
			added = append(added, service)
		}
	}
	for _, service := range plan.Before.Policy.Services {
		if service.From == name && !slices.Contains(plan.Policy.Services, service) {
			removed = append(removed, service)
		}
	}
	return added, removed
}

// StagePlan is the network-policy stage of yard init for one yard.
type StagePlan struct {
	Plan Plan
	// Work says the stage has something to apply; Default that it turns
	// isolation on for a new host.
	Work, Default bool
	// Pairs and Services are what the stage saves and removes for the yard.
	Pairs    [2][]Pair
	Services [2][]HostService
	// Root says what applying it changes on the host as root, if anything.
	Root string
	// Bridge is the foreign-port finding on the yard's bridge, a refusal
	// under isolation; Refusal collects every other refusal.
	Bridge, Refusal error
}

// PlanStage plans the network-policy stage of yard init for yard y from one
// policy read and at most one network inspection. Without isolation it reads
// no network, except on a new host when DefaultOn is set: then the stage
// turns isolation on as yard network isolation on does.
func (s *Service) PlanStage(ctx context.Context, y Yard) (StagePlan, error) {
	if s == nil {
		return StagePlan{}, nil
	}
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return StagePlan{}, err
	}
	p := stored.Policy
	quiet := !p.Isolation && !p.AppliedIsolation && p.AppliedRevision == p.Revision && len(p.PendingStart) == 0 && len(p.Removing) == 0
	unsaved := stored.Content == "" && stored.Pairs == "" && stored.Services == ""
	if quiet && !(s.DefaultOn && unsaved) {
		return StagePlan{}, nil
	}
	yards, err := mergeYards([]Yard{y}, p)
	if err != nil {
		return StagePlan{}, err
	}
	snapshot, err := s.inspectNetwork(ctx, yards)
	if err != nil {
		return StagePlan{}, err
	}
	var change Change
	if quiet {
		if snapshot.Instances != 0 {
			return StagePlan{}, nil
		}
		on := true
		change.Isolation = &on
	}
	plan, planErr := s.prepareFrom(stored, snapshot, change)
	stage := StagePlan{Plan: plan, Default: quiet, Work: planErr == nil && (plan.Changed || len(plan.Policy.PendingStart) > 0)}
	var bridges []error
	if quiet || egressActive(p) {
		bridges = append(bridges, bridgeFinding(y.Network, snapshot.Networks[y.Network]))
	}
	refusals := []error{planErr, plan.missingYard(y)}
	egressErr := error(nil)
	if quiet {
		_, egressErr = PrepareEgress(plan.FinalPolicy(), y.Network, plan.Snapshot.Networks)
		if available, ok := s.Egress.(interface{ Available() error }); ok {
			refusals = append(refusals, available.Available())
		}
	} else if target, err := targetFor(p, y.Network); err != nil {
		egressErr = err
	} else if planErr == nil && egressActive(p) {
		egressErr = target.drift(s.Egress, plan.Snapshot.Networks, false)
	}
	switch {
	case errors.Is(egressErr, ErrForeignBridgePort):
		bridges = append(bridges, egressErr)
	case errors.Is(egressErr, ErrEgressNotConverged):
		stage.Work = true
	default:
		refusals = append(refusals, egressErr)
	}
	if planErr == nil {
		if stage.Work {
			stage.Root = s.rootWork(plan)
		}
		stage.Pairs[0], stage.Pairs[1] = plan.pairChanges(y.Name)
		stage.Services[0], stage.Services[1] = plan.serviceChanges(y.Name)
	}
	stage.Bridge, stage.Refusal = domain.CollectRefusals(bridges...), domain.CollectRefusals(refusals...)
	return stage, nil
}

// rootWork says what applying plan p changes on the host as root, or "".
func (s Service) rootWork(p Plan) string {
	drift := s.EgressDrift(p.FinalPolicy(), p.Snapshot.Networks)
	if s.Egress != nil && drift != nil && !errors.Is(drift, ErrEgressHostNetworksChanged) {
		return "apply the host egress rules"
	}
	if p.StartsWeightedVM() {
		return "apply the VM CPU weight"
	}
	return ""
}

// StartsWeightedVM reports whether applying the plan starts a VM whose CPU
// weight only root can apply.
func (p Plan) StartsWeightedVM() bool {
	return p.Changed && slices.ContainsFunc(p.Snapshot.Yards, func(y ObservedYard) bool {
		if !y.InstanceFound || y.InstanceInfo.Type != domain.YardVM || y.InstanceInfo.Config["user.subyard.vm_cpu_weight"] == "" {
			return false
		}
		running := strings.EqualFold(y.InstanceInfo.Status, "running")
		return slices.Contains(p.Policy.PendingStart, y.Name) && !running ||
			p.Physical && running && slices.ContainsFunc(p.Updates, func(u Update) bool { return u.Yard.Yard == y.Yard })
	})
}

// Declarations are the pairs and services that the profiles of yard y declare.
func (s *Service) Declarations(y Yard) ([]Pair, []HostService, error) {
	var pairs []Pair
	var services []HostService
	var pairErr, serviceErr error
	if s != nil && s.PairSource != nil {
		pairs, _, pairErr = s.PairSource(y)
	}
	if s != nil && s.ServiceSource != nil {
		services, _, serviceErr = s.ServiceSource(y)
	}
	return pairs, services, domain.CollectRefusals(pairErr, serviceErr)
}

// EnsureInit applies the network-policy stage of yard init for yard y.
func (s Service) EnsureInit(ctx context.Context, y Yard) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	stage, err := s.PlanStage(ctx, y)
	if err == nil {
		err = domain.CollectRefusals(stage.Bridge, stage.Refusal)
	}
	if err == nil && stage.Plan.Changed {
		err = s.applyLocked(ctx, stage.Plan)
	}
	release()
	if err == nil {
		err = s.convergeEgress(ctx)
	}
	return err
}

func (s Service) Ensure(ctx context.Context, y Yard) error {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil {
		return err
	}
	if !stored.Policy.Isolation && !stored.Policy.AppliedIsolation && stored.Policy.AppliedRevision == stored.Policy.Revision && len(stored.Policy.PendingStart) == 0 && len(stored.Policy.Removing) == 0 {
		return nil
	}
	plan, err := s.Prepare(ctx, []Yard{y}, Change{})
	if err == nil {
		err = plan.missingYard(y)
	}
	if err != nil {
		return err
	}
	return s.Apply(ctx, plan)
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
	if err != nil {
		return err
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
	s.PairSource, s.ServiceSource = nil, nil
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
	paired := slices.ContainsFunc(stored.Policy.Pairs, func(pair Pair) bool { return pair.From == y.Name || pair.To == y.Name }) ||
		slices.ContainsFunc(stored.Policy.Services, func(service HostService) bool { return service.From == y.Name })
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

// RetainedBinding is the binding resource must have after the removal when the
// teardown keeps it. The policy cleanup restores what isolation changed in the
// yard's project and default profile: the network access and the eth0 device.
func (plan RemovalPlan) RetainedBinding(resource ports.TeardownResource) (string, error) {
	index := slices.IndexFunc(plan.Stored.Policy.Bindings, func(b Binding) bool { return b.Yard == plan.Yard })
	if index < 0 {
		return resource.Binding, nil
	}
	original := plan.Stored.Policy.Bindings[index]
	restored := maps.Clone(resource.Observed)
	switch {
	case resource.Kind == "project" && resource.Name == plan.Yard.Project:
		config, ok := restored["config"].(map[string]string)
		if !ok {
			return "", fmt.Errorf("teardown inventory omitted the project settings: kind=%s name=%s", resource.Kind, resource.Name)
		}
		config = maps.Clone(config)
		delete(config, "restricted.networks.access")
		if original.OriginalAccess != "" {
			config["restricted.networks.access"] = original.OriginalAccess
		}
		restored["config"] = config
	case resource.Kind == "profile" && resource.Name == "default":
		devices, ok := restored["devices"].(map[string]map[string]string)
		if !ok || devices == nil {
			return "", fmt.Errorf("teardown inventory omitted the default profile devices: kind=%s name=%s", resource.Kind, resource.Name)
		}
		devices = maps.Clone(devices)
		devices["eth0"] = original.OriginalNIC
		restored["devices"] = devices
	default:
		return resource.Binding, nil
	}
	return ports.TeardownBinding(resource.Kind, restored)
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
	err = s.withRemovalsLocked(ctx, approved, remove, after)
	release()
	// The host egress table follows the policy without the removed yards,
	// their services and, with the last binding, the table itself.
	if err == nil {
		err = s.convergeEgress(ctx)
	}
	return err
}

func (s Service) withRemovalsLocked(ctx context.Context, approved []RemovalPlan, remove, after func() error) error {
	var err error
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
			slices.ContainsFunc(before.Policy.Pairs, func(pair Pair) bool { return pair.From == plan.Yard.Name || pair.To == plan.Yard.Name }) ||
			slices.ContainsFunc(before.Policy.Services, func(service HostService) bool { return service.From == plan.Yard.Name })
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
	applying.Services = slices.Clone(pending.Services)
	for _, name := range targets {
		applying.Links = slices.DeleteFunc(applying.Links, func(link Link) bool { return link.A == name || link.B == name })
		applying.forgetPairs(name)
		applying.Services = slices.DeleteFunc(applying.Services, func(service HostService) bool { return service.From == name })
	}
	applying.Revision++
	complete := applying
	complete.Links = slices.Clone(applying.Links)
	complete.Pairs = slices.Clone(applying.Pairs)
	complete.Services = slices.Clone(applying.Services)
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

// BindsYard reports whether the saved policy binds the yard named name: its
// fixed address is on the shared bridge, which a reset of it keeps.
func (s *Service) BindsYard(ctx context.Context, name string) (bool, error) {
	if s == nil || s.Host == nil {
		return false, nil
	}
	stored, err := s.Host.ReadPolicy(ctx)
	if errors.Is(err, ErrPolicyStoreAbsent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(stored.Policy.Bindings, func(binding Binding) bool { return binding.Yard.Name == name }), nil
}
