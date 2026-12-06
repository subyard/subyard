package releasetransition

import "errors"

// initialLedgerAdmitted admits absent migration history under a retired floor
// only for the initial self-activation of a fresh installation: the active
// release activates itself with no predecessor, source ingress or replacement.
// Its first ledger step publishes the floor-based ledger from absence. A retry
// of that unfinished initial journal is admitted too. Every other absence,
// including a completed journal whose history was lost, needs manual repair.
func (transition *V2Transition) initialLedgerAdmitted(observation v2Observation) bool {
	options := transition.options
	if options.Direction != DirectionActivateTarget || observation.goal.Direction != DirectionActivateTarget ||
		options.SourceIngress != nil || options.Replacement != nil || options.MigrationOwnerReplacement != nil ||
		observation.replacement != nil || !initialReleasePair(options.Releases) ||
		observation.links.Active != observation.goal.Target || observation.links.Previous != nil {
		return false
	}
	journal := observation.journal
	if journal == nil {
		return !observation.journalSnapshot.Exists
	}
	if journal.Checkpoint == JournalComplete || journal.SourceIngress != nil ||
		!initialReleasePair(journal.Releases) || journal.Goal != observation.goal {
		return false
	}
	// The unfinished initial journal still owes its first ledger publication.
	absent := absentProtectedSnapshot().Fingerprint
	for _, step := range journal.Steps {
		if step.ID == step.Migration+".ledger" && step.Expected == absent && step.Checkpoint != StepVerified {
			return true
		}
	}
	return len(journal.Steps) == 0
}

func initialReleasePair(pair ReleasePair) bool {
	return pair.From == pair.Target && pair.Previous == nil
}

// HistoryOwnerStep names the installed release's command that owns history a
// retiring candidate cannot read: migrate finishes that release's own first
// installation; update finishes its interrupted update. Empty names none.
type HistoryOwnerStep string

const (
	HistoryOwnerMigrate HistoryOwnerStep = "migrate"
	HistoryOwnerUpdate  HistoryOwnerStep = "update"
)

// RetiredHistoryOwner classifies history that is absent or below the retired
// floor (cause) for a forward goal of candidate. The installer runs only the
// migrate step it names; every other state is the returned blocker. Callers
// first admit the candidate's own initial self-activation.
func RetiredHistoryOwner(cause error, journal *JournalRecord, links ReleaseLinks, candidate ReleaseID, ingress bool) (HistoryOwnerStep, Blocker) {
	var refusal migrationBlockerError
	if !errors.As(cause, &refusal) {
		refusal = ErrMigrationLedgerAbsent.(migrationBlockerError)
	}
	blocker := refusal.Blocker
	installed := links.Active != candidate && links.Previous == nil && !ingress
	switch {
	case links.Active != candidate && !ingress && journal != nil && journal.Checkpoint == JournalComplete &&
		journal.SourceIngress == nil && journal.Goal.Target == links.Active && errors.Is(cause, ErrMigrationLedgerBelowFloor):
		// Completed history the active release never compacted into a checkpoint
		// is still that release's to convert.
		return HistoryOwnerMigrate, ownerBlocker(blocker, links.Active, HistoryOwnerMigrate)
	case !installed:
		return "", blocker
	case journal == nil:
		// A published release that never activated itself owns its first history.
		if errors.Is(cause, ErrMigrationLedgerAbsent) {
			return HistoryOwnerMigrate, ownerBlocker(blocker, links.Active, HistoryOwnerMigrate)
		}
	case journal.Checkpoint == JournalComplete || journal.SourceIngress != nil:
		// Completed history that was lost is restored, never rebuilt.
	case initialReleasePair(journal.Releases) && journal.Releases.Target == links.Active:
		return HistoryOwnerMigrate, ownerBlocker(blocker, links.Active, HistoryOwnerMigrate)
	case journal.Goal.Direction == DirectionActivateTarget && journal.Releases.From == links.Active:
		return HistoryOwnerUpdate, ownerBlocker(blocker, links.Active, HistoryOwnerUpdate)
	}
	return "", blocker
}

func ownerBlocker(blocker Blocker, installed ReleaseID, step HistoryOwnerStep) Blocker {
	blocker.Message = "release " + string(installed) + " has not finished its own migration history, which this release cannot read"
	blocker.Retry = "rerun the installer, or run yard migrate of the installed release, then retry"
	if step == HistoryOwnerUpdate {
		blocker.Retry = "finish the interrupted update with yard update of the installed release, then retry"
	}
	return blocker
}

// InspectRetiredHistoryOwner is the read-only installer query: the owner step
// of the protected history under configHome for candidate's registry.
func InspectRetiredHistoryOwner(configHome string, registryPayload []byte, links ReleaseLinks, candidate ReleaseID) (HistoryOwnerStep, error) {
	registry, digest, err := ParseRegistryV2(registryPayload, BuiltinCapabilityCatalog())
	if err != nil {
		return "", err
	}
	store, err := NewPOSIXV2Store(configHome)
	if err != nil {
		return "", err
	}
	_, cause := store.ReadMigrationLedger(registry, digest)
	if !errors.Is(cause, ErrMigrationLedgerAbsent) && !errors.Is(cause, ErrMigrationLedgerBelowFloor) {
		return "", nil
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil {
		return "", err
	}
	var journal *JournalRecord
	if snapshot.Exists {
		parsed, err := ParseJournal(snapshot.Payload)
		if err != nil {
			return "", nil
		}
		journal = &parsed
	}
	step, _ := RetiredHistoryOwner(cause, journal, links, candidate, false)
	return step, nil
}
