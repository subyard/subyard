package config

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// checkEffective checks the settings of one yard against each other and
// completes values. Each stage skips only what needs an unknown setting and
// marks what it could not determine, so one refusal does not hide the others.
func (tracker *settingTracker) checkEffective(options LoadOptions, root, configDir, yard string, values environment, defaults, normalization settingLayerID) (domain.Context, []error) {
	known := tracker.known
	var refusals []error
	collect := func(err error) bool {
		refusals = append(refusals, refusalCauses(err)...)
		return err == nil
	}
	// Role checks use the fact of a nonempty explicit selection. Closure and
	// listener activation additionally require the selection and its metadata.
	profilesAvailable := known.profileSelectionAvailable()
	known.setAvailable(ProfileListSetting, profilesAvailable)
	levels := tracker.applyProfileLevels(yard, values)
	known.setAvailable("CODING_TOOL_INTEGRATIONS", tracker.checkIntegrations(values, collect))
	normalizeAgentPersistLinks(values, tracker, defaults)
	collect(checkProfileConstraints(configDir, yard, values, known.available, profilesAvailable))
	if profilesAvailable {
		collect(resolveLoadedEnvironmentProfiles(configDir, yard, values, tracker, levels))
	}
	ctx, err := contextFrom(root, yard, values, tracker, defaults, normalization)
	collect(err)
	collect(tracker.checkPorts(root, options, ctx, values))
	return ctx, refusals
}

// checkIntegrations resolves the requested integrations and reports whether the
// effective selection is known.
func (tracker *settingTracker) checkIntegrations(values environment, collect func(error) bool) bool {
	known := tracker.known
	roleKnown := known.available("ALLOWS_CODING_TOOLS")
	if roleKnown {
		collect(integrationRoleRefusal(values, tracker))
	}
	if !known.available("CODING_TOOL_INTEGRATIONS") {
		return false
	}
	requested := strings.Fields(values["CODING_TOOL_INTEGRATIONS"])
	requested = slices.DeleteFunc(requested, tracker.catalog.RetiredIntegration)
	if tracker.batch != nil || tracker.integrationsSaved() {
		// An unknown integration that a batch assignment requests is refused by
		// the batch; one from another saved source, such as a newer release, is
		// dropped as resolveLoadedIntegrations drops it.
		requested = slices.DeleteFunc(requested, func(id string) bool {
			return tracker.catalog.UnknownIntegration(values, id) && known.integrationMetadataKnown(values, id)
		})
	}
	complete, err := walkIntegrationDependencies(values, requested, nil, known)
	resolved := collect(err)
	resolved = collect(checkUnknownIntegrations(values, requested, tracker.catalog.RetiredIntegration, known.integrationMetadataKnown)) && resolved
	resolved = collect(checkRepeatedIntegrations(requested, func(id string) bool {
		return tracker.catalog.ShippedIntegration(id) && knownIntegration(values, id)
	})) && resolved
	if !complete || !resolved || !roleKnown {
		return false
	}
	_, err = resolveLoadedIntegrations(values, tracker)
	return collect(err)
}

// checkPorts applies the saved endpoints, derives the unset ports and checks
// every collision between known listeners.
func (tracker *settingTracker) checkPorts(root string, options LoadOptions, ctx domain.Context, values environment) error {
	known := tracker.known
	collisions := newPortCollisions()
	unchecked := func(string) bool { return false }
	var endpointErr error
	if known.available("ACCESS_KIND", "SUBYARD_HOME", "ENVIRONMENT_PROFILES") && filepath.IsAbs(ctx.Paths.DataHome) {
		unchecked, endpointErr = applySavedResourceEndpoints(root, options, ctx, values, tracker)
	}
	if ctx.AccessKind != domain.AccessRemote || !known.available("ACCESS_KIND") {
		for _, definition := range known.catalog.SettingCatalog() {
			if owner, profile := strings.CutPrefix(definition.Owner, "profile:"); profile && definition.HostListener && values[definition.Name] == "" &&
				(!known.available("ACCESS_KIND", "SUBYARD_HOME", "ENVIRONMENT_PROFILES") || known.unavailableProfiles[owner]) {
				known.setAvailable(definition.Name, false)
			}
		}
	}
	collisions.unchecked = func(name string) bool {
		definition, _ := known.catalog.LookupSetting(name)
		owner, profile := strings.CutPrefix(definition.Owner, "profile:")
		return unchecked(name) || !known.available(name) ||
			(strings.HasPrefix(definition.Owner, "integration:") && !known.available("CODING_TOOL_INTEGRATIONS")) ||
			(profile && (!known.available("ENVIRONMENT_PROFILES") || known.unavailableProfiles[owner]))
	}
	derivedErr := normalizeDerivedPortValues(values, tracker, func(name string) bool { return !unchecked(name) && known.available(name) })
	addDerivedPortCollisions(values, tracker, collisions)
	const web = "WEB_PREVIEW_HOST_PORT"
	var webErr error
	if known.available(web) && (values[web] != "" || known.available("SSH_PORT")) {
		webErr = normalizeWebPreviewPort(values, tracker, ctx.SSHPort, collisions)
	}
	return domain.CollectRefusals(append(collisions.refusals, endpointErr, derivedErr, webErr)...)
}
