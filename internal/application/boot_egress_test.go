package application

import (
	"context"
	"errors"
	"reflect"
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
			var applied [][]string
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake,
				NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock,
				ApplyEgress: func(_ context.Context, bridges []string) error {
					applied = append(applied, bridges)
					return test.failure
				},
				Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
			}
			result, err := reconciler.Run(context.Background())
			if len(applied) != 1 || len(fake.PowerUpdates) != 0 || len(result.Started) != 0 {
				t.Fatalf("applied=%#v updates=%#v result=%#v", applied, fake.PowerUpdates, result)
			}
			if test.failure == nil {
				if err != nil || len(applied[0]) != 0 {
					t.Fatalf("empty host: err=%v applied=%#v", err, applied)
				}
				return
			}
			if !errors.Is(err, test.failure) || !strings.Contains(err.Error(), "fail-closed") ||
				!reflect.DeepEqual(applied[0], []string{"incusbr0"}) {
				t.Fatalf("failing apply: err=%v applied=%#v", err, applied)
			}
		})
	}
}
