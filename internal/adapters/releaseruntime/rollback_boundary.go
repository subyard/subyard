package releaseruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/blang/semver/v4"
)

// Read only manifest-bound bytes, rechecked through the pinned release root.
// Declarations never authorize cleanup or bypass any other compatibility check.
func declaredRollbackChanges(active, target *verifiedPublishedCandidate) ([]releasetransition.RollbackBoundary, error) {
	if active.candidate.release == target.candidate.release {
		return nil, nil
	}
	var declaration releasetransition.RollbackDeclaration
	_, err := declaredPredecessor(active, func(payload []byte) (releasetransition.Fingerprint, error) {
		var shape struct {
			Boundaries []json.RawMessage `json:"boundaries"`
		}
		if err := json.Unmarshal(payload, &shape); err != nil {
			return "", err
		}
		// Identical registries do not depend on older declarations' predecessor digests.
		if len(shape.Boundaries) == 0 {
			return "", nil
		}
		var err error
		declaration, err = releasetransition.ParseRollbackDeclaration(payload)
		return declaration.PredecessorRegistryDigest, err
	})
	if err != nil {
		return nil, err
	}
	if len(declaration.Boundaries) == 0 {
		return nil, nil
	}
	activeVersion, activeErr := candidateVersion(active)
	targetVersion, targetErr := candidateVersion(target)
	if targetErr != nil {
		for _, boundary := range declaration.Boundaries {
			if boundary.Component != "agents" {
				return nil, domain.CollectRefusals(activeErr, targetErr)
			}
		}
		return declaration.Boundaries, nil // Legacy identities cannot turn notices into refusals.
	}
	if activeErr == nil && !targetVersion.LT(activeVersion) {
		return nil, nil
	}
	var applicable []releasetransition.RollbackBoundary
	for _, boundary := range declaration.Boundaries {
		// A release declares boundaries only below itself, so a versioned target
		// at or below one is older than an unversioned active build too. Legacy
		// identities keep every agent notice, which never refuses.
		if !targetVersion.GT(semver.MustParse(boundary.ThroughVersion)) || activeErr != nil && boundary.Component == "agents" {
			applicable = append(applicable, boundary)
		}
	}
	return applicable, nil
}

func declaredRollbackBoundary(active, target *verifiedPublishedCandidate) (string, string, []releasetransition.RollbackBoundary, error) {
	boundaries, err := declaredRollbackChanges(active, target)
	retry := "keep the current release active and inspect its config/release-rollback.json for manual recovery"
	if err != nil {
		return "the active release's rollback boundaries cannot be verified", retry, nil, err
	}
	var findings []error
	var cleanup []releasetransition.RollbackBoundary
	for _, boundary := range boundaries {
		if boundary.Component == "agents" {
			cleanup = append(cleanup, boundary)
			continue
		}
		findings = append(findings, fmt.Errorf("declared rollback boundary for %s through %s: %s; next step: %s", boundary.Component, boundary.ThroughVersion, boundary.Reason, boundary.Recovery))
	}
	refusal := domain.CollectRefusals(findings...)
	if refusal == nil {
		return "", "", cleanup, nil
	}
	return refusal.Error(), retry, cleanup, refusal
}

// Protected recovery reads the journal's original source independently of the
// transition engine owner, even after the current link has switched to the older target. It does not reassess authorization.
func (runtime *Runtime) protectedAgentCleanup(ctx context.Context, root string, source releasetransition.ReleaseID, target candidateVerification) ([]releasetransition.RollbackBoundary, error) {
	active, err := runtime.verifyPublishedCandidate(ctx, publishedCandidate{release: source, root: filepath.Join(root, "releases", string(source))}, root, nil)
	if err != nil {
		return nil, err
	}
	defer active.Close()
	retained, err := runtime.verifyPublishedCandidateFiles(target.candidate, root, &target.digest, false)
	if err != nil {
		return nil, err
	}
	defer retained.Close()
	retained.version = target.version
	boundaries, err := declaredRollbackChanges(active, retained)
	if err != nil {
		return nil, err
	}
	var cleanup []releasetransition.RollbackBoundary
	for _, boundary := range boundaries {
		if boundary.Component == "agents" {
			cleanup = append(cleanup, boundary)
		}
	}
	return cleanup, nil
}

// boundaryInspectionRefusal names the declared agent boundaries when the
// retained release refuses to plan: a file it refuses at one of their paths is
// a possible cause. Provide the declared recovery alongside the target's diagnosis.
func boundaryInspectionRefusal(boundaries []releasetransition.RollbackBoundary) (string, string) {
	var causes, recoveries []string
	for _, boundary := range boundaries {
		causes = append(causes, boundary.Reason+" Paths: "+strings.Join(boundary.Files, ", "))
		recoveries = append(recoveries, boundary.Recovery)
	}
	return "declared rollback limitations: " + strings.Join(causes, "; "),
		"follow the declared recovery, then retry yard update --rollback: " + strings.Join(recoveries, " ")
}

// AgentCleanupConsequences projects accepted limitations into the existing plan
// consequences. It adds no cleanup action, authorization, or protocol family.
func (prepared Prepared) AgentCleanupConsequences() []string {
	var notes []string
	if prepared.AgentCleanupWarning != "" {
		notes = append(notes, prepared.AgentCleanupWarning)
	}
	for _, cleanup := range prepared.AgentCleanup {
		notes = append(notes, "Agent integration rollback limitation (manual cleanup; rollback proceeds): "+cleanup.Reason)
		for _, path := range cleanup.Files {
			notes = append(notes, "Affected yard path: "+path)
		}
		notes = append(notes, "Manual cleanup: "+cleanup.Recovery)
	}
	return notes
}

// retainedRollbackBoundary refuses an older target that a newer retained
// previous release declares unable to read its state. A rollback from that
// release leaves it as previous and its state in place, so its blocking
// boundaries still bind targets older than the active release. Its
// declaration may use components this release does not know; each blocks.
func (runtime *Runtime) retainedRollbackBoundary(root string, links runtimeLinkSnapshot, active, target *verifiedPublishedCandidate) (string, string, error) {
	if !links.previous.present {
		return "", "", nil
	}
	previous := releasetransition.ReleaseID(strings.TrimPrefix(links.previous.target, "releases/"))
	activeVersion, activeErr := candidateVersion(active)
	targetVersion, targetErr := candidateVersion(target)
	previousVersion, previousErr := releasetransition.ReleaseIDVersion(previous)
	if previous == active.candidate.release || previous == target.candidate.release ||
		activeErr != nil || targetErr != nil || previousErr != nil ||
		!previousVersion.GT(activeVersion) || !targetVersion.LT(activeVersion) {
		return "", "", nil
	}
	// An unverifiable retained release refuses every older target: the state
	// it wrote is unknown. Reinstalling it restores its declaration.
	unverified := fmt.Sprintf("keep the current release active, or reinstall the retained release with yard update --version %s and roll back again", previousVersion)
	retry := fmt.Sprintf("keep the current release active, or return to the retained release %s with yard update --rollback; its config/release-rollback.json names the manual recovery for older releases", previous)
	verified, err := runtime.verifyPublishedCandidateFiles(publishedCandidate{release: previous, root: filepath.Join(root, "releases", string(previous))}, root, nil, false)
	if err != nil {
		return "the retained newer release's rollback boundaries cannot be verified", unverified, err
	}
	defer verified.Close()
	var boundaries []releasetransition.RollbackBoundary
	if _, err := declaredPredecessor(verified, func(payload []byte) (releasetransition.Fingerprint, error) {
		var parseErr error
		boundaries, parseErr = releasetransition.ParseRetainedRollbackBoundaries(payload)
		return "", parseErr
	}); err != nil {
		return "the retained newer release's rollback boundaries cannot be verified", unverified, err
	}
	var findings []error
	for _, boundary := range boundaries {
		if !targetVersion.GT(semver.MustParse(boundary.ThroughVersion)) {
			findings = append(findings, fmt.Errorf("declared rollback boundary for %s through %s of retained release %s: %s; next step: %s",
				boundary.Component, boundary.ThroughVersion, previous, boundary.Reason, boundary.Recovery))
		}
	}
	if refusal := domain.CollectRefusals(findings...); refusal != nil {
		return refusal.Error(), retry, refusal
	}
	return "", "", nil
}
