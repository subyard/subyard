package releasetransition

import (
	"bytes"
	"strings"
)

// RegisteredYardJournalBinding is read-only predecessor evidence for retained
// releases that own native migration steps. It grants no authority to change a
// release journal, advance a ledger or bless another yard.
type RegisteredYardJournalBinding struct {
	Resource string
	Snapshot ProtectedSnapshot
}

// CaptureRegisteredYardBinding requires the caller to hold Lock through its
// final comparison and destructive effect. It deliberately does not observe the
// old guest: a failed guest migration is one reason to recreate that guest.
func (store *POSIXV2Store) CaptureRegisteredYardBinding(resource string) (RegisteredYardJournalBinding, error) {
	result := RegisteredYardJournalBinding{Resource: resource}
	if !strings.HasPrefix(resource, "yard.") || len(resource) <= len("yard.") {
		return result, invalid("registered yard retirement resource is invalid")
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil || !snapshot.Exists {
		return result, err
	}
	journal, err := ParseJournal(snapshot.Payload)
	canonical, marshalErr := MarshalJournal(journal)
	if err != nil || marshalErr != nil || !bytes.Equal(canonical, snapshot.Payload) {
		return result, invalid("registered yard predecessor journal is invalid")
	}
	if err := store.validateCurrentSupersession(journal); err != nil {
		return result, err
	}
	if err := store.ValidateCurrentRecovery(journal); err != nil {
		return result, err
	}
	if journal.Checkpoint != JournalAuthorized && journal.Checkpoint != JournalMigrating && journal.Checkpoint != JournalComplete {
		for _, step := range journal.Steps {
			if step.Resource != resource {
				continue
			}
			if step.Checkpoint != StepVerified || step.Evidence == nil {
				return result, invalid("retired native migration is not verified")
			}
			for _, checkpoint := range []EvidenceCheckpoint{EvidenceCaptured, EvidenceApplied, EvidenceVerified} {
				saved, err := store.ReadCheckpointEvidence(journal.Transaction, step.ID, checkpoint)
				if err != nil || !saved.Exists {
					return result, invalid("retired native migration evidence is missing")
				}
				evidence, err := ParseEvidence(saved.Payload)
				canonical, marshalErr := MarshalEvidence(evidence)
				if err != nil || marshalErr != nil || !bytes.Equal(canonical, saved.Payload) || !postActivationEvidenceMatches(journal, step, checkpoint, evidence) || checkpoint == EvidenceVerified && !evidenceRecordsEqual(evidence, *step.Evidence) {
					return result, invalid("retired native migration evidence differs from its journal")
				}
			}
		}
	}
	result.Snapshot = snapshot
	return result, nil
}
