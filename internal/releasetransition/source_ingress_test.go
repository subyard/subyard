package releasetransition

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"testing"
)

// Ingress steps come only from releases this engine cannot update from. A
// journal that stopped after them is refused with its protected state
// unchanged; completed history stays readable.
func TestRetiredIngressStepsAreRefusedUnfinishedAndReadWhenComplete(t *testing.T) {
	for _, kind := range []V2IngressOperationKind{V2LegacyV1Import, V2SourceImport, V2SourceEntrypoints} {
		for _, stop := range []string{"after-step-evidence", "after-target-active", ""} {
			complete := stop == ""
			t.Run(string(kind)+"/"+cmp.Or(stop, "complete"), func(t *testing.T) {
				transition, configHome, _ := v2TransitionFixture(t, func(point string) error {
					if !complete && point == stop {
						return errors.New("interrupted")
					}
					return nil
				})
				goal := Goal{Target: "release-a", Direction: DirectionActivateTarget}
				inspection, err := transition.Inspect(context.Background(), goal)
				if err != nil {
					t.Fatal(err)
				}
				outcome, err := transition.Converge(context.Background(), Execution{Plan: inspection.Plan, Authorization: v2TestAuthorization(inspection.Plan)})
				if err != nil || complete != (outcome.Status == StatusReady) {
					t.Fatalf("fixture outcome: %+v %v", outcome, err)
				}
				addRetiredIngressStep(t, transition, kind)
				before := snapshotStoreV2Tree(t, configHome)

				options := transition.options
				options.fault = nil
				resumed, err := NewV2Transition(options)
				if kind == V2LegacyV1Import && !complete {
					if !errors.Is(err, ErrCompatibilityIngressUnavailable) {
						t.Fatalf("unfinished import: %v", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					inspection, err = resumed.Inspect(context.Background(), goal)
					if err != nil {
						t.Fatal(err)
					}
					if complete {
						if inspection.Outcome == nil || inspection.Outcome.Status != StatusReady {
							t.Fatalf("completed history was refused: %+v", inspection)
						}
					} else {
						_, _, resource := ingressOperationIDs(kind)
						if len(inspection.Blockers) != 1 || inspection.Blockers[0].Resource != resource ||
							inspection.Blockers[0].Code != CodePlanStale || inspection.Blockers[0].Retry != "run yard update --check" {
							t.Fatalf("unfinished source step: %+v outcome=%+v", inspection, inspection.Outcome)
						}
						outcome, err := resumed.Converge(context.Background(), Execution{Plan: inspection.Plan, Authorization: v2TestAuthorization(inspection.Plan)})
						if err == nil && outcome.Status == StatusReady {
							t.Fatal("unfinished source step converged")
						}
					}
				}
				if !bytes.Equal(before, snapshotStoreV2Tree(t, configHome)) {
					t.Fatal("reading retired ingress history changed protected state")
				}
			})
		}
	}
}

func addRetiredIngressStep(t *testing.T, transition *V2Transition, kind V2IngressOperationKind) {
	t.Helper()
	snapshot, err := transition.store.ReadCurrentJournal()
	if err != nil {
		t.Fatal(err)
	}
	journal, err := ParseJournal(snapshot.Payload)
	if err != nil {
		t.Fatal(err)
	}
	migration, id, resource := ingressOperationIDs(kind)
	step := JournalStep{ID: id, Migration: migration, Resource: resource, Decision: DecisionCanonicalize, Expected: digestB, Desired: digestC, Checkpoint: StepVerified}
	evidence := evidenceFor(journal, step, EvidenceVerified, step.Desired, digestD)
	step.Evidence = &evidence
	journal.Steps = append([]JournalStep{step}, journal.Steps...)
	journal.IntentDigest = bindJournalIntent(journal.AuthorizationPlan, journal.ResumePlan, journal.ObservationScope, journal.Steps)
	if err := transition.persistJournal(&journal, &snapshot); err != nil {
		t.Fatal(err)
	}
}
