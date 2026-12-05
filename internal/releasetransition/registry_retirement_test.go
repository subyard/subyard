package releasetransition

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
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
	}{
		{"update", ReleaseLinks{Active: "0.32.0-cccccccccccc"}, ReleasePair{From: "0.32.0-cccccccccccc", Target: "1.0.0-aaaaaaaaaaaa"}},
		{"retained previous", ReleaseLinks{Active: "1.0.0-aaaaaaaaaaaa", Previous: &previous}, ReleasePair{From: "1.0.0-aaaaaaaaaaaa", Target: "1.0.0-aaaaaaaaaaaa"}},
		{"predecessor pair", ReleaseLinks{Active: "1.0.0-aaaaaaaaaaaa"}, ReleasePair{From: "1.0.0-aaaaaaaaaaaa", Previous: &previous, Target: "1.0.0-aaaaaaaaaaaa"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			links := test.links
			transition, err := NewV2Transition(retirementTransitionOptions(t, settingsV2Fixture(t, nil), retiring, &links, test.releases, "tx-refused"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := transition.Inspect(context.Background(), Goal{Target: test.releases.Target, Direction: DirectionActivateTarget}); !errors.Is(err, ErrMigrationLedgerAbsent) {
				t.Fatalf("absent history admitted: %v", err)
			}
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
		if _, err := transition.Inspect(context.Background(), Goal{Target: links.Active, Direction: DirectionActivateTarget}); !errors.Is(err, ErrMigrationLedgerAbsent) {
			t.Fatalf("lost history admitted after a completed install: %v", err)
		}
	})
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
	floor, _, err := MarshalLedgerV2(BaselineLedgerV2(registry), registry)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := ParseMigrationLedger(protectedSnapshotFromPayload(floor), absent, registry, digest); err != nil || state.Ledger.Domains["power-metadata"].Epoch != 3 {
		t.Fatalf("floor history refused: %v", err)
	}
}
