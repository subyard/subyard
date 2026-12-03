package yardrename

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

// NetworkFinding records a renamed yard whose network policy named both its
// old and new name after the commit point, so the rename left the policy
// unchanged. Yard check reports it until a network command sees a policy
// that no longer names the old yard.
type NetworkFinding struct {
	Old    string `json:"old"`
	New    string `json:"new"`
	Reason string `json:"reason"`
}

func networkFindingPath(configHome, yard string) string {
	return filepath.Join(configHome, ".sync", "yard-rename-network", yard+".json")
}

func recordNetworkFinding(configHome, old, renamed string, reason error) error {
	payload, err := json.Marshal(NetworkFinding{Old: old, New: renamed, Reason: reason.Error()})
	if err != nil {
		return err
	}
	path := networkFindingPath(configHome, renamed)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return safefs.WriteFile(path, append(payload, '\n'), safefs.Options{Mode: 0o600, ExactMode: true})
}

// NetworkFindings lists the recorded network policy findings.
func NetworkFindings(configHome string) ([]NetworkFinding, error) {
	directory := filepath.Dir(networkFindingPath(configHome, "x"))
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var findings []NetworkFinding
	var problems []error
	for _, entry := range entries {
		payload, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			problems = append(problems, err)
			continue
		}
		var finding NetworkFinding
		if err := json.Unmarshal(payload, &finding); err != nil || !domain.SafeName(finding.Old) || !domain.SafeName(finding.New) ||
			entry.Name() != finding.New+".json" {
			problems = append(problems, errors.New("invalid yard rename network record "+entry.Name()))
			continue
		}
		findings = append(findings, finding)
	}
	return findings, errors.Join(problems...)
}

// ResolveNetworkFindings forgets the findings whose old yard the network
// policy no longer names.
func ResolveNetworkFindings(configHome string, mentions func(string) bool) error {
	findings, err := NetworkFindings(configHome)
	var problems []error
	for _, finding := range findings {
		if mentions(finding.Old) {
			continue
		}
		if err := os.Remove(networkFindingPath(configHome, finding.New)); err != nil && !errors.Is(err, os.ErrNotExist) {
			problems = append(problems, err)
		}
	}
	return errors.Join(append([]error{err}, problems...)...)
}
