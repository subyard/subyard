package releaseruntime

import (
	"fmt"
	"slices"
	"strings"

	"github.com/blang/semver/v4"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

type rollbackConfigDetails string

func (detail rollbackConfigDetails) Error() string { return string(detail) }

func rollbackInspectionCommand(direction releasetransition.Direction, version string, fresh bool) string {
	switch {
	case !fresh:
		return "yard update --check"
	case direction == releasetransition.DirectionActivatePrevious:
		return "yard update --rollback"
	default:
		return "yard update --version " + version
	}
}

func (runtime *Runtime) inspectConfigRollback(target *verifiedPublishedCandidate, request releasetransition.ProcessRequest, version semver.Version, command string, fresh bool) (messages []string, details []error) {
	if config.RollbackIgnoresUnknownSettings(version) {
		return nil, nil
	}
	names, err := config.YardNames(request.ConfigHome)
	if err != nil {
		messages = append(messages, "cannot safely list yards for rollback configuration inspection")
	}
	current, err := config.LoadCatalog(runtime.config.RepositoryRoot)
	if err != nil {
		messages = append(messages, "cannot safely read the current catalog for rollback configuration inspection")
	}
	load := runtime.rollbackYardLoader(request.ConfigHome)
	profiles := current.Profiles()
	seen := map[string]bool{}
	for _, yard := range names {
		loaded, err := load(pinnedReleaseRoot(target), yard)
		if err != nil {
			messages = append(messages, fmt.Sprintf("yard %s: release %s cannot read the yard settings", yard, target.candidate.release))
			details = append(details, fmt.Errorf("yard %s: %w", yard, err))
			continue
		}
		yardCommands := fresh && loaded.Context.AccessKind == domain.AccessLocal
		for _, assignment := range loaded.RollbackAssignments(version) {
			label := assignment.Name
			action := assignment.Removal(current, yardCommands)
			switch assignment.Unknown {
			case config.UnknownProfileInput:
				if index := slices.IndexFunc(profiles, func(definition profile.Definition) bool { return definition.Name == assignment.Item }); index >= 0 {
					label += " selects profile " + assignment.Item
					if yardCommands && assignment.Scope == "yard" && profiles[index].OwnerService != "" {
						action = "yard -Y " + yard + " profile disable " + assignment.Item
					}
				}
			case config.UnknownIntegrationInput:
				if current.ShippedIntegration(assignment.Item) {
					label += " selects integration " + assignment.Item
				}
			}
			key := fmt.Sprintf("%s:%d:%s", assignment.Path, assignment.Line, label)
			if seen[key] {
				continue
			}
			seen[key] = true
			if !strings.HasPrefix(action, "yard ") {
				details = append(details, fmt.Errorf("yard %s: %s: %s", yard, label, action))
				action = fmt.Sprintf("edit the %s settings at line %d (see stderr of %s)", assignment.Scope, assignment.Line, command)
			}
			messages = append(messages, fmt.Sprintf("yard %s: incompatible %s: %s", yard, label, action))
		}
	}
	return messages, details
}
