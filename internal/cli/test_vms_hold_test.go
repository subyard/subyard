package cli

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/testvmsruntime"
	"github.com/Subyard/Subyard/internal/domain"
)

// The recover plan tells the operator that it lifts an active hold.
func TestTestVMRecoverPlanNamesALiftedHold(t *testing.T) {
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	for _, scenario := range []struct {
		name string
		slot testvmsruntime.LeaseSlot
		want bool
	}{
		{"held", testvmsruntime.LeaseSlot{State: testvmsruntime.SlotQuarantined, HoldLevel: 2, HoldUntil: until}, true},
		{"expired hold", testvmsruntime.LeaseSlot{State: testvmsruntime.SlotQuarantined, HoldLevel: 2, HoldUntil: time.Now().Add(-time.Hour)}, false},
		{"no hold", testvmsruntime.LeaseSlot{State: testvmsruntime.SlotQuarantined}, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			execution := &testVMExecution{action: "recover", slot: 3, snapshot: &scenario.slot}
			_, delta, err := execution.actionPlan()
			if err != nil {
				t.Fatal(err)
			}
			// The confirmation shows the operation steps' consequences.
			for _, consequences := range [][]string{delta.Consequences, domain.OperationStepConsequences(execution.steps())} {
				lifted := slices.ContainsFunc(consequences, func(line string) bool {
					return strings.Contains(line, "lift the loop-protection hold that keeps slot 3 until "+until.Format(time.RFC3339))
				})
				if lifted != scenario.want {
					t.Fatalf("consequences = %q", consequences)
				}
			}
		})
	}
}

// Slot actions delete guest disks: the confirmation names everything they do.
func TestTestVMSlotStepsStateEveryConsequence(t *testing.T) {
	hold := testvmsruntime.LeaseSlot{State: testvmsruntime.SlotQuarantined, HoldLevel: 2, HoldUntil: time.Now().Add(time.Hour)}
	for _, execution := range []*testVMExecution{
		{action: "retire-legacy", slot: 1},
		{action: "revoke", slot: 1},
		{action: "revoke", slot: 1, legacyRetained: true},
		{action: "recover", slot: 1, snapshot: &hold},
	} {
		_, delta, err := execution.actionPlan()
		if err != nil {
			t.Fatal(err)
		}
		steps := execution.steps()
		if err := domain.ValidateOperationSteps(steps); err != nil {
			t.Fatalf("%s: %v", execution.action, err)
		}
		shown := strings.Join(domain.OperationStepConsequences(steps), "; ")
		for _, line := range delta.Consequences {
			if !strings.Contains(shown, line) {
				t.Errorf("%s does not say %q: %q", execution.action, line, shown)
			}
		}
	}
}
