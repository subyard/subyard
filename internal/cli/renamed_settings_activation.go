package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// renamedSettingsActivation copies a profile setting's former name into its
// current one, and adds a setting the profile's preset gained, in each local
// yard registration. Like the dead-settings owner it runs at every activation,
// so yards updated by a release without the copy are repaired too. The former
// assignment stays and an introduced name is one every supported rollback
// target reads, so it needs no rollback boundary.
type renamedSettingsActivation struct {
	cli                 *CLI
	home                string
	plan                config.RenamedSettingsPlan
	captured, converged bool
}

func (*renamedSettingsActivation) ID() string { return "renamed-settings" }

func (owner *renamedSettingsActivation) activationConfiguration() *CLI { return owner.cli }

func (owner *renamedSettingsActivation) Observe(_ context.Context, _ releasetransition.ReleasePair, _ releasetransition.ReleaseLinks) (releasetransition.V2ActivationObservation, error) {
	return owner.observe(nil)
}

func (owner *renamedSettingsActivation) ObserveProspective(_ context.Context, _ releasetransition.ReleasePair, _ releasetransition.ReleaseLinks, view releasetransition.V2SettingsSnapshotView) (releasetransition.V2ActivationObservation, error) {
	if view == nil {
		return owner.observe(nil)
	}
	yards, err := view.ListYards()
	if err != nil {
		return releasetransition.V2ActivationObservation{}, err
	}
	return owner.observe(&config.ProspectiveFiles{Root: owner.home, Yards: yards, ReadSnapshot: view.ReadSnapshot})
}

func (owner *renamedSettingsActivation) observe(files *config.ProspectiveFiles) (releasetransition.V2ActivationObservation, error) {
	plan, err := owner.cli.catalog.PlanRenamedSettings(owner.home, files)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, domain.CollectRefusals(err)
	}
	// Re-observation supplies fresh diagnostics, never fresh write authority.
	if !owner.captured {
		owner.plan = plan
		owner.captured = true
	}
	owner.converged = plan.Converged()
	var actual, desired []byte
	for _, file := range plan.Files {
		actual = fmt.Appendf(actual, "%d:%s%d:%s", len(file.Path), file.Path, len(file.Expected.Content), file.Expected.Content)
		desired = fmt.Appendf(desired, "%d:%s%d:%s", len(file.Path), file.Path, len(file.Desired), file.Desired)
	}
	binding, err := activationStageFingerprint(plan)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, err
	}
	observation := releasetransition.V2ActivationObservation{Actual: releasetransition.Fingerprint(fmt.Sprintf("%x", sha256.Sum256(actual))), Desired: releasetransition.Fingerprint(fmt.Sprintf("%x", sha256.Sum256(desired))), Binding: binding, Converged: owner.converged}
	for _, assignment := range plan.Renamed {
		summary := fmt.Sprintf("%s:%d: %s is now %s; update copies its value", filepath.Base(assignment.Path), assignment.Line, assignment.From, assignment.To)
		observation.Consequences = append(observation.Consequences, boundedStepFact(assignment.String(), summary, assignment))
	}
	for _, assignment := range plan.Introduced {
		summary := fmt.Sprintf("%s: profile %s now presets %s; update adds it", filepath.Base(assignment.Path), assignment.Profile, assignment.Name)
		observation.Consequences = append(observation.Consequences, boundedStepFact(assignment.String(), summary, assignment))
	}
	return observation, nil
}

func (owner *renamedSettingsActivation) Reconcile(_ context.Context, _ releasetransition.ReleaseLinks) error {
	if owner.converged {
		return nil
	}
	if !owner.captured || owner.plan.Converged() {
		return config.ErrPersistentTargetStale
	}
	if err := owner.plan.Apply(owner.home); err != nil {
		return err
	}
	owner.converged = true
	for _, assignment := range owner.plan.Renamed {
		fmt.Fprintf(owner.cli.options.Stdout, "%s:%d: copied %s to %s; %s stays for rollback\n", assignment.Path, assignment.Line, assignment.From, assignment.To, assignment.From)
	}
	for _, assignment := range owner.plan.Introduced {
		fmt.Fprintf(owner.cli.options.Stdout, "%s: added %s=%s from the %s preset\n", assignment.Path, assignment.Name, assignment.Value, assignment.Profile)
	}
	return nil
}

func (owner *renamedSettingsActivation) PrepareActivationRecovery(ctx context.Context, releases releasetransition.ReleasePair, links releasetransition.ReleaseLinks) (releasetransition.Fingerprint, error) {
	owner.captured = false
	observation, err := owner.Observe(ctx, releases, links)
	return observation.Binding, err
}
