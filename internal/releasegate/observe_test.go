package releasegate

import (
	"reflect"
	"testing"

	"github.com/Subyard/Subyard/internal/releasetransition"
)

func TestObserveAttributesEveryCauseToYards(t *testing.T) {
	type (
		outcome    = releasetransition.Outcome
		inspection = releasetransition.Inspection
		decision   = releasetransition.RedactedDecision
	)
	attribution := func(owner, result string) decision {
		return decision{Resource: "activation." + owner, Scope: releasetransition.YardAttributionScope,
			Decision: releasetransition.DecisionPreserve, Result: result}
	}
	drift := func(owner string) decision {
		return decision{Resource: "activation." + owner, Scope: "activation", Decision: releasetransition.DecisionCanonicalize}
	}
	blocker := func(resource, message string) releasetransition.Blocker {
		return releasetransition.Blocker{Code: releasetransition.CodeDependencyUnavailable, Resource: resource, Message: message, Retry: "retry"}
	}
	migration := outcome{Status: releasetransition.StatusMigrationRequired, Code: releasetransition.CodeTransitionRequired, Active: "a", Target: "a"}
	blocked := outcome{Status: releasetransition.StatusOperatorActionRequired, Code: releasetransition.CodeDependencyUnavailable, Active: "a", Target: "a"}
	resume := releasetransition.TransactionID("fixture")
	for _, row := range []struct {
		name       string
		outcome    outcome
		inspection inspection
		dirty      bool
		want       map[string]YardState
		order      []string
		every      bool
	}{
		{name: "drift, default first", outcome: migration,
			inspection: inspection{Decisions: []decision{drift("guest"), attribution("guest", "drift alpha"), attribution("guest", "drift default")}},
			want:       map[string]YardState{"alpha": {Drift: true}, "default": {Drift: true}}, order: []string{"default", "alpha"}},
		{name: "failed yard keeps its own message", outcome: blocked,
			inspection: inspection{Decisions: []decision{attribution("guest", "failed alpha"), attribution("guest", "unreachable beta")},
				Blockers: []releasetransition.Blocker{blocker("activation.guest", "yard alpha: broken; yard beta: silent")}},
			want: map[string]YardState{"alpha": {Failed: true, Messages: []string{"yard alpha: broken"}},
				"beta": {Unreachable: true, Messages: []string{"yard beta: silent"}}}, order: []string{"alpha", "beta"}},
		{name: "pending configuration", outcome: blocked,
			inspection: inspection{Decisions: []decision{attribution("guest", "pending alpha")},
				Blockers: []releasetransition.Blocker{blocker("activation.guest.pending-configuration", "yard alpha: later")}},
			want: map[string]YardState{"alpha": {Pending: true, Messages: []string{"yard alpha: later"}, Retry: "retry"}}, order: []string{"alpha"}},
		{name: "invalid default configuration of a host owner", outcome: blocked,
			inspection: inspection{Decisions: []decision{attribution("host", "config default")},
				Blockers: []releasetransition.Blocker{blocker("activation.host", "invalid")}},
			want: map[string]YardState{"default": {Config: true}}, order: []string{"default"}, every: true},
		{name: "drift without a yard", outcome: migration, inspection: inspection{Decisions: []decision{drift("guest")}}},
		{name: "drift of a host owner", outcome: migration,
			inspection: inspection{Decisions: []decision{drift("host"), attribution("host", "drift alpha")}}},
		{name: "unknown kind", outcome: migration,
			inspection: inspection{Decisions: []decision{drift("guest"), attribution("guest", "drift alpha"), attribution("guest", "other alpha")}}},
		{name: "pending migration", outcome: migration,
			inspection: inspection{Decisions: []decision{drift("guest"), attribution("guest", "drift alpha"), {Resource: "settings", Decision: releasetransition.DecisionCanonicalize}}}},
		{name: "unfinished transition", outcome: migration,
			inspection: inspection{Resume: &resume, Decisions: []decision{drift("guest"), attribution("guest", "drift alpha")}}},
		{name: "unclean history", outcome: migration, dirty: true,
			inspection: inspection{Decisions: []decision{drift("guest"), attribution("guest", "drift alpha")}}},
	} {
		t.Run(row.name, func(t *testing.T) {
			row.inspection.Outcome = &row.outcome
			gate, scoped := Observe(&row.outcome, &row.inspection, []string{"guest"}, func(releasetransition.Outcome) bool { return !row.dirty })
			if scoped != (row.want != nil) {
				t.Fatalf("yard-scoped = %t", scoped)
			}
			if !scoped {
				return
			}
			got := map[string]YardState{}
			for yard, state := range gate.Yards {
				got[yard] = *state
			}
			if !reflect.DeepEqual(got, row.want) || !reflect.DeepEqual(gate.Order, row.order) || gate.EveryYard != row.every {
				t.Errorf("gate %+v order %v every %t", got, gate.Order, gate.EveryYard)
			}
		})
	}
}
