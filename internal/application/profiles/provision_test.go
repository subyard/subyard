package profiles

import (
	"net/netip"
	"testing"

	"github.com/Subyard/Subyard/internal/resource"
)

func TestProvisionApprovalRetainsFirstObservedProfileDecisions(t *testing.T) {
	execution := &Provision{Profiles: []string{"sample-a", "sample-b"}, ChangedProfiles: []string{"sample-b"}}
	execution.CaptureApproved(false)
	execution.ChangedProfiles = []string{"sample-a"}
	execution.RequiresPowerCycle = true
	execution.CaptureApproved(true)
	if len(execution.approvedProfiles) != 2 || !execution.approvedProfiles[0].Converged || execution.approvedProfiles[1].Converged || execution.approvedProfiles[0].Conditional || execution.approvedPowerCycle {
		t.Fatalf("live observation broadened approval: profiles=%+v power=%t", execution.approvedProfiles, execution.approvedPowerCycle)
	}
}

func TestProvisionPendingPrerequisiteCapturesConditionalProfiles(t *testing.T) {
	execution := &Provision{Profiles: []string{"sample-a"}}
	execution.CaptureApproved(true)
	if !execution.approvedProfiles[0].Conditional || execution.approvedProfiles[0].Converged || !execution.approvedPowerCycle {
		t.Fatalf("conditional approval=%+v power=%t", execution.approvedProfiles, execution.approvedPowerCycle)
	}
}

func TestProvisionEndpointSelection(t *testing.T) {
	public := resource.OwnerIPv4{Interface: "eth0", Address: netip.MustParseAddr("8.8.8.8")}
	other := resource.OwnerIPv4{Interface: "eth1", Address: netip.MustParseAddr("1.1.1.1")}
	private := resource.OwnerIPv4{Interface: "eth2", Address: netip.MustParseAddr("10.0.0.2")}
	for _, test := range []struct {
		name           string
		addresses      []resource.OwnerIPv4
		address, iface string
		want           resource.OwnerIPv4
		ok             bool
	}{
		{"unique public", []resource.OwnerIPv4{private, public}, "", "", public, true},
		{"duplicate observation", []resource.OwnerIPv4{public, public}, "", "", public, true},
		{"ambiguous", []resource.OwnerIPv4{public, other}, "", "", resource.OwnerIPv4{}, false},
		{"NAT", []resource.OwnerIPv4{private}, "", "", resource.OwnerIPv4{}, false},
		{"explicit interface", []resource.OwnerIPv4{public, other}, "", "eth1", other, true},
		{"explicit private test address", []resource.OwnerIPv4{private, public}, "10.0.0.2", "", private, true},
		{"address absent", []resource.OwnerIPv4{private}, "8.8.8.8", "", resource.OwnerIPv4{}, false},
		{"same address on two interfaces", []resource.OwnerIPv4{public, {Interface: "eth1", Address: public.Address}}, "", "", resource.OwnerIPv4{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := selectProvisionEndpoint(test.addresses, test.address, test.iface)
			if ok != test.ok || got != test.want {
				t.Fatalf("got=%+v ok=%v", got, ok)
			}
		})
	}
	for _, address := range []string{"127.0.0.1", "169.254.1.2", "100.64.0.1", "192.168.1.1", "192.0.2.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "240.0.0.1", "0.1.2.3", "::1", "2001:4860:4860::8888"} {
		if resource.PublicEndpointIPv4(netip.MustParseAddr(address)) {
			t.Errorf("auto-selected special address %s", address)
		}
	}
}
