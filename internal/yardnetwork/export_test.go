package yardnetwork

// Exports for the external tests over the canonical host network fake.
var NetworkFixture = networkFixture

const ACLYardLabel = aclYardLabel

func (approved ApprovedIngress) Proxy(binding Binding) map[string]string {
	return approved.proxy(binding)
}

func (host IDKeyedHost) Rekey(policy Policy, toNames bool) (Policy, error) {
	return host.rekey(policy, toNames)
}
