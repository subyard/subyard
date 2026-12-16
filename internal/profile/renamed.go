package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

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

// IntroducedSetting is one setting the profile's current preset assigns and an
// earlier release's preset did not: a yard registration that selects the
// profile and assigns Name in no settings layer receives the preset Value.
type IntroducedSetting struct {
	Profile, Name, Value string
}

// plainPresetAssignment is a preset line whose value needs no quoting, so the
// copied assignment is the same literal the preset holds.
var plainPresetAssignment = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*)=([A-Za-z0-9._:/@,+-]*)$`)

// LoadRenamedSettings reads every shipped profile's rename and introduction
// declarations in package order. Packages without one declare neither.
func LoadRenamedSettings(root string) ([]RenamedSetting, []IntroducedSetting, error) {
	packages, err := Packages(root)
	if err != nil {
		return nil, nil, err
	}
	result, introduced := []RenamedSetting{}, []IntroducedSetting{}
	from, to := map[string]bool{}, map[string]bool{}
	for _, pkg := range packages {
		source, err := packageSource(pkg.Root, RenamedSettingsFile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if source.Identity.Size > 64<<10 {
			return nil, nil, errors.New("shipped declaration must be bounded")
		}
		content, err := source.Read()
		if err != nil {
			return nil, nil, err
		}
		var declaration struct {
			SchemaVersion int              `json:"schema_version"`
			Settings      []RenamedSetting `json:"settings"`
			Introduced    []string         `json:"introduced"`
		}
		if err := observation.ValidateJSON(content); err != nil {
			return nil, nil, fmt.Errorf("profile %s renamed settings: %w", pkg.Name, err)
		}
		decoder := json.NewDecoder(bytes.NewReader(content))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&declaration); err != nil || decoder.Decode(new(any)) != io.EOF || declaration.SchemaVersion != 1 || len(declaration.Settings)+len(declaration.Introduced) == 0 {
			return nil, nil, fmt.Errorf("profile %s has an invalid renamed settings declaration", pkg.Name)
		}
		for _, rename := range declaration.Settings {
			// One hop per name: a chain or a duplicate would make the copied value ambiguous.
			if !settingNamePattern.MatchString(rename.From) || !settingNamePattern.MatchString(rename.To) || rename.From == rename.To || from[rename.From] || from[rename.To] || to[rename.From] {
				return nil, nil, fmt.Errorf("profile %s has an invalid rename of %s", pkg.Name, rename.From)
			}
			from[rename.From], to[rename.To] = true, true
			rename.Profile = pkg.Name
			result = append(result, rename)
		}
		if len(declaration.Introduced) == 0 {
			continue
		}
		preset := map[string]string{}
		if pkg.Preset != nil {
			content, err := pkg.Preset.Read()
			if err != nil {
				return nil, nil, err
			}
			for _, match := range plainPresetAssignment.FindAllStringSubmatch(string(content), -1) {
				preset[match[1]] = match[2]
			}
		}
		// Only the profile's own names: its declared settings and its resource endpoints.
		owned := map[string]bool{}
		if pkg.Descriptor != nil {
			content, err := pkg.Descriptor.Read()
			if err != nil {
				return nil, nil, err
			}
			var descriptor struct {
				Settings []struct {
					Name string `json:"name"`
				} `json:"settings"`
			}
			if err := json.Unmarshal(content, &descriptor); err != nil {
				return nil, nil, fmt.Errorf("profile %s descriptor: %w", pkg.Name, err)
			}
			for _, setting := range descriptor.Settings {
				owned[setting.Name] = true
			}
		}
		for _, resource := range pkg.Resources {
			id := strings.ToUpper(strings.TrimSuffix(filepath.Base(resource.Path), ".res"))
			for _, suffix := range []string{"_IPV4", "_INTERFACE", "_PORT"} {
				owned["RESOURCE_"+id+suffix] = true
			}
		}
		seen := map[string]bool{}
		for _, name := range declaration.Introduced {
			// The value comes from the current preset. A rename source or target is
			// refused below: a renamed name already gets the former value.
			value, assigned := preset[name]
			if !assigned || !owned[name] || seen[name] {
				return nil, nil, fmt.Errorf("profile %s has an invalid introduced setting %s", pkg.Name, name)
			}
			seen[name] = true
			introduced = append(introduced, IntroducedSetting{Profile: pkg.Name, Name: name, Value: value})
		}
	}
	for _, setting := range introduced {
		if from[setting.Name] || to[setting.Name] {
			return nil, nil, fmt.Errorf("profile %s has an invalid introduced setting %s", setting.Profile, setting.Name)
		}
	}
	return result, introduced, nil
}
