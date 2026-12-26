package hostruntime

import (
	"net"
	"net/netip"

	"github.com/Subyard/Subyard/internal/resource"
)

// OwnerIPv4Addresses observes addresses assigned to active local interfaces.
// It does not use an external IP service, which could return an upstream NAT IP.
func OwnerIPv4Addresses() ([]resource.OwnerIPv4, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var result []resource.OwnerIPv4
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err == nil && prefix.Addr().Is4() {
				result = append(result, resource.OwnerIPv4{Interface: iface.Name, Address: prefix.Addr()})
			}
		}
	}
	return result, nil
}
