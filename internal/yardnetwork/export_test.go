package yardnetwork

import "net/netip"

// Exports for the external tests over the canonical host network fake.
var NetworkFixture = networkFixture

// FixturePublished are the published-port sources of the fixture bridge.
var FixturePublished = publishedSources(netip.MustParsePrefix("10.80.0.1/24"))

const ACLYardLabel = aclYardLabel

func (approved ApprovedIngress) Proxy(binding Binding) map[string]string {
	return approved.proxy(binding)
}

func (host IDKeyedHost) Rekey(policy Policy, toNames bool) (Policy, error) {
	return host.rekey(policy, toNames)
}
