package cli

import (
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

// init --reset has no journal: an interruption leaves the original yard whole
// until its teardown, and the same command then finishes with one new empty
// yard and no registered project. After the teardown a plain init is enough.
func TestInitResetFinishesAfterEveryInterruption(t *testing.T) {
	interrupt.Sweep(t, interrupt.Case[hardCleanupCase]{
		Setup: newHardCleanupCase,
		Run: func(_ *testing.T, test hardCleanupCase, in *interrupt.Injector) interrupt.Outcome {
			return test.run(in, "init", "--reset")
		},
		Signature: func(_ *testing.T, test hardCleanupCase) any { return test.yardState() },
		Completed: func(t *testing.T, test hardCleanupCase, o interrupt.Outcome) {
			want := []string{"teardown producer", "teardown yard", "teardown state"}
			for _, stage := range application.InitStages(domain.Context{}) {
				want = append(want, "stage "+string(stage.ID))
			}
			if want = append(want, "hooks", "stage finalize"); o.Code != 0 || !slices.Equal(test.world.effects, want) || test.yardState() != "replacement empty registered=false" {
				t.Fatalf("effects=%q, want %q; %s: %+v", test.world.effects, want, test.yardState(), o)
			}
		},
		Interrupted: func(t *testing.T, test hardCleanupCase, p interrupt.Point, o interrupt.Outcome) {
			if whole := test.yardState() == "original "+cleanupWitness+" registered=true"; o.Code != 1 || whole != (p.Name == "teardown producer" || p.Name == "teardown yard" && p.Seam == "before") {
				t.Fatalf("%s: %s: %+v", p, test.yardState(), o)
			}
		},
		Resumed: func(t *testing.T, _ hardCleanupCase, p interrupt.Point, o interrupt.Outcome) {
			if o.Code != 0 {
				t.Fatalf("%s: %+v", p, o)
			}
		},
		MinPoints: 38,
	})
	for _, cut := range []string{"after teardown state", "after stage instance"} {
		t.Run("plain init "+cut, func(t *testing.T) {
			test := newHardCleanupCase(t)
			test.world.fail = cut
			if o := test.run(&interrupt.Injector{}, "init", "--reset"); o.Code != 1 {
				t.Fatalf("interruption: %+v", o)
			}
			if o := test.run(&interrupt.Injector{}, "init"); o.Code != 0 || test.yardState() != "replacement empty registered=false" || test.world.created != 1 {
				t.Fatalf("%s: %+v", test.yardState(), o)
			}
		})
	}
}
