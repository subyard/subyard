package configsync

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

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
}

func sourceFindingDirectory(configHome string) string {
	return filepath.Join(configHome, ".sync", "yard-rename-source")
}

// RecordYardRenameSourceFinding keeps a deferred source move of a renamed yard.
func RecordYardRenameSourceFinding(configHome, old, renamed string, deferred *SourceDeferred) error {
	finding := SourceFinding{Old: old, New: renamed, Root: deferred.Root, OldPath: deferred.OldPath, NewPath: deferred.NewPath, Reason: deferred.Reason.Error()}
	payload, err := json.Marshal(finding)
	if err != nil {
		return err
	}
	directory := sourceFindingDirectory(configHome)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	return safefs.WriteFile(filepath.Join(directory, renamed+".json"), append(payload, '\n'), safefs.Options{Mode: 0o600, ExactMode: true})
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
		if _, err := os.Lstat(filepath.Join(finding.Root, filepath.FromSlash(finding.OldPath))); err == nil {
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

// yardRenameSourceRefusals refuse a config sync while a renamed yard's
// source still has its old subtree: applying it would register the old
// yard again and drop the renamed yard's managed settings.
func yardRenameSourceRefusals(configHome string) error {
	findings, err := YardRenameSourceFindings(configHome)
	refusals := []error{err}
	for _, finding := range findings {
		refusals = append(refusals, fmt.Errorf("yard %s was renamed to %s, but configuration source %s still has %s; move it to %s there and commit it before yard config sync",
			finding.Old, finding.New, finding.Root, finding.OldPath, finding.NewPath))
	}
	return domain.CollectRefusals(refusals...)
}
