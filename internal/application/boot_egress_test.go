package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestBootAppliesEgressBeforeAnyPowerChange(t *testing.T) {
	for _, test := range []struct {
		name      string
		instances map[string]ports.InstanceInfo
		failure   error
	}{
		{"no managed yard", map[string]ports.InstanceInfo{}, nil},
		{"failing apply", map[string]ports.InstanceInfo{
			"p/start": managedPowerInstance("p", "start", "Stopped", domain.PowerRunning)}, errors.New("nft refused")},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &testkit.Incus{Instances: test.instances}
			applied := 0
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake,
				NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock,
				ApplyEgress: func(context.Context, []string) error {
					applied++
					return test.failure
				},
				Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
			}
			result, err := reconciler.Run(context.Background())
			if applied != 1 || len(fake.PowerUpdates) != 0 || len(result.Started) != 0 {
				t.Fatalf("applied=%#v updates=%#v result=%#v", applied, fake.PowerUpdates, result)
			}
			if test.failure == nil && err != nil ||
				test.failure != nil && (!errors.Is(err, test.failure) || !strings.Contains(err.Error(), "fail-closed")) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
