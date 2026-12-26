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
	"time"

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

// ErrForeignBridgePort reports a yard bridge port that is no Incus instance's
// host interface, such as an uplink, or ports Incus did not list: yards would
// reach that network at layer 2 past the host egress rules. Under isolation it
// refuses the transitions that depend on those rules; otherwise it is a finding.
var ErrForeignBridgePort = errors.New("a yard bridge may carry a port that no Incus instance owns")

// BridgePortError is a yard bridge with foreign or unknown ports.
type BridgePortError struct {
	Bridge  string
	Ports   []string
	Unknown bool
}

func (e *BridgePortError) Unwrap() error { return ErrForeignBridgePort }

func (e *BridgePortError) Error() string {
	message, next := e.ActivationDiagnostic()
	return message + "; " + next
}

// ActivationDiagnostic names the bridge, its finding and the step that clears it.
func (e *BridgePortError) ActivationDiagnostic() (string, string) {
	if e.Unknown {
		return fmt.Sprintf("%v: Incus did not list the ports of bridge %s", ErrForeignBridgePort, e.Bridge),
			"check that Incus can read the state of bridge " + e.Bridge
	}
	return fmt.Sprintf("%v: %s on bridge %s", ErrForeignBridgePort, strings.Join(e.Ports, ", "), e.Bridge),
		"detach it from the bridge"
}

// bridgeFinding is the BridgePortError of a managed bridge, if any.
func bridgeFinding(bridge string, network Network) error {
	if network.Type != "bridge" || !network.PortsUnknown && len(network.ForeignPorts) == 0 {
		return nil
	}
	return &BridgePortError{Bridge: bridge, Ports: slices.Clone(network.ForeignPorts), Unknown: network.PortsUnknown}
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
	// MarkEgressPending records rules on bridge as not applied, so every
	// check reports drift until an apply completes.
	MarkEgressPending(bridge string) error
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
	if err := bridgeFinding(bridge, network); err != nil {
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
	// Rules follow bound yards: while none is bound there are none to apply,
	// to check or to report as drift.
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
	// Rendering first reports a bridge the rules cannot cover, applied or not.
	base, err := t.render(networks, nil)
	if err != nil {
		return err
	}
	if record == nil || record.Bridge != t.Bridge {
		return fmt.Errorf("%w: bridge %s has no host egress rules", ErrEgressNotConverged, t.Bridge)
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
	return target.drift(s.Egress, networks, true)
}

// ReadError is a check that could not read the host: it found no drift.
type ReadError struct{ error }

func (err ReadError) Unwrap() error { return err.error }

// CheckEgress reports whether the applied host egress rules match the saved
// policy. Without an isolated bridge it also reports foreign ports on bridge,
// the caller's yard bridge, if any: a finding that refuses nothing.
func (s Service) CheckEgress(ctx context.Context, bridge string) error {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil && !errors.Is(err, ErrPolicyStoreAbsent) {
		return ReadError{err}
	}
	return s.CheckEgressOf(ctx, stored.Policy, bridge)
}

// CheckEgressOf is CheckEgress against a policy the caller read.
func (s Service) CheckEgressOf(ctx context.Context, policy Policy, bridge string) error {
	target, err := targetFor(policy, "")
	if err != nil {
		return err
	}
	var networks map[string]Network
	if target.Bridge != "" || bridge != "" {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return ReadError{err}
		}
		networks = snapshot.Networks
	}
	err = target.drift(s.Egress, networks, true)
	if target.Bridge == "" && bridge != "" {
		err = domain.CollectRefusals(err, bridgeFinding(bridge, networks[bridge]))
	}
	return err
}

// PrepareEgress renders the rules policy needs, so a refusal stops a command
// before it changes anything, and reports whether they need a table and so
// nft. While no yard is bound, active isolation only refuses a foreign port
// on bridge, the caller's yard bridge. The host prefixes cannot refuse.
func PrepareEgress(policy Policy, bridge string, networks map[string]Network) (bool, error) {
	target, err := targetFor(policy, "")
	if err != nil {
		return false, err
	}
	if target.Bridge == "" {
		if egressActive(policy) && bridge != "" {
			return false, bridgeFinding(bridge, networks[bridge])
		}
		return false, nil
	}
	_, err = target.render(networks, nil)
	return true, err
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
	return s.applyEgressLocked(ctx, bridge)
}

// ReapplyEgress applies the host egress rules again after a firewall reload
// dropped them, as a restart of nftables.service does. Without a record no
// rules were applied since boot, and the boot reconciler applies them. The
// record is marked pending first, so a failed apply shows as drift. It waits
// for the host lock as long as a holder, such as a managed start, keeps it;
// only the apply itself is bounded by limit.
func (s Service) ReapplyEgress(ctx context.Context, limit time.Duration) error {
	if s.Lock == nil || s.Egress == nil {
		return errors.New("host network policy lock and egress rules are required")
	}
	// The record lives beside the lock: without it, there is no lock either.
	record, err := s.Egress.ReadEgress()
	if err != nil || record == nil {
		return err
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		// Without the lock the rules stay dropped: show them as drift.
		return errors.Join(err, s.Egress.MarkEgressPending(record.Bridge))
	}
	defer release()
	if record, err = s.Egress.ReadEgress(); err != nil || record == nil {
		return err
	}
	if err := s.Egress.MarkEgressPending(record.Bridge); err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return s.applyEgressLocked(bounded, "")
}

func (s Service) applyEgressLocked(ctx context.Context, bridge string) error {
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
