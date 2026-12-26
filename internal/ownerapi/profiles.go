package ownerapi

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/shelladapter"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

type ProfileSelection struct {
	Value      string              `json:"value"`
	Requested  []string            `json:"requested"`
	Effective  []string            `json:"effective"`
	Present    bool                `json:"present"`
	Provenance []SettingProvenance `json:"provenance"`
}

type Profile struct {
	Name              string   `json:"name"`
	HasYardPreset     bool     `json:"hasYardPreset"`
	DescriptorVersion *int     `json:"descriptorVersion,omitempty"`
	Selected          bool     `json:"selected"`
	Requested         bool     `json:"requested"`
	Effective         bool     `json:"effective"`
	Reason            string   `json:"reason"`
	SourceGroup       string   `json:"sourceGroup"`
	Provisionable     bool     `json:"provisionable"`
	ProvisionScope    string   `json:"provisionScope"`
	Eligible          bool     `json:"eligible"`
	Eligibility       string   `json:"eligibility"`
	Convergence       string   `json:"convergence"`
	Diagnostic        string   `json:"diagnostic,omitempty"`
	Resources         []string `json:"resources"`
	// Provenance lists each settings level's decision; the last one is effective.
	Provenance []ProfileDecision `json:"provenance,omitempty"`
	Setup      *ProfileSetup     `json:"setup,omitempty"`
}

// ProfileSetup is what a client asks for to connect a profile. The profile's
// credential is not a field: it goes over protected input.
type ProfileSetup struct {
	Title        string          `json:"title"`
	Instructions []string        `json:"instructions"`
	Fields       []profile.Field `json:"fields"`
}

// ProfileDecision is one level's decision about a profile, without its path.
type ProfileDecision struct {
	Action config.ProfileAction `json:"action"`
	Scope  config.SettingScope  `json:"scope,omitempty"`
	Role   string               `json:"role,omitempty"`
}

// ProvisionPending reports a selected profile whose owning provision check
// observed changes: it has no successful provision for the installed release.
func (entry Profile) ProvisionPending() bool {
	return entry.Selected && entry.Eligible && entry.Provisionable && entry.Convergence == "changes-required"
}

type ProfileList struct {
	SchemaVersion int              `json:"schemaVersion"`
	YardName      string           `json:"yardName"`
	Selection     ProfileSelection `json:"selection"`
	Profiles      []Profile        `json:"profiles"`
}

func (service Service) ProfileList(ctx context.Context) (ProfileList, error) {
	loaded := service.Loaded
	result := ProfileList{SchemaVersion: 1, YardName: loaded.Context.YardName,
		Selection: ProfileSelection{Value: strings.Join(loaded.EnvironmentProfiles.Requested, " "),
			Requested: slices.Clone(loaded.EnvironmentProfiles.Requested), Effective: slices.Clone(loaded.EnvironmentProfiles.Effective),
			Provenance: settingProvenance(loaded.Settings["ENVIRONMENT_PROFILES"], false)},
		Profiles: []Profile{}}
	packages, err := profile.Packages(service.RepositoryRoot)
	if err != nil {
		return result, &Error{Code: codeProfileCatalogInvalid, Message: "shipped profile catalog is invalid"}
	}
	declarations := loaded.Catalog.Profiles()
	selection, explicit := loaded.Environment["ENVIRONMENT_PROFILES"], loaded.EnvironmentProfiles.Present
	result.Selection.Present = explicit
	_, _, sourceGroup := config.ComponentSelectionSource(loaded.Settings["ENVIRONMENT_PROFILES"])
	for _, pkg := range packages {
		name := pkg.Name
		provisionable := pkg.Provision != nil
		if provisionable {
			if err := pkg.CheckProvisionHook(); err != nil {
				return result, &Error{Code: codeProfileCatalogInvalid, Message: "shipped provision catalog is invalid"}
			}
		}
		scope, err := config.ProfileProvisionScope(loaded.Context.Paths.ConfigDir, name)
		if err != nil {
			return result, &Error{Code: codeProfileCatalogInvalid, Message: "shipped provision scope is invalid"}
		}
		entry := Profile{Name: name, Provisionable: provisionable, ProvisionScope: scope,
			Selected: slices.Contains(strings.Fields(selection), name), Eligible: true,
			Eligibility: "allowed", Convergence: "not-applicable", Resources: []string{}}
		entry.HasYardPreset = pkg.Preset != nil
		for _, declaration := range declarations {
			if declaration.Name == name {
				version := declaration.SchemaVersion
				entry.DescriptorVersion = &version
				if declaration.Setup != nil && declaration.OwnerService != "" {
					entry.Setup = &ProfileSetup{declaration.Setup.Title, declaration.Setup.Instructions, declaration.Setup.Fields}
				}
			}
		}
		entry.Eligible, entry.Eligibility, err = config.EnvironmentProfileEligibility(loaded.Context.Paths.ConfigDir, loaded.Context.YardName, loaded.Environment, loaded.Catalog, name)
		if err != nil {
			return result, &Error{Code: codeProfileCatalogInvalid, Message: "shipped profile eligibility is invalid"}
		}
		entry.Requested = slices.Contains(loaded.EnvironmentProfiles.Requested, name)
		entry.Effective = entry.Selected && entry.Eligible
		var last config.ProfileStep
		for _, step := range loaded.EnvironmentProfiles.Steps[name] {
			last = step
			entry.Provenance = append(entry.Provenance, ProfileDecision{Action: step.Action, Scope: step.Scope, Role: step.Role})
		}
		explicit, sourceGroup := explicit, sourceGroup
		if last.Action != "" {
			explicit, sourceGroup = last.Action != config.ProfileDefault, config.ProfileSourceGroup(last)
		}
		entry.SourceGroup = sourceGroup
		switch {
		case entry.Eligibility == "policy-disabled":
			entry.Reason = "policy-disabled"
		case !entry.Eligible:
			entry.Reason = "role-restricted"
		case entry.Requested && !entry.Selected:
			entry.Reason = "policy-disabled"
		case entry.Selected && !explicit:
			entry.Reason = "declared-default"
		case entry.Selected && sourceGroup == "shipped defaults":
			entry.Reason = "inherited-default"
		case entry.Selected && sourceGroup == "Git settings":
			entry.Reason = "Git-fallback"
		case entry.Selected:
			entry.Reason = "explicit-selection"
		case last.Action == config.ProfileRemoved:
			entry.Reason = "excluded-by-removal"
		case !explicit:
			entry.Reason = "selection-absent"
		default:
			entry.Reason = "excluded-by-replace-list"
		}
		for _, resource := range service.Resources.Definitions() {
			if resource.Profile == name {
				entry.Resources = append(entry.Resources, resource.Command)
			}
		}
		sort.Strings(entry.Resources)
		if entry.Provisionable {
			entry.Convergence = "unknown"
			entry.Diagnostic = "not-selected"
			if !entry.Eligible {
				entry.Diagnostic = "role-restricted"
			} else if entry.Selected {
				entry.Diagnostic = "yard-unavailable"
			}
		}
		result.Profiles = append(result.Profiles, entry)
	}
	// Inspect power once. A read never starts a stopped yard or runs apply hooks.
	needsCheck := slices.ContainsFunc(result.Profiles, func(entry Profile) bool { return entry.Selected && entry.Eligible && entry.Provisionable })
	if !needsCheck {
		return result, nil
	}
	incus := service.Instances
	instance, err := incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil || !strings.EqualFold(instance.Status, "running") {
		if err == nil {
			for index := range result.Profiles {
				entry := &result.Profiles[index]
				if entry.Selected && entry.Eligible && entry.Provisionable {
					entry.Diagnostic = "yard-not-running"
				}
			}
		}
		return result, ctx.Err()
	}
	check := service.ProfileCheck()
	if check.Runner == nil {
		return result, nil
	}
	runner := check.Runner
	for index := range result.Profiles {
		entry := &result.Profiles[index]
		if !entry.Selected || !entry.Eligible || !entry.Provisionable {
			continue
		}
		entry.Diagnostic = "check-unavailable"
		pkg, err := profile.ResolvePackage(service.RepositoryRoot, entry.Name)
		if err != nil {
			continue
		}
		binding, err := config.ProfileProvisionBinding(pkg, loaded.Environment)
		if err != nil {
			continue
		}
		checked, output, err := runner.Run(ctx, domain.AdapterRequest{
			Schema: shelladapter.ProtocolSchema, OperationID: service.OperationID,
			Adapter: "provision", Action: "profile-check", Arguments: []string{"--check", entry.Name},
			Context: maps.Clone(check.Context),
			Input:   map[string]any{"profileBinding": binding},
		}, nil)
		if err != nil || checked.Status != "ok" {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			continue
		}
		switch strings.TrimSpace(output) {
		case "converged":
			entry.Convergence = "current"
			entry.Diagnostic = ""
		case "changed":
			entry.Convergence = "changes-required"
			entry.Diagnostic = ""
		}
	}
	return result, nil
}
