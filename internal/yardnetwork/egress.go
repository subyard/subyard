package yardnetwork

import (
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

// EgressTable is the host nftables table that denies new connections from an
// isolated bridge to the host and to special-use networks. It only drops.
const EgressTable = "subyard_egress"

// ErrEgressNotConverged reports applied host egress rules that differ from the policy.
var ErrEgressNotConverged = errors.New("yard egress rules are not applied; run yard network reconcile")

// egressDenied are the special-use IPv4 ranges a yard never reaches through the host.
var egressDenied = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4"}

// egressDenied6 are the IPv6 unique-local, link-local and multicast ranges.
var egressDenied6 = []string{"fc00::/7", "fe80::/10", "ff00::/8"}

// EgressRecord is the last host egress state a root context applied: the
// digest of the rendered rules and the bridges they cover.
type EgressRecord struct {
	Digest  string   `json:"digest"`
	Bridges []string `json:"bridges"`
}

// EgressHost applies and reads the host egress rules. Apply needs root.
type EgressHost interface {
	ReadEgress() (*EgressRecord, error)
	ApplyEgress(ctx context.Context, script string, record EgressRecord) error
}

func egressActive(policy Policy) bool { return policy.Isolation || policy.AppliedIsolation }

// RenderEgress returns one atomic nft script that replaces the table with
// rules for the bridges, or removes the table when there are none.
func RenderEgress(bridges []string, networks map[string]Network) (string, error) {
	var script strings.Builder
	script.WriteString("add table inet " + EgressTable + "\ndelete table inet " + EgressTable + "\n")
	if len(bridges) == 0 {
		return script.String(), nil
	}
	var chains strings.Builder
	fmt.Fprintf(&script, "table inet %s {\n", EgressTable)
	script.WriteString("\tchain input {\n\t\ttype filter hook input priority filter; policy accept;\n")
	for index, bridge := range bridges {
		network, found := networks[bridge]
		if !domain.SafeName(bridge) || !found || !network.Managed || network.Type != "bridge" {
			return "", fmt.Errorf("yard egress bridge %q is not a managed Incus bridge", bridge)
		}
		gateway4 := gatewayAddress(network.Config["ipv4.address"], true)
		gateway6 := gatewayAddress(network.Config["ipv6.address"], false)
		fmt.Fprintf(&script, "\t\tiifname %q jump yard_input_%d\n", bridge, index)
		fmt.Fprintf(&chains, "\tchain yard_input_%d {\n\t\tct direction reply accept\n", index)
		chains.WriteString("\t\tmeta l4proto { icmp, ipv6-icmp } ct state related accept\n")
		dhcp4, dhcp6 := "255.255.255.255", "ff02::1:2"
		if gateway4 != "" {
			dhcp4 = "{ " + gateway4 + ", 255.255.255.255 }"
		}
		if gateway6 != "" {
			dhcp6 = "{ " + gateway6 + ", ff02::1:2 }"
		}
		fmt.Fprintf(&chains, "\t\tip daddr %s udp dport 67 accept\n", dhcp4)
		fmt.Fprintf(&chains, "\t\tip6 daddr %s udp dport 547 accept\n", dhcp6)
		if gateway4 != "" {
			fmt.Fprintf(&chains, "\t\tip daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", gateway4)
		}
		if gateway6 != "" {
			fmt.Fprintf(&chains, "\t\tip6 daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", gateway6)
		}
		chains.WriteString("\t\ticmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept\n")
		chains.WriteString("\t\tdrop\n\t}\n")
		fmt.Fprintf(&chains, "\tchain yard_forward_%d {\n\t\tct direction reply accept\n", index)
		chains.WriteString("\t\tmeta l4proto { icmp, ipv6-icmp } ct state related accept\n")
		fmt.Fprintf(&chains, "\t\tip daddr { %s } drop\n", strings.Join(egressDenied, ", "))
		fmt.Fprintf(&chains, "\t\tip6 daddr { %s } drop\n\t}\n", strings.Join(egressDenied6, ", "))
	}
	script.WriteString("\t}\n\tchain forward {\n\t\ttype filter hook forward priority filter; policy accept;\n")
	for index, bridge := range bridges {
		fmt.Fprintf(&script, "\t\tiifname %q oifname != %q jump yard_forward_%d\n", bridge, bridge, index)
	}
	script.WriteString("\t}\n" + chains.String() + "}\n")
	return script.String(), nil
}

// gatewayAddress returns the host address of an Incus bridge address setting.
func gatewayAddress(value string, ipv4 bool) string {
	prefix, err := netip.ParsePrefix(value)
	if err != nil || prefix.Addr().Is4() != ipv4 || prefix.Addr().Is4In6() {
		return ""
	}
	return prefix.Addr().String()
}

// EgressDigest identifies a rendered egress script.
func EgressDigest(script string) string {
	sum := sha256.Sum256([]byte(script))
	return hex.EncodeToString(sum[:])
}

// checkEgress compares the applied record with the policy. An active policy
// needs a current record that covers the bridge; an inactive one needs none.
func checkEgress(policy Policy, networks map[string]Network, record *EgressRecord, bridge string) error {
	if !egressActive(policy) {
		if record != nil && len(record.Bridges) != 0 {
			return fmt.Errorf("%w: isolation is off but host egress rules remain", ErrEgressNotConverged)
		}
		return nil
	}
	if record == nil || !slices.Contains(record.Bridges, bridge) {
		return fmt.Errorf("%w: bridge %s has no host egress rules", ErrEgressNotConverged, bridge)
	}
	script, err := RenderEgress(record.Bridges, networks)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrEgressNotConverged, err)
	}
	if EgressDigest(script) != record.Digest {
		return fmt.Errorf("%w: host egress rules differ from the current bridge settings", ErrEgressNotConverged)
	}
	return nil
}

// CheckEgress reports whether the applied host egress rules match the policy
// for each bridge. It reads only; any operator in incus-admin may run it.
func (s Service) CheckEgress(ctx context.Context, bridges []string) error {
	if s.Egress == nil {
		return errors.New("host egress state is unavailable")
	}
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil && !errors.Is(err, ErrPolicyStoreAbsent) {
		return err
	}
	record, err := s.Egress.ReadEgress()
	if err != nil {
		return err
	}
	var networks map[string]Network
	if egressActive(stored.Policy) {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return err
		}
		networks = snapshot.Networks
	}
	var refusals []error
	for _, bridge := range bridges {
		refusals = append(refusals, checkEgress(stored.Policy, networks, record, bridge))
	}
	return domain.CollectRefusals(refusals...)
}

// ApplyEgress replaces the host egress rules from the policy. Only root
// contexts call it: provisioning, the boot reconciler and the network command
// through sudo. Bridges name those the caller manages; while isolation is
// active every bound or previously covered bridge stays covered.
func (s Service) ApplyEgress(ctx context.Context, bridges []string) error {
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	return s.applyEgressLocked(ctx, bridges)
}

func (s Service) applyEgressLocked(ctx context.Context, bridges []string) error {
	if s.Egress == nil {
		return errors.New("host egress rules are unavailable")
	}
	stored, err := s.Host.ReadPolicy(ctx)
	if err != nil && !errors.Is(err, ErrPolicyStoreAbsent) {
		return err
	}
	previous, err := s.Egress.ReadEgress()
	if err != nil {
		return err
	}
	var covered []string
	var networks map[string]Network
	if egressActive(stored.Policy) {
		snapshot, err := s.Host.InspectNetwork(ctx, nil)
		if err != nil {
			return err
		}
		networks = snapshot.Networks
		add := func(bridge string) {
			if !slices.Contains(covered, bridge) {
				covered = append(covered, bridge)
			}
		}
		for _, bridge := range bridges {
			add(bridge)
		}
		for _, binding := range stored.Policy.Bindings {
			add(binding.Yard.Network)
		}
		if previous != nil {
			for _, bridge := range previous.Bridges {
				// A removed bridge has nothing left to protect.
				if _, found := networks[bridge]; found {
					add(bridge)
				}
			}
		}
		slices.Sort(covered)
	} else if previous == nil || len(previous.Bridges) == 0 {
		return nil
	}
	script, err := RenderEgress(covered, networks)
	if err != nil {
		return err
	}
	return s.Egress.ApplyEgress(ctx, script, EgressRecord{Digest: EgressDigest(script), Bridges: covered})
}
