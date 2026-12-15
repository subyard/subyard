package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/Subyard/Subyard/internal/observation"
)

// RenamedSettingsFile is the optional profile package declaration of settings
// that an earlier release named differently.
const RenamedSettingsFile = "renamed-settings.json"

// RenamedSetting is one profile-owned rename: a yard registration that still
// assigns From, as an earlier release wrote it, receives the same value as To.
type RenamedSetting struct {
	Profile string `json:"-"`
	From    string `json:"from"`
	To      string `json:"to"`
}

// LoadRenamedSettings reads every shipped profile's rename declaration in
// package order. Packages without one declare no renames.
func LoadRenamedSettings(root string) ([]RenamedSetting, error) {
	packages, err := Packages(root)
	if err != nil {
		return nil, err
	}
	result := []RenamedSetting{}
	from, to := map[string]bool{}, map[string]bool{}
	for _, pkg := range packages {
		source, err := packageSource(pkg.Root, RenamedSettingsFile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if source.Identity.Size > 64<<10 {
			return nil, errors.New("shipped declaration must be bounded")
		}
		content, err := source.Read()
		if err != nil {
			return nil, err
		}
		var declaration struct {
			SchemaVersion int              `json:"schema_version"`
			Settings      []RenamedSetting `json:"settings"`
		}
		if err := observation.ValidateJSON(content); err != nil {
			return nil, fmt.Errorf("profile %s renamed settings: %w", pkg.Name, err)
		}
		decoder := json.NewDecoder(bytes.NewReader(content))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&declaration); err != nil || decoder.Decode(new(any)) != io.EOF || declaration.SchemaVersion != 1 || len(declaration.Settings) == 0 {
			return nil, fmt.Errorf("profile %s has an invalid renamed settings declaration", pkg.Name)
		}
		for _, rename := range declaration.Settings {
			// One hop per name: a chain or a duplicate would make the copied value ambiguous.
			if !settingNamePattern.MatchString(rename.From) || !settingNamePattern.MatchString(rename.To) || rename.From == rename.To || from[rename.From] || from[rename.To] || to[rename.From] {
				return nil, fmt.Errorf("profile %s has an invalid rename of %s", pkg.Name, rename.From)
			}
			from[rename.From], to[rename.To] = true, true
			rename.Profile = pkg.Name
			result = append(result, rename)
		}
	}
	return result, nil
}
