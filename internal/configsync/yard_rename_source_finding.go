package configsync

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

// SourceFinding records a renamed yard whose configuration source moved on
// after the commit point, so the rename could not move its subtree there.
// It is a yard check finding while the source still has the old subtree.
type SourceFinding struct {
	Old     string `json:"old"`
	New     string `json:"new"`
	Root    string `json:"root"`
	OldPath string `json:"oldPath"`
	NewPath string `json:"newPath"`
	Reason  string `json:"reason"`
	// DiscardedCache: the old name's cached settings were dropped for the
	// new name's copy; the source still has them.
	DiscardedCache bool `json:"discardedCache,omitempty"`
	// RecordedCommit is the source HEAD when the rename deferred its move.
	// A later commit that deletes the old subtree resolves the finding for
	// good, so a new yard that reuses the old name is not mistaken for it.
	RecordedCommit string `json:"recordedCommit,omitempty"`
}

func sourceFindingDirectory(configHome string) string {
	return filepath.Join(configHome, ".sync", "yard-rename-source")
}

// RecordYardRenameSourceFinding keeps a deferred source move of a renamed yard.
func RecordYardRenameSourceFinding(configHome, old, renamed string, deferred *SourceDeferred) error {
	finding := SourceFinding{Old: old, New: renamed, Root: deferred.Root, OldPath: deferred.OldPath, NewPath: deferred.NewPath, Reason: deferred.Reason.Error(), DiscardedCache: deferred.DiscardedCache}
	if head, err := gitOutput(deferred.Root, "rev-parse", "--verify", "-q", "HEAD"); err == nil && validGitOID(strings.TrimSpace(head)) {
		finding.RecordedCommit = strings.TrimSpace(head)
	}
	path := filepath.Join(sourceFindingDirectory(configHome), renamed+".json")
	var previous SourceFinding
	if payload, err := os.ReadFile(path); err == nil && json.Unmarshal(payload, &previous) == nil {
		// A resumed rename keeps what an earlier run discarded and the
		// commit the move was first deferred at.
		finding.DiscardedCache = finding.DiscardedCache || previous.DiscardedCache
		if previous.RecordedCommit != "" {
			finding.RecordedCommit = previous.RecordedCommit
		}
	}
	payload, err := json.Marshal(finding)
	if err != nil {
		return err
	}
	directory := sourceFindingDirectory(configHome)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	return safefs.WriteFile(path, append(payload, '\n'), safefs.Options{Mode: 0o600, ExactMode: true})
}

// YardRenameSourceFindings lists the recorded source moves the source still lacks: a
// record whose old subtree is gone from the source is resolved.
func YardRenameSourceFindings(configHome string) ([]SourceFinding, error) {
	entries, err := os.ReadDir(sourceFindingDirectory(configHome))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var findings []SourceFinding
	var problems []error
	for _, entry := range entries {
		payload, err := os.ReadFile(filepath.Join(sourceFindingDirectory(configHome), entry.Name()))
		if err != nil {
			problems = append(problems, err)
			continue
		}
		var finding SourceFinding
		if err := json.Unmarshal(payload, &finding); err != nil || !filepath.IsAbs(finding.Root) || !filepath.IsLocal(finding.OldPath) {
			problems = append(problems, errors.New("invalid yard rename source record "+entry.Name()))
			continue
		}
		if oldSubtreePresent(finding) {
			findings = append(findings, finding)
		}
	}
	slices.SortFunc(findings, func(a, b SourceFinding) int {
		if a.New < b.New {
			return -1
		}
		if a.New > b.New {
			return 1
		}
		return 0
	})
	return findings, errors.Join(problems...)
}

// oldSubtreePresent reports whether the source still has the old subtree in
// its working tree or in the HEAD commit a config sync applies, so an
// uncommitted move does not resolve the finding.
func oldSubtreePresent(finding SourceFinding) bool {
	if movedSinceRecorded(finding) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(finding.Root, filepath.FromSlash(finding.OldPath))); err == nil {
		return true
	}
	_, err := gitOutput(finding.Root, "cat-file", "-e", "HEAD:"+finding.OldPath)
	return err == nil
}

// movedSinceRecorded reports a source commit after the recorded one that
// has no old subtree: the operator moved it, and whatever has the old path
// since is a new yard.
func movedSinceRecorded(finding SourceFinding) bool {
	if !validGitOID(finding.RecordedCommit) {
		return false
	}
	touched, err := gitOutput(finding.Root, "rev-list", finding.RecordedCommit+"..HEAD", "--", finding.OldPath)
	if err != nil {
		return false
	}
	for _, commit := range strings.Fields(touched) {
		if _, err := gitOutput(finding.Root, "cat-file", "-e", commit+":"+finding.OldPath); err != nil {
			return true
		}
	}
	return false
}

// yardRenameSourceRefusals refuse a config sync while a renamed yard's
// source still has its old subtree: applying it would register the old
// yard again and drop the renamed yard's managed settings.
func yardRenameSourceRefusals(configHome string) error {
	findings, err := YardRenameSourceFindings(configHome)
	refusals := []error{err}
	for _, finding := range findings {
		refusals = append(refusals, fmt.Errorf("yard %s was renamed to %s, but configuration source %s still has %s; move it to %s there and commit it before yard config sync%s",
			finding.Old, finding.New, finding.Root, finding.OldPath, finding.NewPath, finding.discardedNote()))
	}
	return domain.CollectRefusals(refusals...)
}

func (finding SourceFinding) discardedNote() string {
	if !finding.DiscardedCache {
		return ""
	}
	return fmt.Sprintf("; the cached settings of yard %s were discarded for those of %s and are still in the source at %s", finding.Old, finding.New, finding.OldPath)
}

// Message describes the finding for yard check.
func (finding SourceFinding) Message() string {
	return fmt.Sprintf("yard %s was renamed to %s, but its configuration source changed meanwhile (%s) and still has %s%s", finding.Old, finding.New, finding.Reason, finding.OldPath, finding.discardedNote())
}
