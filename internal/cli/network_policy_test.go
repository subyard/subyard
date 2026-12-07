package cli

import (
	"context"

	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

type testNetworkPolicyLock struct{}

func (testNetworkPolicyLock) Acquire(context.Context) (func(), error) {
	return func() {}, nil
}

// allowTestNetworkPolicy is a host network without a policy or an ACL.
func allowTestNetworkPolicy() *yardnetwork.Service {
	return &yardnetwork.Service{Host: yardnetworktest.NewHost(yardnetwork.Snapshot{}), Lock: testNetworkPolicyLock{}}
}
