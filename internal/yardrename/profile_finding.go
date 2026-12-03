package yardrename

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

// ProfileFinding records profile owner services a rename could not apply
// under a yard name, after its commit point or during rollback. The rename
// still finishes; yard check reports it until each profile is applied again.
type ProfileFinding struct {
	Yard     string   `json:"yard"`
	Profiles []string `json:"profiles"`
	Reason   string   `json:"reason"`
}

func profileFindingPath(configHome, yard string) string {
	return filepath.Join(configHome, ".sync", "yard-rename-profiles", yard+".json")
}

// applyProfilesOrRecord applies profile services under yard. A failure other
// than cancellation becomes a finding instead of holding the journal.
func (engine Engine) applyProfilesOrRecord(ctx context.Context, configHome, yard string, profiles []string) error {
	err := engine.ApplyProfiles(ctx, yard, profiles)
	if err == nil || ctx.Err() != nil {
		return err
	}
	payload, marshalErr := json.Marshal(ProfileFinding{Yard: yard, Profiles: slices.Clone(profiles), Reason: err.Error()})
	if marshalErr != nil {
		return marshalErr
	}
	path := profileFindingPath(configHome, yard)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return safefs.WriteFile(path, append(payload, '\n'), safefs.Options{Mode: 0o600, ExactMode: true})
}

// ProfileFindings lists the recorded profile findings by yard.
func ProfileFindings(configHome string) ([]ProfileFinding, error) {
	directory := filepath.Dir(profileFindingPath(configHome, "x"))
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var findings []ProfileFinding
	var problems []error
	for _, entry := range entries {
		payload, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			problems = append(problems, err)
			continue
		}
		var finding ProfileFinding
		if err := json.Unmarshal(payload, &finding); err != nil || !domain.SafeName(finding.Yard) || len(finding.Profiles) == 0 {
			problems = append(problems, errors.New("invalid yard rename profile record "+entry.Name()))
			continue
		}
		findings = append(findings, finding)
	}
	return findings, errors.Join(problems...)
}

// ResolveProfileFinding forgets one profile of a yard's finding once its
// owner service was applied again under that yard.
func ResolveProfileFinding(configHome, yard, profile string) error {
	if !domain.SafeName(yard) {
		return nil
	}
	path := profileFindingPath(configHome, yard)
	payload, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var finding ProfileFinding
	if err := json.Unmarshal(payload, &finding); err != nil {
		return os.Remove(path)
	}
	finding.Profiles = slices.DeleteFunc(finding.Profiles, func(name string) bool { return name == profile })
	if len(finding.Profiles) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	encoded, err := json.Marshal(finding)
	if err != nil {
		return err
	}
	return safefs.WriteFile(path, append(encoded, '\n'), safefs.Options{Mode: 0o600, ExactMode: true})
}
