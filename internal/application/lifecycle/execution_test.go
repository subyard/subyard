package lifecycle

import (
	"testing"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
)

func TestLifecycleExecutionBuildsTypedStopDelta(t *testing.T) {
	for _, test := range []struct {
		name      string
		execution Execution
		action    domain.ActionID
		changed   bool
	}{
		{name: "stopped", execution: Execution{Action: "stop"}, action: "yard.stop"},
		{name: "running", execution: Execution{Action: "stop", Changed: true}, action: "yard.stop", changed: true},
		{name: "forced", execution: Execution{Action: "stop", Force: true, Changed: true}, action: "yard.stop-force", changed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			action, delta, err := test.execution.ActionPlan(command.Definition{Name: "stop"}, domain.Context{
				IncusProject: "subyard", YardInstanceName: "yard",
			})
			if err != nil || action != test.action || delta.Changed != test.changed {
				t.Fatalf("action=%q delta=%#v err=%v", action, delta, err)
			}
			if test.changed && len(delta.Consequences) == 0 {
				t.Fatal("changed lifecycle action has no consequences")
			}
		})
	}
}
