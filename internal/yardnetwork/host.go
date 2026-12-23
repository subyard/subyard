package yardnetwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
)

// Yard is a resolved local instance identity. CLI selectors never reach Incus.
type Yard struct {
	Name     string `json:"name"`
	Project  string `json:"project"`
	Instance string `json:"instance"`
	Network  string `json:"network"`
}

// ContextYard is the network identity of a yard's context.
func ContextYard(y domain.Context) Yard {
	return Yard{Name: y.YardName, Project: y.IncusProject, Instance: y.YardInstanceName, Network: y.IncusBridge}
}

type StoredPolicy struct {
	Policy  Policy
	Content string
	// Pairs and Services are the contents of PairsKey and ServicesKey.
	Pairs    string
	Services string
	ETag     string
}

// SameContent reports whether both observations hold the same stored policy.
func (stored StoredPolicy) SameContent(other StoredPolicy) bool {
	return stored.Content == other.Content && stored.Pairs == other.Pairs && stored.Services == other.Services
}

type Rule struct {
	Action          string `json:"action"`
	State           string `json:"state"`
	Source          string `json:"source,omitempty"`
	Destination     string `json:"destination,omitempty"`
	Protocol        string `json:"protocol,omitempty"`
	DestinationPort string `json:"destinationPort,omitempty"`
}

type ACL struct {
	Name    string
	Exists  bool
	ETag    string
	Config  map[string]string
	Ingress []Rule
	Egress  []Rule
}

type ObservedYard struct {
	Yard
	IngressContracts []resource.ProxyContract
	ProjectFound     bool
	ProjectETag      string
	ProjectConfig    map[string]string
	ProfileFound     bool
	ProfileETag      string
	ProfileDevices   map[string]map[string]string
	ProfileUsedBy    []string
	InstanceFound    bool
	InstanceInfo     ports.InstanceInfo
	IPv4             string
	MAC              string
	ACL              ACL
}

type Network struct {
	Name    string
	Type    string
	Managed bool
	Config  map[string]string
	// ForeignPorts are the bridge's ports that are no Incus instance's host
	// interface, such as an uplink, sorted.
	ForeignPorts []string `json:",omitempty"`
	// PortsUnknown says that Incus did not list or could not read the ports.
	PortsUnknown bool `json:",omitempty"`
}

// ReservationClaim identifies the Incus object claiming a reserved address.
// Instance is preferred when the claim can be resolved exactly; Profile is set
// for an otherwise unowned static profile reservation.
type ReservationClaim struct {
	Project  string
	Instance string
	Profile  string
	MAC      string
}

type Snapshot struct {
	Firewall  string
	Clustered bool
	Yards     []ObservedYard
	Networks  map[string]Network
	// ReservationClaims includes static and DHCP IPv4 addresses across all projects
	// with their owners. Keys are network name, then occupied canonical IPv4 address.
	ReservationClaims map[string]map[string][]ReservationClaim
	// DeclaredPairs maps each yard whose profiles a pair source resolved to
	// the pairs they declare. A yard without an entry keeps its saved
	// profile pairs.
	DeclaredPairs map[string][]Pair `json:",omitempty"`
	// DeclaredServices maps each yard whose profiles a service source
	// resolved to the host and LAN services they declare.
	DeclaredServices map[string][]HostService `json:",omitempty"`
	// Unread names the yards a status left out of Yards because it could not
	// read their registration, stable ID or saved binding. Only StatusOf sets
	// it: a plan that applies anything never leaves a yard out.
	Unread map[string]bool `json:"-"`
	// Instances counts the Incus instances in every project. It stays out of
	// plan fingerprints: instances outside the policy come and go.
	Instances int `json:"-"`
}

// knownYards names the yards of this host, those a status left out included.
func (snapshot Snapshot) knownYards() map[string]bool {
	known := maps.Clone(snapshot.Unread)
	if known == nil {
		known = map[string]bool{}
	}
	for _, y := range snapshot.Yards {
		known[y.Name] = true
	}
	return known
}

type Locker interface {
	Acquire(context.Context) (func(), error)
}

// Network-managed power changes are clean and never forced. Incus waits
// NetworkStopTimeout for a guest to power off: above the slowest measured clean
// stop of a nested VM yard (about 147 seconds) with margin. Callers wait
// NetworkPowerMargin longer, so Incus reports the operation's own result.
const (
	NetworkStopTimeout  = 180 * time.Second
	NetworkStartTimeout = 30 * time.Second
	NetworkPowerMargin  = 15 * time.Second
)

// NetworkPowerTimeouts returns Incus's wait for a power action and the longer
// caller bound around it.
func NetworkPowerTimeouts(action string) (incus, caller time.Duration) {
	incus = NetworkStartTimeout
	if action == "stop" {
		incus = NetworkStopTimeout
	}
	return incus, incus + NetworkPowerMargin
}

// Host performs only exact Incus operations. Policy and ownership decisions stay
// in the service, and every write uses the corresponding observation's ETag.
type Host interface {
	ReadPolicy(context.Context) (StoredPolicy, error)
	WritePolicy(context.Context, StoredPolicy, Policy) (StoredPolicy, error)
	InspectNetwork(context.Context, []Yard) (Snapshot, error)
	WriteNetworkACL(context.Context, ACL) error
	DeleteNetworkACL(context.Context, ACL) error
	WriteProfileNIC(context.Context, ObservedYard, map[string]string) error
	WriteProjectNetworks(context.Context, ObservedYard, string) error
	NetworkPower(context.Context, Yard, string) error
}

func ACLName(yard Yard) string {
	sum := sha256.Sum256([]byte(yard.Project + "/" + yard.Instance))
	return "subyard-yard-" + hex.EncodeToString(sum[:10])
}
