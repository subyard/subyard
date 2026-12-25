package releasetransition

import "errors"

const (
	legacyV1ImportMigration = "legacy-v1-import"
	sourceInstallMigration  = "source-install-v1"
)

type V2IngressOperationKind string

const (
	V2LegacyV1Import    V2IngressOperationKind = "legacy-v1-import"
	V2SourceImport      V2IngressOperationKind = "import"
	V2SourceEntrypoints V2IngressOperationKind = "entrypoints"
)

// ErrCompatibilityIngressUnavailable refuses retired ingress without inspecting its source files.
var ErrCompatibilityIngressUnavailable = errors.New("compatibility ingress operation is unavailable")

func ingressOperationIDs(kind V2IngressOperationKind) (migration, step, resource string) {
	switch kind {
	case V2LegacyV1Import:
		return legacyV1ImportMigration, "legacy-v1.import", "legacy-v1.journal"
	case V2SourceImport:
		return sourceInstallMigration, "source-install.import", "source-install.config"
	case V2SourceEntrypoints:
		return sourceInstallMigration, "source-install.entrypoints", "source-install.entrypoints"
	default:
		return "", "", ""
	}
}

func ingressOperationKindForIntent(intent PlannerStepIntent) (V2IngressOperationKind, bool) {
	for _, kind := range []V2IngressOperationKind{
		V2LegacyV1Import, V2SourceImport, V2SourceEntrypoints,
	} {
		migration, step, resource := ingressOperationIDs(kind)
		if intent.Migration == migration && intent.ID == step && intent.Resource == resource {
			return kind, true
		}
	}
	return "", false
}

// CheckIngressSupport rejects retired imports before invoking a retained owner
// or opening the journal for execution. Completed provenance remains readable.
func (journal JournalRecord) CheckIngressSupport() error {
	if journal.Checkpoint != JournalComplete {
		for _, step := range journal.Steps {
			intent := PlannerStepIntent{ID: step.ID, Migration: step.Migration, Resource: step.Resource}
			if kind, _ := ingressOperationKindForIntent(intent); kind == V2LegacyV1Import {
				return ErrCompatibilityIngressUnavailable
			}
		}
	}
	return nil
}
