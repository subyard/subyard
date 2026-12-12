package yardnetwork

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// EgressTable is the host nftables table that drops traffic from the isolated
// bridge to the host and to special-use networks, except replies, including
// connections opened before it applied. It only drops.
const EgressTable = "subyard_egress"

// ErrEgressNotConverged reports applied host egress rules that differ from the policy.
var ErrEgressNotConverged = errors.New("yard egress rules are not applied; run yard network reconcile")

// ErrEgressHostNetworksChanged reports applied rules that match the policy but
// not the host's current connected prefixes. It is drift for status and
// reconcile, never a start refusal.
var ErrEgressHostNetworksChanged = errors.New("host networks changed; run yard network reconcile")

// ErrForeignBridgePort reports a yard bridge port that is no Incus
// instance's host interface, such as an uplink, or ports Incus did not list:
// yards would reach that network at layer 2 past the host egress rules.
// Under isolation it refuses the transitions that depend on those rules;
// running yards keep running. Without isolation it is a status finding.
var ErrForeignBridgePort = errors.New("a yard bridge may carry a port that no Incus instance owns")

// PortsUnreadable and PortsUnlisted are why a bridge's ports are unknown:
// a read failed, or Incus omitted the list, as it does for a bridge that is
// not a kernel bridge or whose port directory it cannot read.
const (
	PortsUnreadable = "Incus cannot read them"
	PortsUnlisted   = "Incus did not list them"
)

// BridgePortError is a yard bridge that carries foreign ports or whose ports
// are unknown. It is ErrForeignBridgePort.
type BridgePortError struct {
	Bridge  string
	Ports   []string
	Unknown string
	// Detail is the failed read's own text, for local diagnostics only.
	Detail string
}

func (e *BridgePortError) Unwrap() error { return ErrForeignBridgePort }

func (e *BridgePortError) Error() string {
	text := ErrForeignBridgePort.Error() + ": " + e.Public()
	if e.Detail != "" {
		text += ": " + e.Detail
	}
	return text
}

// Public names the bridge and its finding without the failed read's text.
func (e *BridgePortError) Public() string {
	if e.Unknown != "" {
		return fmt.Sprintf("the ports of bridge %s are unknown: %s", e.Bridge, e.Unknown)
	}
	return fmt.Sprintf("%s on bridge %s; detach it from the bridge", strings.Join(e.Ports, ", "), e.Bridge)
}

// Retry is the step that clears the finding.
func (e *BridgePortError) Retry() string {
	switch e.Unknown {
	case "":
		return "detach the port from the bridge"
	case PortsUnreadable:
		return "check that Incus can read the state of bridge " + e.Bridge
	default:
		return "check the state of bridge " + e.Bridge + " and that Incus can read its ports"
	}
}

// ForeignPortRefusal refuses bridge when it carries a foreign port or its
// ports are unknown.
func ForeignPortRefusal(bridge string, network Network) error {
	if network.PortsUnknown == "" && len(network.ForeignPorts) == 0 {
		return nil
	}
	return &BridgePortError{Bridge: bridge, Ports: slices.Clone(network.ForeignPorts), Unknown: network.PortsUnknown, Detail: network.PortsError}
}

// OnlyBridgePortFindings reports whether err consists of bridge findings
// alone, which refuse transitions but never stop running yards.
func OnlyBridgePortFindings(err error) bool {
	switch typed := err.(type) {
	case *BridgePortError:
		return true
	case interface{ Unwrap() []error }:
		causes := typed.Unwrap()
		return len(causes) != 0 && !slices.ContainsFunc(causes, func(cause error) bool { return !OnlyBridgePortFindings(cause) })
	case interface{ Unwrap() error }:
		return OnlyBridgePortFindings(typed.Unwrap())
	}
	return false
}

// withoutPorts are networks without their port findings, which the egress
// rules refuse but do not contain: drift compares only the rules.
func withoutPorts(networks map[string]Network) map[string]Network {
	cleared := make(map[string]Network, len(networks))
	for name, network := range networks {
		network.ForeignPorts, network.PortsUnknown, network.PortsError = nil, "", ""
		cleared[name] = network
	}
	return cleared
}

// egressDenied are the special-use IPv4 ranges a yard never reaches through the host.
var egressDenied = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4"}

// egressDenied6 are the IPv6 unique-local, link-local, multicast and NAT64 ranges;
// NAT64 would otherwise reach the special-use IPv4 ranges.
var egressDenied6 = []string{"64:ff9b::/96", "64:ff9b:1::/48", "fc00::/7", "fe80::/10", "ff00::/8"}

// EgressRecord is the host egress state a root context last applied: the
// digest of the rendered rules, the digest of those rules without the host's
// connected prefixes, and the bridge they cover, empty after removal.
type EgressRecord struct {
	Digest     string `json:"digest"`
	BaseDigest string `json:"baseDigest"`
	Bridge     string `json:"bridge"`
}

// EgressHost applies and reads the host egress rules. Apply needs root.
type EgressHost interface {
	ReadEgress() (*EgressRecord, error)
	// ConnectedPrefixes returns the destinations of the host's on-link routes
	// on every interface but loopback and bridge, without default routes.
	ConnectedPrefixes(bridge string) ([]netip.Prefix, error)
	ApplyEgress(ctx context.Context, script string, record EgressRecord) error
}

// EgressAllow is a saved service of a yard bound to the isolated bridge:
// the yard's fixed IPv4, the protocol and port, and the destination,
// ServiceGateway or an IPv4 prefix beyond the host.
type EgressAllow struct {
	Source      string
	Protocol    string
	Port        int
	Destination string
}

// egressAllows lists the saved services of the yards bound to bridge.
func egressAllows(policy Policy, bridge string) []EgressAllow {
	var allows []EgressAllow
	for _, service := range policy.Services {
		for _, binding := range policy.Bindings {
			if binding.Yard.Name == service.From && binding.Yard.Network == bridge {
				allow := EgressAllow{Source: binding.IPv4, Protocol: service.Protocol, Port: service.Port, Destination: service.Destination}
				if !slices.Contains(allows, allow) {
					allows = append(allows, allow)
				}
			}
		}
	}
	slices.SortFunc(allows, func(a, b EgressAllow) int {
		return cmp.Or(strings.Compare(a.Destination, b.Destination), strings.Compare(a.Source, b.Source),
			strings.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Port, b.Port))
	})
	return allows
}

// HostFirewallRules are the ufw commands that an active host firewall needs
// to admit the saved services on the bridge gateway. Subyard leaves the host
// firewall to the operator: status and the security audit print them.
func HostFirewallRules(policy Policy, networks map[string]Network) []string {
	target, err := targetFor(policy, "")
	if err != nil || target.Bridge == "" || !egressActive(policy) {
		return nil
	}
	gateway, err := netip.ParsePrefix(networks[target.Bridge].Config["ipv4.address"])
	if err != nil || !gateway.Addr().Is4() {
		return nil
	}
	var rules []string
	for _, allow := range target.Allows {
		if allow.Destination == ServiceGateway {
			rules = append(rules, fmt.Sprintf("ufw allow in on %s from %s to %s port %d proto %s",
				target.Bridge, allow.Source, gateway.Addr(), allow.Port, allow.Protocol))
		}
	}
	return rules
}

func egressActive(policy Policy) bool { return policy.Isolation || policy.AppliedIsolation }

// egressDestinations returns the IPv4 and IPv6 forward deny sets: the fixed
// special-use ranges and the host's connected prefixes they do not cover. An
// nft interval set refuses overlapping elements, so a prefix inside another is
// dropped. Prefixes shorter than /8 (IPv4) or /16 (IPv6), as tunnels configure
// to carry all traffic, are ignored so Internet egress stays open.
func egressDestinations(connected []netip.Prefix) (string, string) {
	prefixes := []netip.Prefix{}
	for _, text := range append(slices.Clone(egressDenied), egressDenied6...) {
		prefixes = append(prefixes, netip.MustParsePrefix(text))
	}
	for _, prefix := range connected {
		floor := 16
		if prefix.Addr().Is4() {
			floor = 8
		}
		if prefix.IsValid() && prefix.Bits() >= floor && !prefix.Addr().IsLinkLocalUnicast() {
			prefixes = append(prefixes, prefix.Masked())
		}
	}
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})
	var v4, v6 []string
	var kept []netip.Prefix
	for _, prefix := range prefixes {
		if slices.ContainsFunc(kept, func(k netip.Prefix) bool { return k.Bits() <= prefix.Bits() && k.Contains(prefix.Addr()) }) {
			continue
		}
		kept = append(kept, prefix)
		if prefix.Addr().Is4() {
			v4 = append(v4, prefix.String())
		} else {
			v6 = append(v6, prefix.String())
		}
	}
	return strings.Join(v4, ", "), strings.Join(v6, ", ")
}

// RenderEgress returns one atomic nft script that replaces the table with the
// rules for bridge, or only removes the table when bridge is empty. Besides the
// special-use ranges, forward denies the host's connected prefixes. Each allow
// admits one saved service from its yard's fixed IPv4 before the drops: on
// input to the bridge gateway, on forward to an IPv4 prefix beyond the host.
func RenderEgress(bridge string, networks map[string]Network, connected []netip.Prefix, allows ...EgressAllow) (string, error) {
	removal := "add table inet " + EgressTable + "\ndelete table inet " + EgressTable + "\n"
	if bridge == "" {
		return removal, nil
	}
	network, found := networks[bridge]
	if !domain.SafeName(bridge) || !found || !network.Managed || network.Type != "bridge" {
		return "", fmt.Errorf("yard egress bridge %q is not a managed Incus bridge", bridge)
	}
	// Host traffic bridged from an uplink would match the yard rules, and
	// yards would reach the LAN at layer 2 past them.
	if err := ForeignPortRefusal(bridge, network); err != nil {
		return "", err
	}
	accept := ""
	dhcp := "255.255.255.255"
	if gateway4, err := netip.ParsePrefix(network.Config["ipv4.address"]); err == nil && gateway4.Addr().Is4() {
		dhcp = gateway4.Addr().String() + ", " + dhcp
		accept += fmt.Sprintf("\t\tip daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", gateway4.Addr())
	}
	accept = fmt.Sprintf("\t\tip daddr { %s } udp dport 67 accept\n", dhcp) + accept
	if gateway6, err := netip.ParsePrefix(network.Config["ipv6.address"]); err == nil && gateway6.Addr().Is6() {
		accept += fmt.Sprintf("\t\tip6 daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", gateway6.Addr())
	}
	services, forwarded := "", ""
	for _, allow := range allows {
		source, err := netip.ParseAddr(allow.Source)
		if err != nil || !source.Is4() || allow.Protocol != "tcp" && allow.Protocol != "udp" || allow.Port < 1 || allow.Port > 65535 {
			return "", fmt.Errorf("invalid yard egress service %+v", allow)
		}
		if allow.Destination == ServiceGateway {
			if gateway4, err := netip.ParsePrefix(network.Config["ipv4.address"]); err == nil && gateway4.Addr().Is4() {
				services += fmt.Sprintf("\t\tip saddr %s ip daddr %s %s dport %d accept\n", source, gateway4.Addr(), allow.Protocol, allow.Port)
			}
			continue
		}
		destination, err := netip.ParsePrefix(allow.Destination)
		if err != nil || !destination.Addr().Is4() || destination.Masked() != destination {
			return "", fmt.Errorf("invalid yard egress service destination %q", allow.Destination)
		}
		forwarded += fmt.Sprintf("\t\tip saddr %s ip daddr %s %s dport %d accept\n", source, destination, allow.Protocol, allow.Port)
	}
	accept += services
	denied, denied6 := egressDestinations(connected)
	return removal + fmt.Sprintf(`table inet %[1]s {
	chain input {
		type filter hook input priority filter; policy accept;
		iifname %[2]q jump yard_input
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		iifname %[2]q oifname != %[2]q jump yard_forward
	}
	chain yard_input {
		ct direction reply accept
		meta l4proto { icmp, ipv6-icmp } ct state related accept
		ip6 daddr ff02::1:2 udp dport 547 accept
%[3]s		ip6 daddr fe80::/10 meta l4proto { tcp, udp } th dport 53 accept
		icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept
		drop
	}
	chain yard_forward {
		ct direction reply accept
		meta l4proto { icmp, ipv6-icmp } ct state related accept
%[6]s		ip daddr { %[4]s } drop
		ip6 daddr { %[5]s } drop
	}
}
`, EgressTable, bridge, accept, denied, denied6, forwarded), nil
}

// EgressDigest identifies a rendered egress script.
func EgressDigest(script string) string {
	sum := sha256.Sum256([]byte(script))
	return hex.EncodeToString(sum[:])
}

// egressTarget is what the host egress table holds for a policy: the one
// bridge active isolation covers and the services of the yards bound to it.
// An empty bridge means no table. Every apply, check and schedule uses it.
type egressTarget struct {
	Bridge string
	Allows []EgressAllow
}

// targetFor returns the target of policy: the bound yards' bridge, else the
// bridge the caller names, or none when isolation is inactive.
func targetFor(policy Policy, requested string) (egressTarget, error) {
	if !egressActive(policy) {
		return egressTarget{}, nil
	}
	bound := ""
	for _, binding := range policy.Bindings {
		if bound != "" && bound != binding.Yard.Network {
			return egressTarget{}, errors.New("yard isolation requires all yards on the same managed bridge")
		}
		bound = binding.Yard.Network
	}
	if bound != "" && requested != "" && requested != bound {
		return egressTarget{}, fmt.Errorf("yard isolation covers bridge %s, not %s", bound, requested)
	}
	if bound == "" {
		bound = requested
	}
	if bound == "" {
		return egressTarget{}, nil
	}
	return egressTarget{Bridge: bound, Allows: egressAllows(policy, bound)}, nil
}

// FinalPolicy is the policy a completed apply of the plan saves, as far as
// the host egress rules follow it: isolation applied, removed yards gone.
func (p Plan) FinalPolicy() Policy {
	final := p.Policy
	final.AppliedRevision, final.AppliedIsolation = final.Revision, final.Isolation
	final.Bindings = slices.DeleteFunc(slices.Clone(final.Bindings), func(binding Binding) bool {
		return !final.Isolation || slices.Contains(final.Removing, binding.Yard.Name)
	})
	final.Services = slices.DeleteFunc(slices.Clone(final.Services), func(service HostService) bool {
		return slices.Contains(final.Removing, service.From)
	})
	final.Removing = nil
	return final
}

// render returns the script of the target, the removal of the table when it
// has no bridge.
func (t egressTarget) render(networks map[string]Network, connected []netip.Prefix) (string, error) {
	return RenderEgress(t.Bridge, networks, connected, t.Allows...)
}

// drift compares the applied record with the target. A start compares only
// the rules without host prefixes (withHost false); status and reconcile also
// report changed host networks. Without a bridge, rules that remain are
// drift and no record or a removal record is converged.
func (t egressTarget) drift(egress EgressHost, networks map[string]Network, withHost bool) error {
	if egress == nil {
		return fmt.Errorf("%w: host egress state is unavailable", ErrEgressNotConverged)
	}
	record, err := egress.ReadEgress()
	if err != nil {
		return err
	}
	if t.Bridge == "" {
		if record != nil && record.Bridge != "" {
			return fmt.Errorf("%w: no yard is isolated but host egress rules remain on bridge %s", ErrEgressNotConverged, record.Bridge)
		}
		return nil
	}
	if record == nil || record.Bridge != t.Bridge {
		return fmt.Errorf("%w: bridge %s has no host egress rules", ErrEgressNotConverged, t.Bridge)
	}
	networks = withoutPorts(networks)
	base, err := t.render(networks, nil)
	if err != nil {
		return err
	}
	if EgressDigest(base) != record.BaseDigest {
		return fmt.Errorf("%w: host egress rules differ from the current bridge settings and saved services", ErrEgressNotConverged)
	}
	if !withHost {
		return nil
	}
	connected, err := egress.ConnectedPrefixes(t.Bridge)
	if err != nil {
		return err
	}
	script, err := t.render(networks, connected)
	if err == nil && EgressDigest(script) != record.Digest {
		err = ErrEgressHostNetworksChanged
	}
	return err
}

// EgressDrift reports whether the applied host egress rules differ from the
// rules policy needs, including changed host networks. A command compares
// them with the policy it leaves behind to decide whether the root helper runs.
func (s Service) EgressDrift(policy Policy, networks map[string]Network) error {
	target, err := targetFor(policy, "")
	if err != nil {
		return err
	}
	return domain.CollectRefusals(target.drift(s.Egress, networks, true), ForeignPortRefusal(target.Bridge, networks[target.Bridge]))
}

// CheckEgress reports whether the applied host egress rules match the saved
// policy for bridge, or for the bound bridge when bridge is empty.
func (s Service) CheckEgress(ctx context.Context, bridge string) error {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil && !errors.Is(err, ErrPolicyStoreAbsent) {
		return err
	}
	return s.CheckEgressOf(ctx, stored.Policy, bridge)
}

// CheckEgressOf is CheckEgress against a policy the caller read.
func (s Service) CheckEgressOf(ctx context.Context, policy Policy, bridge string) error {
	target, err := targetFor(policy, bridge)
	if err != nil {
		return err
	}
	var networks map[string]Network
	if target.Bridge != "" {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return err
		}
		networks = snapshot.Networks
	}
	return domain.CollectRefusals(target.drift(s.Egress, networks, true), ForeignPortRefusal(target.Bridge, networks[target.Bridge]))
}

// HostAssessment is what one read of the saved policy and one network
// inspection show of the host egress rules and the yard bridges.
type HostAssessment struct {
	// Isolated says that isolation is active, or that the saved policy
	// cannot be read while Incus answers; only then do bridge findings refuse.
	Isolated bool
	// Policy and Read are the failed policy read and network inspection.
	Policy, Read error
	// Egress are the differences of the applied egress rules from the
	// policy, or why they cannot be compared.
	Egress []error
	// Bridges are the BridgePortErrors of the yard bridges.
	Bridges []error
}

// Refusal is what the assessment refuses for a transition that depends on
// the egress rules: under isolation, every bridge finding and every failed
// read that may hide one.
func (a HostAssessment) Refusal() error {
	if !a.Isolated {
		return nil
	}
	return domain.CollectRefusals(append([]error{a.Policy, a.Read}, a.Bridges...)...)
}

// Assess reads the saved policy and inspects the network once each. The
// yard bridges are those of the observed yards, the saved bindings, the
// registered yards and the egress target, which bridge names as for
// CheckEgress.
func (s Service) Assess(ctx context.Context, bridge string, registered []Yard) HostAssessment {
	stored, policyErr := s.Host.ReadPolicy(ctx)
	snapshot, readErr := s.Host.InspectNetwork(ctx, nil)
	return s.assess(stored, policyErr, snapshot, readErr, bridge, registered)
}

// AssessPolicy is Assess of the policy read the caller made.
func (s Service) AssessPolicy(ctx context.Context, stored StoredPolicy, policyErr error, registered []Yard) HostAssessment {
	snapshot, readErr := s.Host.InspectNetwork(ctx, nil)
	return s.assess(stored, policyErr, snapshot, readErr, "", registered)
}

func (s Service) assess(stored StoredPolicy, policyErr error, snapshot Snapshot, readErr error, bridge string, registered []Yard) HostAssessment {
	a := HostAssessment{Read: readErr}
	if policyErr != nil && !errors.Is(policyErr, ErrPolicyStoreAbsent) {
		// An unreachable Incus runs no yard and has no policy to read.
		a.Policy, a.Isolated = policyErr, !domain.IncusUnreachable(policyErr)
		stored = StoredPolicy{}
	} else {
		a.Isolated = egressActive(stored.Policy)
	}
	target, targetErr := targetFor(stored.Policy, bridge)
	switch {
	case s.Egress == nil || a.Policy != nil:
	case targetErr != nil:
		a.Egress = []error{targetErr}
	case readErr == nil || target.Bridge == "":
		if err := target.drift(s.Egress, snapshot.Networks, true); err != nil {
			a.Egress = []error{err}
		}
	}
	if readErr != nil {
		return a
	}
	bridges := []string{target.Bridge}
	for _, observed := range snapshot.Yards {
		bridges = append(bridges, observed.Network)
	}
	for _, binding := range stored.Policy.Bindings {
		bridges = append(bridges, binding.Yard.Network)
	}
	for _, yard := range registered {
		bridges = append(bridges, yard.Network)
	}
	a.Bridges = snapshot.BridgeFindings(bridges...)
	return a
}

// BridgeFindings are the BridgePortErrors of the named bridges, one per
// bridge in name order.
func (snapshot Snapshot) BridgeFindings(bridges ...string) []error {
	bridges = slices.Clone(bridges)
	slices.Sort(bridges)
	var findings []error
	for _, name := range slices.Compact(bridges) {
		if err := ForeignPortRefusal(name, snapshot.Networks[name]); name != "" && err != nil {
			findings = append(findings, err)
		}
	}
	return findings
}

// PrepareEgress renders the rules policy needs, so a refusal stops a command
// before it changes anything, and reports whether they need a table and so
// nft. The host prefixes cannot refuse.
func PrepareEgress(policy Policy, networks map[string]Network) (bool, error) {
	target, err := targetFor(policy, "")
	if err == nil {
		_, err = target.render(networks, nil)
	}
	return target.Bridge != "", err
}

// ApplyEgress replaces the host egress rules from the policy. Only root
// contexts call it: provisioning, the boot reconciler and the network command
// through sudo. Bridge names the caller's bridge, if any; the bound bridge wins.
func (s Service) ApplyEgress(ctx context.Context, bridge string) error {
	if s.Lock == nil || s.Egress == nil {
		return errors.New("host network policy lock and egress rules are required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil && !errors.Is(err, ErrPolicyStoreAbsent) {
		return err
	}
	// Every converge runs the transaction, removal too: a table whose record
	// an interrupted apply never wrote goes as well.
	target, err := targetFor(stored.Policy, bridge)
	if err != nil {
		return err
	}
	var networks map[string]Network
	var connected []netip.Prefix
	if target.Bridge != "" {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return err
		}
		if connected, err = s.Egress.ConnectedPrefixes(target.Bridge); err != nil {
			return err
		}
		networks = snapshot.Networks
	}
	script, err := target.render(networks, connected)
	if err != nil {
		return err
	}
	base, err := target.render(networks, nil)
	if err != nil {
		return err
	}
	return s.Egress.ApplyEgress(ctx, script, EgressRecord{Digest: EgressDigest(script), BaseDigest: EgressDigest(base), Bridge: target.Bridge})
}

// convergeEgress applies the host egress rules through the root helper when
// they differ from the saved policy. It runs after the lock is released: the
// helper takes it itself. Changed host networks alone wait for a reconcile.
func (s Service) convergeEgress(ctx context.Context) error {
	if s.ApplyEgressAsRoot == nil || s.Egress == nil {
		return nil
	}
	if err := s.CheckEgress(ctx, ""); err == nil || errors.Is(err, ErrEgressHostNetworksChanged) {
		return nil
	}
	if err := s.ApplyEgressAsRoot(ctx); err != nil {
		return fmt.Errorf("%w; run yard network reconcile", err)
	}
	return nil
}
