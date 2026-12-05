package releasetransition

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

// absentHistoryBlocker refuses absent history outside initial self-activation.
// An unfinished initial journal names the step that completes it.
func absentHistoryBlocker(journal *JournalRecord) *Blocker {
	blocker := ErrMigrationLedgerAbsent.(migrationBlockerError).Blocker
	if journal != nil && journal.Checkpoint != JournalComplete && journal.SourceIngress == nil &&
		initialReleasePair(journal.Releases) {
		blocker.Message = "the first installation of release " + string(journal.Releases.Target) +
			" was interrupted before it published its migration history"
		blocker.Retry = "rerun the installer, or run yard migrate of the installed release, then retry"
	}
	return &blocker
}
