package releasetransition

import (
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
