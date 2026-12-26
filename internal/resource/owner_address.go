package resource

import "net/netip"

// OwnerIPv4 is an address of one active local interface.
type OwnerIPv4 struct {
	Interface string
	Address   netip.Addr
}

// PublicEndpointIPv4 is deliberately conservative for automatic publication.
// Explicit owner addresses may still use private networks for test deployments.
func PublicEndpointIPv4(address netip.Addr) bool {
	if !address.Is4() || !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	for _, reserved := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
		"192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
	} {
		if netip.MustParsePrefix(reserved).Contains(address) {
			return false
		}
	}
	return true
}
