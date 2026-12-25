package config

import (
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// EnvironmentProfileSelection preserves authored intent while Environment carries
// the effective set used by hooks, resources and project admission.
type EnvironmentProfileSelection struct {
	Requested  []string          `json:"requested"`
	Effective  []string          `json:"effective"`
	Present    bool              `json:"present"`
	Provenance SettingResolution `json:"provenance"`
	// Unknown lists requested profiles this release does not ship, such as
	// ones a newer release added. They stay requested and are never effective.
	// Diagnostics count them; the names are not rendered.
	Unknown []string `json:"-"`
	// Levels are the folded settings layers; Steps are their decisions by profile.
	Levels []ProfileLevel           `json:"-"`
	Steps  map[string][]ProfileStep `json:"-"`
}

func resolveEnvironmentProfiles(configDir, yard string, values map[string]string, catalog Catalog, levels []ProfileLevel, known *knownSettings) (EnvironmentProfileSelection, error) {
	var unknown []string
	selection, err := resolveEnvironmentProfilesWith(yard, catalog, levels, func(name string) (bool, error) {
		if UnknownProfile(configDir, catalog, name) {
			if !slices.Contains(unknown, name) {
				unknown = append(unknown, name)
			}
			return false, nil
		}
		eligible, _, err := EnvironmentProfileEligibility(configDir, yard, values, catalog, name)
		return eligible && (known == nil || known.profilePolicyAvailable(name)), err
	})
	selection.Unknown = unknown
	return selection, err
}

// UnknownProfile reports a well-formed profile name that this release neither
// ships, in its repository or the effective configuration directory, nor
// retired. Dropping it from a selection only removes what it would add: a
// present selection stays present, so no default profile replaces it.
func UnknownProfile(configDir string, catalog Catalog, name string) bool {
	if !domain.SafeName(name) || catalog.RetiredProfile(name) {
		return false
	}
	if _, err := profile.ResolvePackageInConfig(configDir, name); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if catalog.root != "" {
		if _, err := profile.ResolvePackage(catalog.root, name); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func resolveEnvironmentProfilesWith(yard string, catalog Catalog, levels []ProfileLevel, eligibleProfile func(string) (bool, error)) (EnvironmentProfileSelection, error) {
	fold := foldProfileLevels(yard, catalog.defaultProfiles(yard), levels)
	selection := EnvironmentProfileSelection{Requested: fold.requested(), Effective: []string{}, Present: fold.present,
		Levels: levels, Steps: fold.steps}
	// Every broken candidate package is reported, not only the first.
	var refusals []error
	for _, name := range fold.names {
		eligible, err := eligibleProfile(name)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		if eligible && !slices.Contains(selection.Effective, name) {
			selection.Effective = append(selection.Effective, name)
		}
	}
	return selection, domain.CollectRefusals(refusals...)
}

// ProfileRestriction is one reason why a profile cannot run in a yard.
type ProfileRestriction struct {
	Code string
	Text string
}

var (
	profileExclusiveRole  = ProfileRestriction{"exclusive-role", "This yard is reserved for another profile."}
	profileDedicatedRole  = ProfileRestriction{"dedicated-role-required", "This profile needs a yard of its own role."}
	profilePolicyDisabled = ProfileRestriction{"policy-disabled", "This yard's settings turn this profile off."}
	profileLifecycleOnly  = ProfileRestriction{"lifecycle-only", "This profile is managed only with the yard itself."}
)

// EnvironmentProfileEligibility is the decision of EnvironmentProfileRestrictions
// with the code of the first restriction, or "allowed".
func EnvironmentProfileEligibility(configDir, yard string, values map[string]string, catalog Catalog, name string) (bool, string, error) {
	restrictions, err := EnvironmentProfileRestrictions(configDir, yard, values, catalog, name)
	if err != nil {
		return false, "", err
	}
	if len(restrictions) != 0 {
		return false, restrictions[0].Code, nil
	}
	return true, "allowed", nil
}

// EnvironmentProfileRestrictions applies package policy and yard-role restrictions
// independently of authored selection, including descriptorless packages. It
// returns every restriction, in stable order.
func EnvironmentProfileRestrictions(configDir, yard string, values map[string]string, catalog Catalog, name string) ([]ProfileRestriction, error) {
	// This disabled profile can remain in authored selections after package removal.
	if catalog.RetiredProfile(name) {
		return []ProfileRestriction{profilePolicyDisabled}, nil
	}
	scope, err := ProfileProvisionScope(configDir, name)
	if err != nil {
		return nil, err
	}
	var restrictions []ProfileRestriction
	exclusive := values["EXCLUSIVE_ENVIRONMENT_PROFILE"]
	if exclusive != "" && exclusive != name {
		restrictions = append(restrictions, profileExclusiveRole)
	}
	if scope == "dedicated" && (exclusive != name || yard == "default") {
		restrictions = append(restrictions, profileDedicatedRole)
	}
	for _, definition := range catalog.Profiles() {
		if definition.Name != name {
			continue
		}
		if definition.Disabled {
			restrictions = append(restrictions, profilePolicyDisabled)
		}
		if definition.LifecycleOnly {
			restrictions = append(restrictions, profileLifecycleOnly)
		}
		for key, disabled := range definition.DisabledWhen {
			if actual, ok := values[key]; ok && actual == disabled && !slices.Contains(restrictions, profilePolicyDisabled) {
				restrictions = append(restrictions, profilePolicyDisabled)
			}
		}
	}
	return restrictions, nil
}

func resolveLoadedEnvironmentProfiles(configDir, yard string, values environment, tracker *settingTracker, levels []ProfileLevel) error {
	selection, err := resolveEnvironmentProfiles(configDir, yard, values, tracker.catalog, levels, tracker.known)
	assignments := tracker.assignments["ENVIRONMENT_PROFILES"]
	if len(assignments) != 0 {
		assignment := assignments[len(assignments)-1]
		layer := tracker.layers[assignment.Layer]
		selection.Provenance = SettingResolution{Scope: layer.Scope, Role: layer.Role, Path: assignment.Path,
			Line: assignment.Line, Value: assignment.Value, Status: "effective", Detail: assignment.Detail}
	}
	for _, name := range selection.Unknown {
		steps := selection.Steps[name]
		if step := steps[len(steps)-1]; step.Setting != "" {
			tracker.observeUnknownEntry(step.layer, step.Setting, step.Path, step.Line, UnknownProfileInput)
		}
	}
	tracker.environmentProfiles = selection
	values["ENVIRONMENT_PROFILES"] = strings.Join(selection.Effective, " ")
	// Hooks and child processes must not apply them to the effective set again.
	delete(values, ProfileAddSetting)
	delete(values, ProfileRemoveSetting)
	return err
}
