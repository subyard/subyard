package yardnetwork

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/previewroute"
	"github.com/Subyard/Subyard/internal/resource"
)

var ErrNotConverged = errors.New("yard network policy is not converged; run yard network reconcile")

// ErrVMIPv4Pending reports that a booted VM has not yet shown the guest
// address and DHCP lease its first IPv4 pin reserves; the caller may wait.
var ErrVMIPv4Pending = errors.New("VM guest IPv4 is not observed yet")

type Change struct {
	Link      *Link
	Unlink    *Link
	Pair      *Pair `json:",omitempty"`
	Unpair    *Pair `json:",omitempty"`
	Isolation *bool
}

type Update struct {
	Yard      ObservedYard
	NIC       map[string]string
	Access    string
	ACL       ACL
	RemoveACL bool
}

// Plan is a read-only observation bound to the exact state approved by the caller.
type Plan struct {
	Before      StoredPolicy
	Policy      Policy
	Updates     []Update
	Changed     bool
	Physical    bool
	Fingerprint string
	Change      Change
	Yards       []Yard
	Snapshot    Snapshot `json:"-"`
	// Missing are the saved bindings whose Incus project does not exist. Under
	// isolation the plan leaves them and their addresses reserved.
	Missing []Binding `json:"-"`
}

// MissingProject says that the Incus project of a yard with a saved binding
// does not exist and names the command that removes the binding. A name in the
// ID form is that of a yard whose registration or instance was not found.
func MissingProject(b Binding) error {
	if domain.YardIDShape(b.Yard.Name) {
		return fmt.Errorf("yard %s is missing its Incus project %s; its network address %s stays reserved until the teardown of the yard with this ID or, "+
			"if it is not registered any more, yard network isolation off and then on, which restarts running yards",
			b.Yard.Name, b.Yard.Project, b.IPv4)
	}
	return fmt.Errorf("yard %s is missing its Incus project %s; its network address %s stays reserved until yard -Y %s teardown removes it",
		b.Yard.Name, b.Yard.Project, b.IPv4, b.Yard.Name)
}

// missingYard refuses work on yard y itself while its project is missing.
func (plan Plan) missingYard(y Yard) error {
	for _, b := range plan.Missing {
		if b.Yard == y {
			return MissingProject(b)
		}
	}
	return nil
}

func buildPlan(stored StoredPolicy, snapshot Snapshot, change Change) (Plan, error) {
	content, err := Encode(stored.Policy)
	if err != nil {
		return Plan{}, err
	}
	p, err := Decode(content)
	if err != nil {
		return Plan{}, err
	}
	var captured Snapshot
	capturedBytes, err := json.Marshal(snapshot)
	if err != nil {
		return Plan{}, err
	}
	if err := json.Unmarshal(capturedBytes, &captured); err != nil {
		return Plan{}, err
	}
	for i := range captured.Yards {
		captured.Yards[i].InstanceInfo = captured.Yards[i].InstanceInfo.LifecycleBinding()
	}
	plan := Plan{Before: stored, Change: change, Snapshot: captured}
	known := snapshot.knownYards()
	for _, y := range snapshot.Yards {
		plan.Yards = append(plan.Yards, y.Yard)
	}
	for _, link := range []*Link{change.Link, change.Unlink} {
		if link != nil && (!known[link.A] || !known[link.B]) {
			return Plan{}, errors.New("both endpoints must be registered local yards")
		}
	}
	for _, pair := range []*Pair{change.Pair, change.Unpair} {
		if pair != nil && (!known[pair.From] || !known[pair.To]) {
			return Plan{}, errors.New("both endpoints must be registered local yards")
		}
	}
	if change.Link != nil {
		err = p.Link(change.Link.A, change.Link.B)
	}
	if err == nil && change.Unlink != nil {
		err = p.Unlink(change.Unlink.A, change.Unlink.B)
	}
	if err == nil && change.Pair != nil {
		err = p.AddPair(*change.Pair)
	}
	manualUnpair := false
	if err == nil && change.Unpair != nil {
		manualUnpair = slices.Contains(p.Pairs, Pair{From: change.Unpair.From, To: change.Unpair.To, Protocol: change.Unpair.Protocol, Port: change.Unpair.Port})
		err = p.RemovePair(*change.Unpair)
	}
	for _, name := range slices.Sorted(maps.Keys(snapshot.DeclaredPairs)) {
		// A service may be registered for a yard this host no longer has.
		declared := slices.DeleteFunc(slices.Clone(snapshot.DeclaredPairs[name]), func(pair Pair) bool { return !known[pair.To] })
		if err == nil && known[name] {
			err = p.DeclarePairs(name, declared)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(snapshot.DeclaredServices)) {
		if err == nil && known[name] {
			err = p.DeclareServices(name, snapshot.DeclaredServices[name])
		}
	}
	if err == nil && change.Unpair != nil && !manualUnpair {
		unpair := *change.Unpair
		for _, pair := range p.Pairs {
			if unpair.Profile = pair.Profile; pair.Profile != "" && pair == unpair {
				err = fmt.Errorf("network pair %s is declared by profile %s; deselect the profile in yard %s", pair, pair.Profile, pair.From)
				break
			}
		}
	}
	if err != nil {
		return Plan{}, err
	}
	if change.Isolation != nil {
		p.Isolation = *change.Isolation
	}
	for _, name := range p.Removing {
		p.Links = slices.DeleteFunc(p.Links, func(link Link) bool { return link.A == name || link.B == name })
		p.forgetPairs(name)
		p.Services = slices.DeleteFunc(p.Services, func(service HostService) bool { return service.From == name })
	}
	if p.Isolation || len(p.Bindings) > 0 {
		if snapshot.Clustered || snapshot.Firewall != "nftables" {
			return Plan{}, errors.New("yard isolation requires a standalone Incus host using nftables")
		}
		if err = planBindings(&p, snapshot); err != nil {
			return Plan{}, err
		}
		if p.Isolation {
			for _, y := range snapshot.Yards {
				for _, b := range p.Bindings {
					if b.Yard == y.Yard && !y.ProjectFound && !slices.Contains(p.Removing, y.Name) {
						plan.Missing = append(plan.Missing, b)
					}
				}
			}
			for _, b := range plan.Missing {
				if change.Link != nil && (change.Link.A == b.Yard.Name || change.Link.B == b.Yard.Name) ||
					change.Pair != nil && (change.Pair.From == b.Yard.Name || change.Pair.To == b.Yard.Name) {
					return Plan{}, MissingProject(b)
				}
				// Nothing is left to restart.
				p.PendingStart = slices.DeleteFunc(p.PendingStart, func(name string) bool { return name == b.Yard.Name })
			}
			// ACL peers identify sources by IPv4. Across bridges, overlapping
			// addresses and NAT would make that identity ambiguous.
			bridge := ""
			for _, b := range p.Bindings {
				if slices.Contains(p.Removing, b.Yard.Name) || snapshot.Unread[b.Yard.Name] {
					continue
				}
				if bridge != "" && bridge != b.Yard.Network {
					return Plan{}, errors.New("yard isolation requires all yards on the same managed bridge")
				}
				bridge = b.Yard.Network
				for _, claim := range snapshot.ReservationClaims[b.Yard.Network][b.IPv4] {
					own := claim.Project == b.Yard.Project && (claim.Instance == b.Yard.Instance ||
						(claim.Instance == "" && claim.Profile == "default") ||
						(claim.Instance == "" && claim.Profile == "" && claim.MAC == b.MAC))
					if !own || (claim.MAC != "" && claim.MAC != b.MAC) {
						// Rules of other yards may still admit a missing yard's address.
						return Plan{}, domain.CollectRefusals(
							fmt.Errorf("yard %s fixed IPv4 is reserved by another network identity", b.Yard.Name), plan.missingYard(b.Yard))
					}
				}
			}
		}
		bindings := map[string]Binding{}
		for _, b := range p.Bindings {
			bindings[b.Yard.Name] = b
		}
		for _, y := range snapshot.Yards {
			b, exists := bindings[y.Name]
			if !exists {
				continue
			}
			if plan.missingYard(y.Yard) != nil {
				continue
			}
			removing := slices.Contains(p.Removing, y.Name)
			if err = validateACLOwner(y); err != nil {
				return Plan{}, err
			}
			if removing && y.InstanceFound {
				return Plan{}, fmt.Errorf("yard %s teardown is incomplete", y.Name)
			}
			// Disabling isolation removes the ACL of a missing yard with the rest.
			if y.ProjectFound && !y.ProfileFound && !removing {
				return Plan{}, fmt.Errorf("yard %s is missing its project/profile; restore it or complete teardown", y.Name)
			}
			if y.ProfileFound {
				err = validateYard(y, b)
			} else {
				err = nil
			}
			if err != nil {
				return Plan{}, err
			}
			u := Update{Yard: y, NIC: maps.Clone(b.OriginalNIC), Access: b.OriginalAccess, ACL: y.ACL, RemoveACL: !p.Isolation || removing}
			// A yard keeps the fixed IPv4 isolation gave it, so addresses
			// published for it, such as the test-VM broker route, stay valid.
			if !p.Isolation && !removing && u.NIC["ipv4.address"] == "" {
				u.NIC["ipv4.address"] = b.IPv4
			}
			if p.Isolation && !removing {
				u.NIC["name"] = "eth0"
				u.NIC["hwaddr"] = b.MAC
				u.NIC["ipv4.address"] = b.IPv4
				u.NIC["security.mac_filtering"] = "true"
				u.NIC["security.ipv4_filtering"] = "true"
				u.NIC["security.acls"] = ACLName(y.Yard)
				u.NIC["security.acls.default.ingress.action"] = "drop"
				u.NIC["security.acls.default.egress.action"] = "allow"
				u.Access = y.Network
				u.ACL = ACL{Name: ACLName(y.Yard), Exists: y.ACL.Exists, ETag: y.ACL.ETag, Config: map[string]string{"user.subyard.managed": "true", aclYardLabel: y.Name}, Egress: []Rule{{Action: "allow", State: "enabled"}}}
				for _, peer := range p.Peers(y.Name) {
					if other, ok := bindings[peer]; ok {
						u.ACL.Ingress = append(u.ACL.Ingress, Rule{Action: "allow", State: "enabled", Source: other.IPv4 + "/32"})
					}
				}
				u.ACL.Ingress = append(u.ACL.Ingress, pairIngressRules(p, y.Name, bindings)...)
				u.ACL.Ingress = append(u.ACL.Ingress, ownedPublicIngressRules(y, b)...)
				prefix, _ := netip.ParsePrefix(snapshot.Networks[y.Network].Config["ipv4.address"])
				u.ACL.Ingress = append(u.ACL.Ingress, Rule{Action: "allow", State: "enabled", Source: prefix.Addr().String() + "/32", Protocol: "tcp", DestinationPort: "22"})
			}
			nicChange := y.ProfileFound && !maps.Equal(y.ProfileDevices["eth0"], u.NIC)
			if nicChange || (y.ProjectFound && y.ProjectConfig["restricted.networks.access"] != u.Access) || (!u.RemoveACL && !sameACL(y.ACL, u.ACL)) || (u.RemoveACL && y.ACL.Exists) {
				plan.Physical = true
				plan.Updates = append(plan.Updates, u)
			}
		}
	}
	plan.Policy = p
	encoded, err := Encode(p)
	if err != nil {
		return Plan{}, err
	}
	plan.Changed = plan.Physical || string(content) != string(encoded) || p.AppliedRevision != p.Revision || p.AppliedIsolation != p.Isolation || len(p.PendingStart) > 0 || len(p.Removing) > 0 ||
		// An explicit choice on a host without a saved policy is recorded:
		// yard init then finds a saved policy and keeps it.
		change.Isolation != nil && stored.Content == ""
	if plan.Changed {
		plan.Policy.Revision++
		if plan.Policy.Revision == 0 {
			return Plan{}, errors.New("network policy revision exhausted")
		}
	}
	// Runtime status, ETags, profile devices and address claims all participate.
	fingerprint, err := json.Marshal(struct {
		Stored   StoredPolicy
		Snapshot Snapshot
		Change   Change
	}{stored, captured, change})
	if err != nil {
		return Plan{}, err
	}
	sum := sha256.Sum256(fingerprint)
	plan.Fingerprint = hex.EncodeToString(sum[:])
	return plan, nil
}

// pairIngressRules admits each pair to yard to from a bound source, once per
// source and port.
func pairIngressRules(p Policy, to string, bindings map[string]Binding) []Rule {
	var rules []Rule
	for _, pair := range p.Pairs {
		source, bound := bindings[pair.From]
		rule := Rule{Action: "allow", State: "enabled", Source: source.IPv4 + "/32", Protocol: pair.Protocol, DestinationPort: strconv.Itoa(pair.Port)}
		if pair.To == to && bound && !slices.Contains(rules, rule) {
			rules = append(rules, rule)
		}
	}
	return rules
}

// Only core preview routes or selected, registry-validated contracts with owned Incus routes
// may extend a yard's default-deny isolation ACL.
func ownedPublicIngressRules(y ObservedYard, binding Binding) []Rule {
	var rules []Rule
	for _, approved := range approvedPublicIngress(y, binding) {
		rule := Rule{Action: "allow", State: "enabled", Protocol: approved.Transport(), DestinationPort: strconv.Itoa(approved.GuestPort)}
		if !slices.Contains(rules, rule) {
			rules = append(rules, rule)
		}
	}
	// Keep existing owned allowances in their observed order. Removing the first
	// of several routes sharing an allowance must not reorder a peer's ACL rule.
	ordered := make([]Rule, 0, len(rules))
	for _, current := range y.ACL.Ingress {
		if index := slices.Index(rules, current); index >= 0 {
			ordered = append(ordered, current)
			rules = slices.Delete(rules, index, index+1)
		}
	}
	return append(ordered, rules...)
}

func approvedPublicIngress(y ObservedYard, binding Binding) []ApprovedIngress {
	if !y.InstanceFound || y.InstanceInfo.Type != domain.YardVM {
		return nil
	}
	var approved []ApprovedIngress
	if ownedPreviewIngress(y, binding) {
		approved = append(approved, ApprovedIngress{Device: previewroute.DeviceName,
			Listen: y.InstanceInfo.Devices[previewroute.DeviceName]["listen"], Protocol: "tcp", GuestPort: 8765})
	}
	if y.Name == "" || y.Name == "default" {
		return approved
	}
	for _, contract := range y.IngressContracts {
		device := y.InstanceInfo.LocalDevices[contract.Device]
		listenProtocol, listenText, _ := strings.Cut(device["listen"], ":")
		listen, listenErr := netip.ParseAddrPort(listenText)
		protocol, guestPort, valid := contract.GuestEndpoint(int(listen.Port()))
		if !valid || listenErr != nil || listenProtocol != protocol || !contract.OwnershipMetadata ||
			contract.Profile == "" || contract.Resource == "" || contract.Device == "" ||
			!ownedPublicIngress(y, binding, contract, protocol, guestPort) {
			continue
		}
		transport := protocol
		if transport == "udp" {
			transport = ""
		} // Preserve persisted legacy UDP representation.
		approved = append(approved, ApprovedIngress{Device: contract.Device, Listen: device["listen"], Protocol: transport, GuestPort: guestPort})
	}
	sort.Slice(approved, func(i, j int) bool { return approved[i].Device < approved[j].Device })
	return approved
}

func ownedPreviewIngress(y ObservedYard, binding Binding) bool {
	device := y.InstanceInfo.Devices[previewroute.DeviceName]
	host, port, ready := previewroute.Owned(y.InstanceInfo.LocalConfig[previewroute.Key], device)
	return y.InstanceFound && y.InstanceInfo.Type == domain.YardVM && ready &&
		y.InstanceInfo.Devices["eth0"]["ipv4.address"] == binding.IPv4 &&
		maps.Equal(device, y.InstanceInfo.LocalDevices[previewroute.DeviceName]) &&
		maps.Equal(device, previewroute.Device(host, port, binding.IPv4))
}

func ownedPublicIngress(y ObservedYard, binding Binding, contract resource.ProxyContract, protocol string, guestPort int) bool {
	device := y.InstanceInfo.LocalDevices[contract.Device]
	if len(device) != 5 || device["type"] != "proxy" || device["nat"] != "true" || device["bind"] != "host" ||
		device["connect"] != protocol+":"+binding.IPv4+":"+strconv.Itoa(guestPort) ||
		!maps.Equal(device, y.InstanceInfo.Devices[contract.Device]) {
		return false
	}
	for key := range device {
		switch key {
		case "type", "listen", "connect", "nat", "bind":
		default:
			return false
		}
	}
	listen, ok := strings.CutPrefix(device["listen"], protocol+":")
	endpoint, err := netip.ParseAddrPort(listen)
	return ok && err == nil && resource.ExplicitOwnerIPv4(endpoint.Addr()) && endpoint.Port() != 0 &&
		device["listen"] == protocol+":"+endpoint.String() &&
		y.InstanceInfo.LocalConfig[contract.OwnershipKey()] == contract.OwnershipValue(device)
}

// sameACL ignores the order of the ingress rules: all of them allow, and the
// boot reconciler, which knows a yard without an instance only by its ID,
// orders peers differently from the commands.
func sameACL(a, b ACL) bool {
	return a.Exists && maps.Equal(a.Config, b.Config) && maps.Equal(countRules(a.Ingress), countRules(b.Ingress)) && reflect.DeepEqual(a.Egress, b.Egress)
}

func countRules(rules []Rule) map[Rule]int {
	counts := map[Rule]int{}
	for _, rule := range rules {
		counts[rule]++
	}
	return counts
}

func planBindings(p *Policy, s Snapshot) error {
	bindings := map[string]Binding{}
	reserved := map[string]map[string]bool{}
	for network, claims := range s.ReservationClaims {
		reserved[network] = map[string]bool{}
		for ip := range claims {
			reserved[network][ip] = true
		}
	}
	for _, b := range p.Bindings {
		bindings[b.Yard.Name] = b
		if reserved[b.Yard.Network] == nil {
			reserved[b.Yard.Network] = map[string]bool{}
		}
		reserved[b.Yard.Network][b.IPv4] = true
	}
	for _, y := range s.Yards {
		removing := slices.Contains(p.Removing, y.Name)
		if p.Isolation && !removing && y.ProjectConfig["features.networks"] == "true" {
			return fmt.Errorf("yard %s must use the default project's managed bridge namespace", y.Name)
		}
		if b, ok := bindings[y.Name]; ok {
			if b.Yard != y.Yard {
				return fmt.Errorf("yard %s identity changed; reconcile its registration before changing isolation", y.Name)
			}
			// Teardown retires the approved binding as a whole. Preserve it
			// until removal completes, even after its live ingress is gone, and
			// while the yard's project is missing.
			if removing || !y.ProjectFound {
				continue
			}
			if p.Isolation {
				prefix, err := bridgePrefix(s.Networks[y.Network])
				if err != nil {
					return fmt.Errorf("yard %s: %w", y.Name, err)
				}
				ip, _ := netip.ParseAddr(b.IPv4)
				if !prefix.Contains(ip) || ip == prefix.Addr() || ip == prefix.Masked().Addr() || !prefix.Contains(ip.Next()) {
					return fmt.Errorf("yard %s fixed IPv4 no longer belongs to its bridge", y.Name)
				}
			}
			for index := range p.Bindings {
				if p.Bindings[index].Yard == y.Yard {
					p.Bindings[index].ApprovedIngress = approvedPublicIngress(y, b)
					break
				}
			}
			continue
		}
		if !p.Isolation || !y.ProjectFound {
			continue
		}
		prefix, err := bridgePrefix(s.Networks[y.Network])
		if err != nil {
			return fmt.Errorf("yard %s needs a managed IPv4 bridge with DHCP and usable addresses", y.Name)
		}
		if !y.ProfileFound {
			return fmt.Errorf("yard %s default profile is missing", y.Name)
		}
		nic := y.ProfileDevices["eth0"]
		if nic["security.acls"] != "" {
			return fmt.Errorf("yard %s has foreign NIC ACLs", y.Name)
		}
		if reserved[y.Network] == nil {
			reserved[y.Network] = map[string]bool{}
		}
		ip := nic["ipv4.address"]
		if ip == "" {
			ip = y.IPv4
		}
		if ip == "" {
			// Bound search even on a very large bridge. Existing reservations win.
			candidate := prefix.Masked().Addr().Next()
			for i := 0; i < 65536 && prefix.Contains(candidate); i++ {
				if candidate != prefix.Addr() && !reserved[y.Network][candidate.String()] && prefix.Contains(candidate.Next()) {
					ip = candidate.String()
					break
				}
				candidate = candidate.Next()
			}
		}
		address, err := netip.ParseAddr(ip)
		if err != nil || !address.Is4() || !prefix.Contains(address) || address == prefix.Addr() || address == prefix.Masked().Addr() || !prefix.Contains(address.Next()) {
			return fmt.Errorf("yard %s has no usable fixed IPv4 address", y.Name)
		}
		mac := nic["hwaddr"]
		if mac == "" {
			mac = y.MAC
		}
		if mac == "" {
			sum := sha256.Sum256([]byte(y.Project + "/" + y.Instance))
			mac = fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4])
		}
		parsed, err := net.ParseMAC(mac)
		if err != nil || len(parsed) != 6 || parsed[0]&1 != 0 {
			return fmt.Errorf("yard %s has an invalid NIC MAC address", y.Name)
		}
		b := Binding{Yard: y.Yard, IPv4: ip, MAC: strings.ToLower(mac), OriginalNIC: maps.Clone(nic), OriginalAccess: y.ProjectConfig["restricted.networks.access"]}
		b.ApprovedIngress = approvedPublicIngress(y, b)
		if err = validateYard(y, b); err != nil {
			return err
		}
		for _, other := range p.Bindings {
			if other.Yard.Network == y.Network && (other.IPv4 == b.IPv4 || other.MAC == b.MAC) {
				return fmt.Errorf("yard %s network identity collides with %s", y.Name, other.Yard.Name)
			}
		}
		p.Bindings = append(p.Bindings, b)
		reserved[y.Network][ip] = true
	}
	sort.Slice(p.Bindings, func(i, j int) bool { return p.Bindings[i].Yard.Name < p.Bindings[j].Yard.Name })
	return nil
}

func validateYard(y ObservedYard, b Binding) error {
	if y.ProjectConfig["restricted"] != "true" {
		return fmt.Errorf("yard %s must use a restricted project", y.Name)
	}
	nic := y.ProfileDevices["eth0"]
	if nic["type"] != "nic" || nic["network"] != y.Network || (nic["name"] != "" && nic["name"] != "eth0") {
		return fmt.Errorf("yard %s has an unsupported primary NIC", y.Name)
	}
	for name, device := range y.ProfileDevices {
		if device["type"] == "nic" && name != "eth0" {
			return fmt.Errorf("yard %s has an extra profile NIC", y.Name)
		}
	}
	for name, device := range y.InstanceInfo.LocalDevices {
		if name == "eth0" || device["type"] == "nic" {
			return fmt.Errorf("yard %s has a local NIC override", y.Name)
		}
	}
	for name, device := range y.InstanceInfo.Devices {
		if device["type"] == "nic" && name != "eth0" {
			return fmt.Errorf("yard %s has an extra expanded NIC", y.Name)
		}
	}
	if err := validateACLOwner(y); err != nil {
		return err
	}
	if acl := nic["security.acls"]; acl != "" && acl != ACLName(y.Yard) {
		return fmt.Errorf("yard %s has foreign NIC ACLs", y.Name)
	}
	for _, user := range y.ProfileUsedBy {
		if !strings.Contains(user, "/instances/"+y.Instance+"?") && !strings.HasSuffix(user, "/instances/"+y.Instance) {
			return fmt.Errorf("yard %s profile is shared with another instance", y.Name)
		}
	}
	// Preserve unrelated fields but refuse edits to the fields this policy owns.
	owned := []string{"name", "hwaddr", "ipv4.address", "security.mac_filtering", "security.ipv4_filtering", "security.acls", "security.acls.default.ingress.action", "security.acls.default.egress.action"}
	for key, value := range nic {
		if !slices.Contains(owned, key) && b.OriginalNIC[key] != value {
			return fmt.Errorf("yard %s profile changed outside its recorded policy; restore it before reconciling", y.Name)
		}
	}
	for key, value := range b.OriginalNIC {
		if !slices.Contains(owned, key) && nic[key] != value {
			return fmt.Errorf("yard %s profile changed outside its recorded policy; restore it before reconciling", y.Name)
		}
	}
	return nil
}

func bridgePrefix(n Network) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(n.Config["ipv4.address"])
	if !n.Managed || n.Type != "bridge" || err != nil || !prefix.Addr().Is4() || prefix.Bits() > 29 || n.Config["ipv4.dhcp"] == "false" {
		return netip.Prefix{}, errors.New("isolation needs a managed IPv4 bridge with DHCP and usable addresses")
	}
	return prefix, nil
}

// aclYardLabel names the yard that owns a network ACL.
const aclYardLabel = "user.subyard.yard"

// validateACLOwner requires a managed ACL labelled with the yard. Without the
// yard's project, its ID may map to no name, so the label may differ from the
// policy's name for the yard; the ACL name is a hash of that exact project and
// instance.
func validateACLOwner(y ObservedYard) error {
	if y.ACL.Exists && (y.ACL.Config["user.subyard.managed"] != "true" || y.ProjectFound && y.ACL.Config[aclYardLabel] != y.Name) {
		return fmt.Errorf("yard %s ACL name is owned by another policy", y.Name)
	}
	return nil
}
