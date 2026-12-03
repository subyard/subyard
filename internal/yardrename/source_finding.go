package yardrename

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/configsync"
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

func recordSourceFinding(plan Plan, deferred *configsync.SourceDeferred) error {
	finding := SourceFinding{Old: plan.Old, New: plan.New, Root: deferred.Root, OldPath: deferred.OldPath, NewPath: deferred.NewPath, Reason: deferred.Reason.Error()}
	payload, err := json.Marshal(finding)
	if err != nil {
		return err
	}
	directory := sourceFindingDirectory(plan.ConfigHome)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	return safefs.WriteFile(filepath.Join(directory, plan.New+".json"), append(payload, '\n'), safefs.Options{Mode: 0o600, ExactMode: true})
}

// SourceFindings lists the recorded source moves the source still lacks: a
// record whose old subtree is gone from the source is resolved.
func SourceFindings(configHome string) ([]SourceFinding, error) {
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
