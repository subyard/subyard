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
	"github.com/Subyard/Subyard/internal/ports"
)

// EgressTable is the host nftables table that denies new connections from the
// isolated bridge to the host and to special-use networks. It only drops.
const EgressTable = "subyard_egress"

// ErrEgressNotConverged reports applied host egress rules that differ from the policy.
var ErrEgressNotConverged = errors.New("yard egress rules are not applied; run yard network reconcile")

// ErrEgressHostNetworksChanged reports applied rules that match the policy but
// not the host's current connected prefixes. It is drift for status and
// reconcile, never a start refusal.
var ErrEgressHostNetworksChanged = errors.New("host networks changed; run yard network reconcile")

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
// special-use ranges, forward denies the host's connected prefixes.
func RenderEgress(bridge string, networks map[string]Network, connected []netip.Prefix) (string, error) {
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
	if uplink := network.Config["bridge.external_interfaces"]; uplink != "" {
		return "", fmt.Errorf("yard isolation refuses bridge %s: it bridges external interfaces %s", bridge, uplink)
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
		ip daddr { %[4]s } drop
		ip6 daddr { %[5]s } drop
	}
}
`, EgressTable, bridge, accept, denied, denied6), nil
}

// EgressDigest identifies a rendered egress script.
func EgressDigest(script string) string {
	sum := sha256.Sum256([]byte(script))
	return hex.EncodeToString(sum[:])
}

// egressBridge is the one bridge active isolation covers: the bound yards'
// bridge, else the bridge the caller names.
func egressBridge(policy Policy, requested string) (string, error) {
	if !egressActive(policy) {
		return "", nil
	}
	bound := ""
	for _, binding := range policy.Bindings {
		if bound != "" && bound != binding.Yard.Network {
			return "", errors.New("yard isolation requires all yards on the same managed bridge")
		}
		bound = binding.Yard.Network
	}
	if bound != "" && requested != "" && requested != bound {
		return "", fmt.Errorf("yard isolation covers bridge %s, not %s", bound, requested)
	}
	if bound == "" {
		return requested, nil
	}
	return bound, nil
}

// checkEgress compares the applied record with an active policy for bridge.
// A start compares only the rules without host prefixes (withHost false);
// status and reconcile also report changed host networks.
func checkEgress(egress EgressHost, networks map[string]Network, bridge string, withHost bool) error {
	if egress == nil {
		return fmt.Errorf("%w: host egress state is unavailable", ErrEgressNotConverged)
	}
	record, err := egress.ReadEgress()
	if err != nil {
		return err
	}
	if record == nil || record.Bridge != bridge {
		return fmt.Errorf("%w: bridge %s has no host egress rules", ErrEgressNotConverged, bridge)
	}
	base, err := RenderEgress(bridge, networks, nil)
	if err != nil {
		return err
	}
	if EgressDigest(base) != record.BaseDigest {
		return fmt.Errorf("%w: host egress rules differ from the current bridge settings", ErrEgressNotConverged)
	}
	if !withHost {
		return nil
	}
	connected, err := egress.ConnectedPrefixes(bridge)
	if err != nil {
		return err
	}
	script, err := RenderEgress(bridge, networks, connected)
	if err == nil && EgressDigest(script) != record.Digest {
		err = ErrEgressHostNetworksChanged
	}
	return err
}

// CheckEgress reports whether the applied host egress rules match the policy
// for bridge, or for the bound bridge when bridge is empty. Drop-only rules
// left after isolation is disabled are drift for reconcile, not a start refusal.
func (s Service) CheckEgress(ctx context.Context, bridge string) error {
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil && !errors.Is(err, ErrPolicyStoreAbsent) {
		return err
	}
	if !egressActive(stored.Policy) {
		record, err := s.Egress.ReadEgress()
		if err == nil && record != nil && record.Bridge != "" {
			err = fmt.Errorf("%w: isolation is off but host egress rules remain", ErrEgressNotConverged)
		}
		return err
	}
	if bridge, err = egressBridge(stored.Policy, bridge); err != nil || bridge == "" {
		return err
	}
	snapshot, err := s.Host.InspectNetwork(ctx, nil)
	if err != nil {
		return err
	}
	return checkEgress(s.Egress, snapshot.Networks, bridge, true)
}

// PrepareEgress renders the rules active isolation needs, so a refusal stops
// a command before it changes anything. The host prefixes cannot refuse.
func PrepareEgress(policy Policy, networks map[string]Network) error {
	bridge, err := egressBridge(policy, "")
	if err == nil {
		_, err = RenderEgress(bridge, networks, nil)
	}
	return err
}

// egressAvailability reports whether the host can apply egress rules.
type egressAvailability interface{ Available() error }

// isolationRefusal collects why this host cannot isolate the yards on bridge;
// yardBridges are the bridges of its other yards.
func isolationRefusal(snapshot Snapshot, bridge string, yardBridges []string, egress EgressHost) error {
	var refusals []error
	bridges := []string{}
	for _, name := range append([]string{bridge}, yardBridges...) {
		if name != "" && !slices.Contains(bridges, name) {
			bridges = append(bridges, name)
		}
	}
	if len(bridges) > 1 {
		slices.Sort(bridges)
		refusals = append(refusals, fmt.Errorf("yards use bridges %s, but isolation needs all yards on one managed bridge", strings.Join(bridges, ", ")))
	}
	if snapshot.Clustered {
		refusals = append(refusals, errors.New("Incus is clustered"))
	}
	if snapshot.Firewall != "nftables" {
		refusals = append(refusals, fmt.Errorf("the Incus firewall driver is %q, not nftables", snapshot.Firewall))
	}
	if _, err := RenderEgress(bridge, snapshot.Networks, nil); err != nil {
		refusals = append(refusals, err)
	}
	if available, ok := egress.(egressAvailability); ok {
		refusals = append(refusals, available.Available())
	}
	return domain.CollectRefusals(refusals...)
}

// ErrIsolationUnsupported reports a host that never chose isolation and
// cannot isolate yards, which is on by default.
var ErrIsolationUnsupported = errors.New("yard isolation is on by default, but this host cannot isolate yards")

// DefaultIsolationRefusal reports whether isolation is on only by default
// and, if so, why this host cannot isolate the yards on bridge.
func (s Service) DefaultIsolationRefusal(ctx context.Context, bridge string) (byDefault bool, refusal, err error) {
	stored, err := s.Host.ReadPolicy(ctx)
	if errors.Is(err, ErrPolicyStoreAbsent) || err == nil && !stored.Default {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	snapshot, err := s.Host.InspectNetwork(ctx, nil)
	if err != nil {
		return true, nil, err
	}
	yardBridges, err := s.yardBridges(ctx)
	if err != nil {
		return true, nil, err
	}
	return true, isolationRefusal(snapshot, bridge, yardBridges, s.Egress), nil
}

// yardBridges names the bridges of the host's yards: the registered ones and
// the managed instances YardBridges reads.
func (s Service) yardBridges(ctx context.Context) ([]string, error) {
	var bridges []string
	for _, y := range s.Registered {
		bridges = append(bridges, y.Network)
	}
	if s.YardBridges != nil {
		read, err := s.YardBridges(ctx)
		if err != nil {
			return nil, err
		}
		bridges = append(bridges, read...)
	}
	return bridges, nil
}

// ManagedBridges names the bridges of managed yard instances.
func ManagedBridges(instances []ports.InstanceInfo) []string {
	var bridges []string
	for _, instance := range instances {
		bridge := instance.Config["user.subyard.bridge"]
		if instance.Config["user.subyard.managed"] == "true" && bridge != "" && !slices.Contains(bridges, bridge) {
			bridges = append(bridges, bridge)
		}
	}
	return bridges
}

// DefaultIsolation reports whether isolation is on only by default for the
// yards on bridge and refuses a host that cannot isolate them. Yard init
// refuses on such a host until the operator opts out.
func (s Service) DefaultIsolation(ctx context.Context, bridge string) (bool, error) {
	byDefault, refusal, err := s.DefaultIsolationRefusal(ctx, bridge)
	if err == nil && refusal != nil {
		err = fmt.Errorf("%w: %w; fix it or opt out with yard network isolation off", ErrIsolationUnsupported, refusal)
	}
	return byDefault, err
}

// OptOutUnsupported records the opt-out on a host that never chose isolation
// and cannot isolate the yards on bridge, so an update keeps its yards
// starting. It returns the notice for the operator, empty when nothing changed.
func (s Service) OptOutUnsupported(ctx context.Context, bridge string) (string, error) {
	if s.Lock == nil {
		return "", errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	stored, err := s.Host.ReadPolicy(ctx)
	if errors.Is(err, ErrPolicyStoreAbsent) || err == nil && !stored.Default {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	snapshot, err := s.Host.InspectNetwork(ctx, nil)
	if err != nil {
		return "", err
	}
	yardBridges, err := s.yardBridges(ctx)
	if err != nil {
		return "", err
	}
	refusal := isolationRefusal(snapshot, bridge, yardBridges, s.Egress)
	if refusal == nil {
		return "", nil
	}
	policy := stored.Policy
	policy.Isolation, policy.ByDefault = false, false
	if _, err := s.Host.WritePolicy(ctx, stored, policy); err != nil {
		return "", err
	}
	return IsolationStaysOff(refusal), nil
}

// OptOutNotice tells why a host with a recorded opt-out cannot isolate the
// yards on bridge; it is empty when the host can or isolation is not opted out.
func (s Service) OptOutNotice(ctx context.Context, bridge string) (string, error) {
	stored, err := s.Host.ReadPolicy(ctx)
	if errors.Is(err, ErrPolicyStoreAbsent) || err == nil && (stored.Choice != IsolationOff || stored.Policy.Isolation) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	snapshot, err := s.Host.InspectNetwork(ctx, nil)
	if err != nil {
		return "", err
	}
	yardBridges, err := s.yardBridges(ctx)
	if err != nil {
		return "", err
	}
	if refusal := isolationRefusal(snapshot, bridge, yardBridges, s.Egress); refusal != nil {
		return IsolationStaysOff(refusal), nil
	}
	return "", nil
}

// ApplyBootEgress applies the host egress rules at boot for the managed yards
// on bridges. Isolation on by default binds no yard before its first start, so
// the yards' one bridge names the rules. A host that never chose isolation and
// no longer meets its prerequisites records the opt-out, as an update does,
// and notifies the reason, so its yards keep starting; a host that enabled
// isolation fails closed.
func (s Service) ApplyBootEgress(ctx context.Context, bridges []string, notify func(string)) error {
	bridge := ""
	if len(bridges) == 1 {
		bridge = bridges[0]
	}
	boot := s
	boot.YardBridges = func(context.Context) ([]string, error) { return bridges, nil }
	notice, err := boot.OptOutUnsupported(ctx, bridge)
	if err != nil {
		return err
	}
	if notice != "" && notify != nil {
		notify(notice)
	}
	if err := boot.releaseStopped(ctx); err != nil {
		return err
	}
	return boot.ApplyEgress(ctx, bridge)
}

// releaseStopped restores the network settings of stopped isolated yards on a
// host whose isolation is off but still applied, as after a boot records the
// opt-out, so they start without isolation. With a running yard to restore,
// it leaves the change to yard network reconcile.
func (s Service) releaseStopped(ctx context.Context) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	stored, err := s.Host.ReadPolicy(ctx)
	if errors.Is(err, ErrPolicyStoreAbsent) || err == nil && (stored.Policy.Isolation || !stored.Policy.AppliedIsolation) {
		return nil
	}
	if err != nil {
		return err
	}
	s.PairSource = nil
	plan, err := s.Prepare(ctx, nil, Change{})
	if err != nil || !plan.Changed {
		return err
	}
	for _, update := range plan.Updates {
		if update.Yard.InstanceFound && !strings.EqualFold(update.Yard.InstanceInfo.Status, "stopped") {
			return nil
		}
	}
	return s.applyLocked(ctx, plan)
}

// IsolationStaysOff is the notice of a recorded opt-out on a host that cannot
// isolate yards.
func IsolationStaysOff(refusal error) string {
	return fmt.Sprintf("isolation stays off: %v; fix it and run yard network isolation on", refusal)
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
	previous, err := s.Egress.ReadEgress()
	if err != nil {
		return err
	}
	// Removal follows the record alone; removing an absent table is harmless.
	if !egressActive(stored.Policy) && (previous == nil || previous.Bridge == "") {
		return nil
	}
	if bridge, err = egressBridge(stored.Policy, bridge); err != nil {
		return err
	}
	// Without a bound or requested bridge, as at a boot without managed
	// yards, the rules keep covering the bridge they were last applied to,
	// so plain instances on it stay denied the host and LAN.
	if bridge == "" && egressActive(stored.Policy) && previous != nil {
		bridge = previous.Bridge
	}
	if stored.Default && bridge != "" {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return err
		}
		yardBridges, err := s.yardBridges(ctx)
		if err != nil {
			return err
		}
		if refusal := isolationRefusal(snapshot, bridge, yardBridges, s.Egress); refusal != nil {
			return fmt.Errorf("%w: %w; fix it or opt out with yard network isolation off", ErrIsolationUnsupported, refusal)
		}
	}
	var networks map[string]Network
	var connected []netip.Prefix
	if bridge != "" {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return err
		}
		if connected, err = s.Egress.ConnectedPrefixes(bridge); err != nil {
			return err
		}
		networks = snapshot.Networks
	}
	script, err := RenderEgress(bridge, networks, connected)
	if err != nil {
		return err
	}
	base, err := RenderEgress(bridge, networks, nil)
	if err != nil {
		return err
	}
	return s.Egress.ApplyEgress(ctx, script, EgressRecord{Digest: EgressDigest(script), BaseDigest: EgressDigest(base), Bridge: bridge})
}
