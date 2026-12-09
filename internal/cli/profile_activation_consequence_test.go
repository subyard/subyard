package cli

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

func TestRuntimeConsequencesNameYardsOnceWithinTextBound(t *testing.T) {
	order := []string{"service restarts", "worker restarts"}
	got := runtimeConsequences(order, map[string][]string{"service restarts": {"alpha", "beta"}, "worker restarts": {"gamma"}})
	if !slices.Equal(got, []string{"yards alpha, beta: service restarts", "yard gamma: worker restarts"}) {
		t.Fatalf("consequences = %q", got)
	}
	many := []string{}
	for range 40 {
		many = append(many, strings.Repeat("y", 20))
	}
	got = runtimeConsequences([]string{"service restarts"}, map[string][]string{"service restarts": many})
	if !slices.Equal(got, []string{"40 yards: service restarts"}) {
		t.Fatalf("bounded consequences = %q", got)
	}
	if got := runtimeConsequences(nil, nil); len(got) != 0 {
		t.Fatalf("empty consequences = %q", got)
	}
}

// A deferred yard's disclosure is planned work of its next init: the release
// plan names the yard while the owner stays converged and applies nothing.
func TestDeferredRuntimeDisclosureIsPlannedWithoutApply(t *testing.T) {
	owner, state, platform, _, _ := profileRootCommandFixture(t)
	ctx := context.Background()
	*state = ports.RuntimeObservation{State: ports.RuntimeStateDeferred, Consequence: "its pool access waits for its next init"}
	observed, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !observed.Converged || len(observed.Consequences) != 0 ||
		!slices.Equal(observed.Planned, []string{"yard default: its pool access waits for its next init"}) {
		t.Fatalf("deferred disclosure = %+v, %v", observed, err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil || slices.Contains(platform.applied, ports.ReconcileStageProfileRuntimes) {
		t.Fatalf("deferred yard was applied: %v %v", platform.applied, err)
	}
	*state = ports.RuntimeObservation{State: ports.RuntimeStateDeferred}
	if observed, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || observed.Planned != nil {
		t.Fatalf("silent deferral = %+v, %v", observed, err)
	}
}
