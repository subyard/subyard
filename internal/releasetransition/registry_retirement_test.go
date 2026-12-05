package releasetransition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func retiringRegistryPayload(t *testing.T) []byte {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join("..", "..", "config", "release-transition.json"))
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(filepath.Join("testdata", "retiring-candidate-registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, fixture) {
		t.Fatal("the shipped registry is not the reviewed retiring candidate registry")
	}
	return payload
}

func retirementTransitionOptions(t *testing.T, configHome string, payload []byte, links *ReleaseLinks, releases ReleasePair, transaction TransactionID) V2Options {
	t.Helper()
	return V2Options{
		ConfigHome: configHome, Releases: releases,
		ObserveLinks: func(context.Context) (ReleaseLinks, error) { return *links, nil },
		ActivateLinks: func(_ context.Context, pair ReleasePair) (ReleaseLinks, error) {
			*links = ReleaseLinks{Active: pair.Target, Previous: releaseIDPointer(pair.From)}
			return *links, nil
		},
		RegistryPayload: payload, ArtifactDigest: digestA,
		OwnerRegistration:   &v2TestOwnerRegistration{state: OwnerRegistrationAbsent},
		RegisteredYards:     []V2ActivationReconciler{&v2TestReconciler{id: "yard.hermes"}},
		GuestDiskTmp:        []V2ActivationReconciler{&v2TestReconciler{id: "yard.hermes"}},
		MigrationCheckpoint: true, SourceMigrationCheckpoint: true,
		NewTransactionID: func() TransactionID { return transaction },
		VerifyAuthorization: func(plan PlanToken, authorization Authorization) bool {
			return authorization == v2TestAuthorization(plan)
		},
	}
}

func convergeRetirementTransition(t *testing.T, options V2Options) *V2Transition {
	t.Helper()
	transition, err := NewV2Transition(options)
	if err != nil {
		t.Fatal(err)
	}
	inspection, err := transition.Inspect(context.Background(), Goal{Target: options.Releases.Target, Direction: DirectionActivateTarget})
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := transition.Converge(context.Background(), Execution{Plan: inspection.Plan, Authorization: v2TestAuthorization(inspection.Plan)})
	if err != nil || outcome.Status != StatusReady {
		t.Fatalf("converge %s: %+v %v", options.Releases.Target, outcome, err)
	}
	return transition
}

// A completed install written with the frozen 0.28-era vocabulary stays
// admissible as source history after an update to the retiring registry.
func TestRetiredRegistryAdmitsRetainedPreRetirementInstall(t *testing.T) {
	retiring := retiringRegistryPayload(t)
	for _, source := range []string{"0.30.0", "0.32.0", "0.34.0"} {
		t.Run(source, func(t *testing.T) {
			original, err := os.ReadFile(filepath.Join("testdata", "v"+source+"-release-transition.json"))
			if err != nil {
				t.Fatal(err)
			}
			configHome := settingsV2Fixture(t, map[string]string{
				"yards/hermes/config.env": "YARD_TEMPLATE=e2e-vms\nNESTED_E2E_VMS=0\nSSH_PORT=2224\n",
			})
			links := ReleaseLinks{Active: ReleaseID(source + "-aaaaaaaaaaaa")}
			options := retirementTransitionOptions(t, configHome, original, &links, ReleasePair{From: links.Active, Target: links.Active}, "tx-install")
			convergeRetirementTransition(t, options)
			options.Releases = ReleasePair{From: links.Active, Target: "1.0.0-bbbbbbbbbbbb"}
			options.RegistryPayload, options.ArtifactDigest = retiring, digestB
			options.NewTransactionID = func() TransactionID { return "tx-upgrade" }
			upgraded := convergeRetirementTransition(t, options)
			store, err := NewPOSIXV2Store(configHome)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.InspectSourceMetadata(upgraded.registry, upgraded.registryDigest); err != nil {
				t.Fatalf("source metadata after the update: %v", err)
			}
		})
	}
}

func TestRetiredRegistryFreshInstallPublishesFloorLedger(t *testing.T) {
	retiring := retiringRegistryPayload(t)
	configHome := settingsV2Fixture(t, nil)
	links := ReleaseLinks{Active: "1.0.0-aaaaaaaaaaaa"}
	options := retirementTransitionOptions(t, configHome, retiring, &links, ReleasePair{From: links.Active, Target: links.Active}, "tx-install")
	installed := convergeRetirementTransition(t, options)
	store, err := NewPOSIXV2Store(configHome)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.ReadMigrationLedger(installed.registry, installed.registryDigest)
	if err != nil {
		t.Fatal(err)
	}
	payload, _, err := MarshalLedgerV2(state.Ledger, installed.registry)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"schemaVersion":2,"domains":{"owner-registration":{"epoch":3,"applied":[]},"power-metadata":{"epoch":4,"applied":["introduce-nm-device-guard-v4"]},"project-state":{"epoch":1,"applied":[]},"settings":{"epoch":3,"applied":[]}}}` + "\n"
	if string(payload) != want {
		t.Fatalf("fresh install ledger = %s", payload)
	}
	if _, err := store.InspectSourceMetadata(installed.registry, installed.registryDigest); err != nil {
		t.Fatalf("fresh install source metadata: %v", err)
	}
}

// Only the initial self-activation may start from absent history; absence is
// never the retired floor of an update, a rollback pair or a lost ledger.
func TestRetiredRegistryRefusesAbsentHistoryOutsideInitialActivation(t *testing.T) {
	retiring := retiringRegistryPayload(t)
	previous := ReleaseID("0.32.0-cccccccccccc")
	for _, test := range []struct {
		name     string
		links    ReleaseLinks
		releases ReleasePair
		retry    string
	}{
		// An installed release that never activated itself owns its first history.
		{"update", ReleaseLinks{Active: "0.32.0-cccccccccccc"}, ReleasePair{From: "0.32.0-cccccccccccc", Target: "1.0.0-aaaaaaaaaaaa"}, "run yard migrate of the installed release"},
		{"retained previous", ReleaseLinks{Active: "1.0.0-aaaaaaaaaaaa", Previous: &previous}, ReleasePair{From: "1.0.0-aaaaaaaaaaaa", Target: "1.0.0-aaaaaaaaaaaa"}, "restore the missing protected files"},
		{"predecessor pair", ReleaseLinks{Active: "1.0.0-aaaaaaaaaaaa"}, ReleasePair{From: "1.0.0-aaaaaaaaaaaa", Previous: &previous, Target: "1.0.0-aaaaaaaaaaaa"}, "restore the missing protected files"},
	} {
		t.Run(test.name, func(t *testing.T) {
			links := test.links
			transition, err := NewV2Transition(retirementTransitionOptions(t, settingsV2Fixture(t, nil), retiring, &links, test.releases, "tx-refused"))
			if err != nil {
				t.Fatal(err)
			}
			assertAbsentHistoryRefused(t, transition, test.releases.Target, test.retry)
		})
	}
	t.Run("lost after install", func(t *testing.T) {
		configHome := settingsV2Fixture(t, nil)
		links := ReleaseLinks{Active: "1.0.0-aaaaaaaaaaaa"}
		options := retirementTransitionOptions(t, configHome, retiring, &links, ReleasePair{From: links.Active, Target: links.Active}, "tx-install")
		convergeRetirementTransition(t, options)
		for _, name := range []string{"ledger.json", migrationLedgerCheckpointName} {
			if err := os.Remove(filepath.Join(configHome, "release-transition", "v2", name)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		transition, err := NewV2Transition(options)
		if err != nil {
			t.Fatal(err)
		}
		assertAbsentHistoryRefused(t, transition, links.Active, "restore the missing protected files")
	})
	// An interrupted first installation names the step that completes it when
	// another goal, such as yard update --version, finds its unfinished journal.
	t.Run("interrupted initial journal", func(t *testing.T) {
		configHome := settingsV2Fixture(t, nil)
		links := ReleaseLinks{Active: "1.0.0-aaaaaaaaaaaa"}
		options := retirementTransitionOptions(t, configHome, retiring, &links, ReleasePair{From: links.Active, Target: links.Active}, "tx-install")
		transition, err := NewV2Transition(options)
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := transition.Inspect(context.Background(), Goal{Target: links.Active, Direction: DirectionActivateTarget})
		if err != nil {
			t.Fatal(err)
		}
		transition.options.fault = func(point string) error {
			if point == "after-journal-authorized" {
				return errors.New("interrupted")
			}
			return nil
		}
		if outcome, err := transition.Converge(context.Background(), Execution{Plan: inspection.Plan, Authorization: v2TestAuthorization(inspection.Plan)}); err == nil && outcome.Status == StatusReady {
			t.Fatal("the interrupted first installation completed")
		}
		store, err := NewPOSIXV2Store(configHome)
		if err != nil {
			t.Fatal(err)
		}
		if ledger, err := store.ReadLedger(); err != nil || ledger.Exists {
			t.Fatalf("the interruption followed the first ledger publication: %v", err)
		}
		current, err := store.ReadCurrentJournal()
		if err != nil {
			t.Fatal(err)
		}
		// A newer release, such as yard update --version, replaces the unfinished journal.
		options.Releases = ReleasePair{From: links.Active, Target: "1.1.0-bbbbbbbbbbbb"}
		options.RegistryPayload, options.ArtifactDigest = retiring, digestB
		options.Replacement = &JournalReplacement{Transaction: "tx-install", Fingerprint: current.Fingerprint, Reason: JournalReplacementNewerRelease}
		update, err := NewV2Transition(options)
		if err != nil {
			t.Fatal(err)
		}
		assertAbsentHistoryRefused(t, update, options.Releases.Target, "rerun the installer, or run yard migrate of the installed release")
	})
}

// assertAbsentHistoryRefused requires a read-only inspection whose blockers
// include the absent-history refusal with the given retry.
func assertAbsentHistoryRefused(t *testing.T, transition *V2Transition, target ReleaseID, retry string) {
	t.Helper()
	inspection, err := transition.Inspect(context.Background(), Goal{Target: target, Direction: DirectionActivateTarget})
	if err != nil {
		t.Fatalf("absent history is not a collected finding: %v", err)
	}
	// Released callers read the refusal over process protocol v1.
	if _, err := json.Marshal(ProcessResponse{SchemaVersion: ProcessProtocolSchemaV1, Inspection: &inspection}); err != nil {
		t.Fatalf("absent-history refusal is not a valid process response: %v", err)
	}
	for _, blocker := range inspection.Blockers {
		if blocker.Resource == "migration-history" && blocker.Code == CodeRecoveryAmbiguous && strings.Contains(blocker.Retry, retry) {
			return
		}
	}
	t.Fatalf("absent history admitted or not actionable: %+v", inspection.Blockers)
}

func TestRetiredRegistryRefusesHistoryBelowTheFloor(t *testing.T) {
	registry, digest, err := ParseRegistryV2(retiringRegistryPayload(t), BuiltinCapabilityCatalog())
	if err != nil {
		t.Fatal(err)
	}
	absent := absentProtectedSnapshot()
	if _, err := ParseMigrationLedger(absent, absent, registry, digest); !errors.Is(err, ErrMigrationLedgerAbsent) {
		t.Fatalf("absent history read as the floor: %v", err)
	}
	// An interrupted first 0.28-era transaction stops below the retired floor.
	below := BaselineLedgerV2(frozenV030Registry)
	for _, migration := range frozenV030Registry.Migrations[:2] {
		if below, err = below.Advance(frozenV030Registry, migration); err != nil {
			t.Fatal(err)
		}
	}
	payload, _, err := MarshalLedgerV2(below, frozenV030Registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseMigrationLedger(protectedSnapshotFromPayload(payload), absent, registry, digest); !errors.Is(err, ErrMigrationLedgerBelowFloor) {
		t.Fatalf("history below the floor was not refused for manual repair: %v", err)
	}
	// The same interrupted transaction at the floor still uses the retired
	// vocabulary: only a release that ships those migrations can finish it.
	atFloor := BaselineLedgerV2(frozenV030Registry)
	for _, migration := range frozenV030Registry.Migrations[:6] {
		if atFloor, err = atFloor.Advance(frozenV030Registry, migration); err != nil {
			t.Fatal(err)
		}
	}
	payload, _, err = MarshalLedgerV2(atFloor, frozenV030Registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseMigrationLedger(protectedSnapshotFromPayload(payload), absent, registry, digest); !errors.Is(err, ErrMigrationLedgerBelowFloor) {
		t.Fatalf("retired-vocabulary history at the floor was read by this release: %v", err)
	}
	floor, _, err := MarshalLedgerV2(BaselineLedgerV2(registry), registry)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := ParseMigrationLedger(protectedSnapshotFromPayload(floor), absent, registry, digest); err != nil || state.Ledger.Domains["power-metadata"].Epoch != 3 {
		t.Fatalf("floor history refused: %v", err)
	}
}

// The installer runs only the migrate step this classification names; every
// other state is the candidate's own refusal.
func TestRetiredHistoryOwnerTable(t *testing.T) {
	const candidate, installed, other = ReleaseID("1.1.0-bbbbbbbbbbbb"), ReleaseID("0.33.0-aaaaaaaaaaaa"), ReleaseID("0.34.0-cccccccccccc")
	previous, retained := installed, other
	journal := func(from, target ReleaseID, checkpoint JournalCheckpoint) *JournalRecord {
		return &JournalRecord{Goal: Goal{Target: target, Direction: DirectionActivateTarget},
			Releases: ReleasePair{From: from, Target: target}, Checkpoint: checkpoint}
	}
	for _, test := range []struct {
		name    string
		cause   error
		journal *JournalRecord
		links   ReleaseLinks
		ingress bool
		step    HistoryOwnerStep
		retry   string
	}{
		{name: "installed release never activated", cause: ErrMigrationLedgerAbsent, links: ReleaseLinks{Active: installed}, step: HistoryOwnerMigrate, retry: "yard migrate"},
		{name: "installed initial journal without history", cause: ErrMigrationLedgerAbsent, journal: journal(installed, installed, JournalAuthorized), links: ReleaseLinks{Active: installed}, step: HistoryOwnerMigrate, retry: "yard migrate"},
		{name: "installed initial journal below floor", cause: ErrMigrationLedgerBelowFloor, journal: journal(installed, installed, JournalAuthorized), links: ReleaseLinks{Active: installed}, step: HistoryOwnerMigrate, retry: "yard migrate"},
		{name: "interrupted update below floor", cause: ErrMigrationLedgerBelowFloor, journal: journal(installed, other, JournalAuthorized), links: ReleaseLinks{Active: installed}, retry: "yard update of the installed release", step: HistoryOwnerUpdate},
		{name: "below floor without journal", cause: ErrMigrationLedgerBelowFloor, links: ReleaseLinks{Active: installed}, retry: "complete the migration with a release"},
		{name: "completed install never checkpointed", cause: ErrMigrationLedgerBelowFloor, journal: journal(installed, installed, JournalComplete), links: ReleaseLinks{Active: installed}, step: HistoryOwnerMigrate, retry: "yard migrate"},
		{name: "completed update never checkpointed", cause: ErrMigrationLedgerBelowFloor, journal: journal(other, installed, JournalComplete), links: ReleaseLinks{Active: installed, Previous: &retained}, step: HistoryOwnerMigrate, retry: "yard migrate"},
		{name: "completed journal of another release", cause: ErrMigrationLedgerBelowFloor, journal: journal(installed, other, JournalComplete), links: ReleaseLinks{Active: installed}, retry: "complete the migration with a release"},
		{name: "completed journal lost its history", cause: ErrMigrationLedgerAbsent, journal: journal(installed, installed, JournalComplete), links: ReleaseLinks{Active: installed}, retry: "restore the missing protected files"},
		{name: "update activated before the crash", cause: ErrMigrationLedgerBelowFloor, journal: journal(other, installed, JournalAuthorized), links: ReleaseLinks{Active: installed}, retry: "complete the migration with a release"},
		{name: "retained previous", cause: ErrMigrationLedgerAbsent, links: ReleaseLinks{Active: installed, Previous: &previous}, retry: "restore the missing protected files"},
		{name: "candidate's own initial journal", cause: ErrMigrationLedgerAbsent, journal: journal(candidate, candidate, JournalAuthorized), links: ReleaseLinks{Active: candidate}, retry: "restore the missing protected files"},
		{name: "source ingress", cause: ErrMigrationLedgerAbsent, links: ReleaseLinks{Active: installed}, ingress: true, retry: "restore the missing protected files"},
	} {
		t.Run(test.name, func(t *testing.T) {
			step, blocker := RetiredHistoryOwner(test.cause, test.journal, test.links, candidate, test.ingress)
			if step != test.step || blocker.Code != CodeRecoveryAmbiguous || !strings.Contains(blocker.Retry, test.retry) {
				t.Fatalf("step %q, blocker %+v", step, blocker)
			}
		})
	}
}
