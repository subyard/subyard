package releasetransition

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLedgerTraceRejectsChangedPinsAndUnprovenHistory(t *testing.T) {
	registry := v2TestRegistry(t)
	ledger := BaselineLedgerV2(registry)
	migration := registry.Migrations[0]
	edge, err := nextLedgerEdge(registry, ledger, migration)
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := MarshalLedgerV2(ledger, registry)
	if err != nil {
		t.Fatal(err)
	}
	after, desired, err := MarshalLedgerV2(ledgerFromAuthority(edge.After()), registry)
	if err != nil {
		t.Fatal(err)
	}
	step := JournalStep{ID: migration.ID + ".ledger", Migration: migration.ID, Resource: "ledger." + migration.Domain, Decision: DecisionTransform, Expected: fingerprintPayload(before), Desired: desired}
	for _, mutate := range []func(*JournalStep){func(s *JournalStep) { s.Expected = digestB }, func(s *JournalStep) { s.Desired = digestB }, func(s *JournalStep) { s.Migration = "foreign"; s.ID = "foreign.ledger" }} {
		altered := step
		mutate(&altered)
		if _, err := ledgerTrace(registry, ledger, []JournalStep{altered}); err == nil {
			t.Fatal("altered trace accepted")
		}
	}
	transition := &V2Transition{registry: registry}
	work := ledgerMigrationWork(PlannerStepIntent{}, migration, edge, authorityLedgerRevision{protectedSnapshotFromPayload(before)}, after)
	if err := transition.validateLedgerWork(work, step); err != nil {
		t.Fatal(err)
	}
	work.ledgerRecipe().to = append([]byte(nil), after...)
	work.ledgerRecipe().to[0] = 'x'
	if err := transition.validateLedgerWork(work, step); err == nil {
		t.Fatal("changed edge recipe accepted")
	}
}

func TestHistoryAdaptersRejectZeroRegistryAndForeignEdge(t *testing.T) {
	if _, err := ParseMigrationLedger(absentProtectedSnapshot(), absentProtectedSnapshot(), RegistryV2{}, digestA); err == nil {
		t.Fatal("absent snapshots admitted a zero registry")
	}
	registry := v2TestRegistry(t)
	foreign := registry
	foreign.Migrations = append([]MigrationDefinitionV2(nil), registry.Migrations...)
	foreign.Migrations[0].Kind = "foreign-kind"
	before := BaselineLedgerV2(registry)
	edge, err := nextLedgerEdge(foreign, before, foreign.Migrations[0])
	if err != nil {
		t.Fatal(err)
	}
	from, _, err := MarshalLedgerV2(before, registry)
	if err != nil {
		t.Fatal(err)
	}
	to, desired, err := MarshalLedgerV2(ledgerFromAuthority(edge.After()), registry)
	if err != nil {
		t.Fatal(err)
	}
	migration := edge.Migration()
	step := JournalStep{ID: migration.ID + ".ledger", Migration: migration.ID, Resource: "ledger." + migration.Domain, Decision: DecisionTransform, Expected: fingerprintPayload(from), Desired: desired}
	work := ledgerMigrationWork(PlannerStepIntent{}, migration, edge, authorityLedgerRevision{protectedSnapshotFromPayload(from)}, to)
	transition := &V2Transition{registry: registry}
	if err := transition.validateLedgerWork(work, step); err == nil {
		t.Fatal("foreign edge admitted")
	}
}

func TestLedgerWorkRejectsReorderedForeignRegistry(t *testing.T) {
	payload, err := os.ReadFile(filepath.Join("testdata", "v0.30.0-release-transition.json"))
	if err != nil {
		t.Fatal(err)
	}
	registry, _, err := ParseRegistryV2(payload, BuiltinCapabilityCatalog())
	if err != nil {
		t.Fatal(err)
	}
	foreign := registry
	foreign.Migrations = append([]MigrationDefinitionV2(nil), registry.Migrations...)
	foreign.Migrations[0], foreign.Migrations[1] = foreign.Migrations[1], foreign.Migrations[0]
	before := BaselineLedgerV2(registry)
	migration := foreign.Migrations[0]
	edge, err := nextLedgerEdge(foreign, before, migration)
	if err != nil {
		t.Fatal(err)
	}
	from, _, err := MarshalLedgerV2(before, registry)
	if err != nil {
		t.Fatal(err)
	}
	to, desired, err := MarshalLedgerV2(ledgerFromAuthority(edge.After()), registry)
	if err != nil {
		t.Fatal(err)
	}
	step := JournalStep{ID: migration.ID + ".ledger", Migration: migration.ID, Resource: "ledger." + migration.Domain, Decision: DecisionTransform, Expected: fingerprintPayload(from), Desired: desired}
	work := ledgerMigrationWork(PlannerStepIntent{}, migration, edge, authorityLedgerRevision{protectedSnapshotFromPayload(from)}, to)
	transition := &V2Transition{registry: registry}
	if err := transition.validateLedgerWork(work, step); err == nil {
		t.Fatal("foreign registry with reordered independent definitions admitted its different canonical next edge")
	}
}

// Source ingress and the ledger migration share one journal: a fresh process
// resumes from every durable cut between them, under legacy and checkpointed
// history, without reopening completed work.
func TestV2SourceAndLedgerFrontierResumesAtDurableCuts(t *testing.T) {
	for _, checkpointed := range []bool{false, true} {
		for _, cut := range []struct {
			name, point string
			occurrence  int
		}{
			{"captured-import", "after-step-evidence", 1},
			{"captured-ledger", "after-step-evidence", 2},
			{"applied-ledger", "after-ledger-cas", 1},
			{"captured-entrypoints", "after-step-evidence", 3},
			{"reconciling", "after-reconciling", 1},
		} {
			name := "legacy/"
			if checkpointed {
				name = "checkpoint/"
			}
			t.Run(name+cut.name, func(t *testing.T) {
				transition, configHome, _ := v2TransitionFixture(t, nil)
				oldPayload := v2RegistryPayloadBeforeVehicle()
				oldRegistry, oldDigest, err := ParseRegistryV2(oldPayload, BuiltinCapabilityCatalog())
				if err != nil {
					t.Fatal(err)
				}
				projection, _, err := MarshalLedgerV2(BaselineLedgerV2(oldRegistry), oldRegistry)
				if err != nil {
					t.Fatal(err)
				}
				missing, err := transition.store.ReadLedger()
				if err != nil {
					t.Fatal(err)
				}
				if err := transition.store.CompareAndSwapLedger(missing, projection); err != nil {
					t.Fatal(err)
				}
				payload := v2RegistryPayload(t)
				registry, digest, err := ParseRegistryV2(payload, BuiltinCapabilityCatalog())
				if err != nil {
					t.Fatal(err)
				}
				if checkpointed {
					prior, err := transition.store.ReadMigrationLedger(oldRegistry, oldDigest)
					if err != nil {
						t.Fatal(err)
					}
					if err := transition.store.ConvertMigrationLedger(prior, oldRegistry, oldDigest, registry, digest); err != nil {
						t.Fatal(err)
					}
				}
				source := &v2IngressFixture{
					inspection: V2IngressInspection{
						Operations: []V2IngressOperation{
							{Kind: V2SourceImport, Decision: DecisionCanonicalize, Expected: digestB, Desired: digestC},
							{Kind: V2SourceEntrypoints, Decision: DecisionCanonicalize, Expected: digestC, Desired: digestA},
						},
						Prospective: v2DiskSettingsView{configHome: configHome, yards: []string{"hermes"}},
					},
					actual: map[V2IngressOperationKind]Fingerprint{V2SourceImport: digestB, V2SourceEntrypoints: digestC},
				}
				options := transition.options
				options.Ingress = source
				options.MigrationCheckpoint = checkpointed
				options.SourceMigrationCheckpoint = true
				seen := 0
				options.fault = func(point string) error {
					if point == cut.point {
						seen++
						if seen == cut.occurrence {
							return errors.New("stop at durable cut")
						}
					}
					return nil
				}
				transition, err = NewV2Transition(options)
				if err != nil {
					t.Fatal(err)
				}
				goal := Goal{Target: "release-a", Direction: DirectionActivateTarget}
				inspection, err := transition.Inspect(context.Background(), goal)
				if err != nil || len(inspection.Blockers) != 0 {
					t.Fatalf("inspect: %+v %v", inspection, err)
				}
				outcome, err := transition.Converge(context.Background(), Execution{Plan: inspection.Plan, Authorization: v2TestAuthorization(inspection.Plan)})
				if err != nil || outcome.Status != StatusRecovering || seen != cut.occurrence {
					t.Fatalf("durable cut: %+v %v (seen %d)", outcome, err, seen)
				}
				if checkpointed {
					state, err := transition.store.ReadMigrationLedger(registry, digest)
					if err != nil || !bytes.Equal(state.ProjectionSnapshot.Payload, projection) {
						t.Fatalf("frozen projection changed: %v", err)
					}
				}
				// A newly constructed transition must recover from durable state and the
				// same approved bindings, without relying on its predecessor's memory.
				options.fault = nil
				fresh, err := NewV2Transition(options)
				if err != nil {
					t.Fatal(err)
				}
				resume, err := fresh.Inspect(context.Background(), goal)
				if err != nil || resume.Resume == nil || len(resume.Blockers) != 0 {
					t.Fatalf("resume: %+v %v", resume, err)
				}
				outcome, err = fresh.Converge(context.Background(), Execution{Plan: resume.Plan, Authorization: v2TestAuthorization(resume.Plan)})
				if err != nil || outcome.Status != StatusReady {
					t.Fatalf("resume converge: %+v %v", outcome, err)
				}
				state, err := fresh.store.ReadMigrationLedger(registry, digest)
				if err != nil || state.Ledger.Domains["power-metadata"].Epoch != 4 || state.Ledger.Domains["settings"].Epoch != 3 {
					t.Fatalf("resumed ledger: %+v %v", state.Ledger, err)
				}
				if source.actual[V2SourceImport] != digestC || source.actual[V2SourceEntrypoints] != digestA {
					t.Fatalf("source work did not finish: %v", source.actual)
				}
			})
		}
	}
}
