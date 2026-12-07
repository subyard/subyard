package yardnetwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// EgressTable is the host nftables table that denies new connections from the
// isolated bridge to the host and to special-use networks. It only drops.
const EgressTable = "subyard_egress"

// ErrEgressNotConverged reports applied host egress rules that differ from the policy.
var ErrEgressNotConverged = errors.New("yard egress rules are not applied; run yard network reconcile")

// egressDenied are the special-use IPv4 ranges a yard never reaches through the host.
var egressDenied = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4"}

// egressDenied6 are the IPv6 unique-local, link-local, multicast and NAT64 ranges;
// NAT64 would otherwise reach the special-use IPv4 ranges.
var egressDenied6 = []string{"64:ff9b::/96", "64:ff9b:1::/48", "fc00::/7", "fe80::/10", "ff00::/8"}

// EgressRecord is the host egress state a root context last applied: the
// digest of the rendered rules and the bridge they cover, empty after removal.
type EgressRecord struct {
	Digest string `json:"digest"`
	Bridge string `json:"bridge"`
}

// EgressHost applies and reads the host egress rules. Apply needs root.
type EgressHost interface {
	ReadEgress(context.Context) (*EgressRecord, error)
	ApplyEgress(ctx context.Context, script string, record EgressRecord) error
}

func egressActive(policy Policy) bool { return policy.Isolation || policy.AppliedIsolation }

// RenderEgress returns one atomic nft script that replaces the table with the
// rules for bridge, or only removes the table when bridge is empty.
func RenderEgress(bridge string, networks map[string]Network) (string, error) {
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
	if network.Config["bridge.external_interfaces"] != "" {
		return "", fmt.Errorf("yard isolation refuses bridge %s: it bridges external interfaces %s",
			bridge, network.Config["bridge.external_interfaces"])
	}
	var gateways []string
	for _, key := range []string{"ipv4.address", "ipv6.address"} {
		if prefix, err := netip.ParsePrefix(network.Config[key]); err == nil && (key == "ipv4.address") == prefix.Addr().Is4() {
			gateways = append(gateways, prefix.Addr().String())
		}
	}
	dns := []string{}
	for _, gateway := range gateways {
		family := "ip"
		if strings.Contains(gateway, ":") {
			family = "ip6"
		}
		dns = append(dns, fmt.Sprintf("\t\t%s daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", family, gateway))
	}
	var script strings.Builder
	script.WriteString(removal)
	fmt.Fprintf(&script, `table inet %[1]s {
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
		udp dport 67 accept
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
`, EgressTable, bridge, strings.Join(dns, ""), strings.Join(egressDenied, ", "), strings.Join(egressDenied6, ", "))
	return script.String(), nil
}

// EgressDigest identifies a rendered egress script.
func EgressDigest(script string) string {
	sum := sha256.Sum256([]byte(script))
	return hex.EncodeToString(sum[:])
}

// egressBridge is the one bridge active isolation covers: the bound yards'
// bridge, else the bridge the caller manages, else the last applied one.
func egressBridge(policy Policy, requested []string, previous *EgressRecord, networks map[string]Network) (string, error) {
	if !egressActive(policy) {
		return "", nil
	}
	bridges := map[string]bool{}
	for _, binding := range policy.Bindings {
		bridges[binding.Yard.Network] = true
	}
	if len(bridges) == 0 {
		for _, bridge := range requested {
			bridges[bridge] = true
		}
	}
	if len(bridges) == 0 && previous != nil && previous.Bridge != "" {
		if _, found := networks[previous.Bridge]; found {
			bridges[previous.Bridge] = true
		}
	}
	for _, bridge := range requested {
		if !bridges[bridge] {
			return "", fmt.Errorf("yard isolation covers one bridge; %s is not the isolated bridge", bridge)
		}
	}
	if len(bridges) > 1 {
		return "", errors.New("yard isolation requires all yards on the same managed bridge")
	}
	for bridge := range bridges {
		return bridge, nil
	}
	return "", nil
}

// checkEgress compares the applied record with an active policy for bridge.
func checkEgress(networks map[string]Network, record *EgressRecord, bridge string) error {
	if record == nil || record.Bridge != bridge {
		return fmt.Errorf("%w: bridge %s has no host egress rules", ErrEgressNotConverged, bridge)
	}
	script, err := RenderEgress(bridge, networks)
	if err != nil {
		return err
	}
	if EgressDigest(script) != record.Digest {
		return fmt.Errorf("%w: host egress rules differ from the current bridge settings", ErrEgressNotConverged)
	}
	return nil
}

// CheckEgress reports whether the applied host egress rules match the policy
// for each bridge. Drop-only rules left after isolation is disabled are drift
// for reconcile, not a start refusal.
func (s Service) CheckEgress(ctx context.Context, bridges []string) error {
	if s.Egress == nil {
		return errors.New("host egress state is unavailable")
	}
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil && !errors.Is(err, ErrPolicyStoreAbsent) {
		return err
	}
	record, err := s.Egress.ReadEgress(ctx)
	if err != nil {
		return err
	}
	if !egressActive(stored.Policy) {
		if record != nil && record.Bridge != "" {
			return fmt.Errorf("%w: isolation is off but host egress rules remain", ErrEgressNotConverged)
		}
		return nil
	}
	snapshot, err := s.Host.InspectNetwork(ctx, nil)
	if err != nil {
		return err
	}
	var refusals []error
	for _, bridge := range bridges {
		refusals = append(refusals, checkEgress(snapshot.Networks, record, bridge))
	}
	return domain.CollectRefusals(refusals...)
}

// PrepareEgress renders the rules active isolation needs for the bridges, so
// a refusal stops a command before it changes anything.
func PrepareEgress(policy Policy, bridges []string, networks map[string]Network) error {
	bridge, err := egressBridge(policy, bridges, nil, networks)
	if err == nil {
		_, err = RenderEgress(bridge, networks)
	}
	return err
}

// ApplyEgress replaces the host egress rules from the policy. Only root
// contexts call it: provisioning, the boot reconciler and the network command
// through sudo. Bridges name those the caller manages.
func (s Service) ApplyEgress(ctx context.Context, bridges []string) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	if s.Egress == nil {
		return errors.New("host egress rules are unavailable")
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
	previous, err := s.Egress.ReadEgress(ctx)
	if err != nil {
		return err
	}
	if !egressActive(stored.Policy) && (previous == nil || previous.Bridge == "") {
		return nil
	}
	var networks map[string]Network
	if egressActive(stored.Policy) {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return err
		}
		networks = snapshot.Networks
	}
	bridge, err := egressBridge(stored.Policy, bridges, previous, networks)
	if err != nil {
		return err
	}
	script, err := RenderEgress(bridge, networks)
	if err != nil {
		return err
	}
	return s.Egress.ApplyEgress(ctx, script, EgressRecord{Digest: EgressDigest(script), Bridge: bridge})
}
