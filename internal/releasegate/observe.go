package releasegate

import (
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// Observe classifies a refused gate. It succeeds only when every cause is
// attributed to yards and the completed history is clean. yardOwners are the
// activation owners whose state is per yard.
func Observe(outcome *releasetransition.Outcome, inspection *releasetransition.Inspection, yardOwners []string, historyClean func(releasetransition.Outcome) bool) (Gate, bool) {
	gate := Gate{Yards: map[string]*YardState{}}
	if outcome == nil || inspection == nil || inspection.Outcome != outcome || inspection.Resume != nil ||
		outcome.ReachedGoal || outcome.Active == "" || outcome.Active != outcome.Target {
		return gate, false
	}
	migrationRequired := outcome.Status == releasetransition.StatusMigrationRequired &&
		outcome.Code == releasetransition.CodeTransitionRequired && outcome.Transaction == nil
	operatorAction := outcome.Status == releasetransition.StatusOperatorActionRequired &&
		outcome.Code == releasetransition.CodeDependencyUnavailable
	if !migrationRequired && !operatorAction {
		return gate, false
	}
	type attributed struct{ kind, yard string }
	attribution := map[string][]attributed{}
	drift := map[string]bool{}
	for _, decision := range inspection.Decisions {
		switch {
		case decision.Scope == releasetransition.YardAttributionScope:
			owner, ok := activationOwner(decision.Resource)
			kind, yard, found := strings.Cut(decision.Result, " ")
			if !ok || !found || decision.Decision != releasetransition.DecisionPreserve || !domain.SafeName(yard) ||
				!slices.Contains([]string{releasetransition.YardFindingDrift, releasetransition.YardFindingFailed,
					releasetransition.YardFindingPending, releasetransition.YardFindingConfig, releasetransition.YardFindingUnreachable}, kind) {
				return gate, false
			}
			attribution[owner] = append(attribution[owner], attributed{kind, yard})
		case decision.Decision == releasetransition.DecisionPreserve:
		case decision.Decision == releasetransition.DecisionCanonicalize && decision.Scope == "activation":
			owner, ok := activationOwner(decision.Resource)
			if !ok {
				return gate, false
			}
			drift[owner] = true
		default:
			return gate, false
		}
	}
	if migrationRequired && len(drift) == 0 || operatorAction && len(inspection.Blockers) == 0 {
		return gate, false
	}
	owned := func(owner string, kinds ...string) bool {
		matched := false
		for _, item := range attribution[owner] {
			if !slices.Contains(yardOwners, owner) && item.kind != releasetransition.YardFindingConfig {
				return false // host owners are never one yard's, except a yard's invalid config
			}
			matched = matched || slices.Contains(kinds, item.kind)
		}
		return matched
	}
	for owner := range drift {
		if !owned(owner, releasetransition.YardFindingDrift) {
			return gate, false
		}
	}
	for _, blocker := range inspection.Blockers {
		if blocker.Code != releasetransition.CodeDependencyUnavailable {
			return gate, false
		}
		if owner, ok := activationOwner(strings.TrimSuffix(blocker.Resource, ".pending-configuration")); ok && strings.HasSuffix(blocker.Resource, ".pending-configuration") {
			if !owned(owner, releasetransition.YardFindingPending) {
				return gate, false
			}
			continue
		}
		owner, ok := activationOwner(blocker.Resource)
		if !ok || !owned(owner, releasetransition.YardFindingFailed, releasetransition.YardFindingConfig, releasetransition.YardFindingUnreachable) {
			return gate, false
		}
	}
	if !historyClean(*outcome) {
		return gate, false
	}
	for _, items := range attribution {
		for _, item := range items {
			state := gate.Yards[item.yard]
			if state == nil {
				state = &YardState{}
				gate.Yards[item.yard] = state
				gate.Order = append(gate.Order, item.yard)
			}
			switch item.kind {
			case releasetransition.YardFindingDrift:
				state.Drift = true
			case releasetransition.YardFindingFailed:
				state.Failed = true
			case releasetransition.YardFindingUnreachable:
				state.Unreachable = true
			case releasetransition.YardFindingPending:
				state.Pending = true
			case releasetransition.YardFindingConfig:
				state.Config = true
				gate.EveryYard = gate.EveryYard || item.yard == "default"
			}
		}
	}
	slices.Sort(gate.Order)
	if index := slices.Index(gate.Order, "default"); index > 0 {
		gate.Order = append([]string{"default"}, slices.Delete(gate.Order, index, index+1)...)
	}
	// An aggregate blocker joins its yards' findings; each yard shows its own
	// part. The text only groups messages for display, never for admission.
	for _, blocker := range inspection.Blockers {
		parts := strings.Split(blocker.Message, "; yard ")
		for index := 1; index < len(parts); index++ {
			parts[index] = "yard " + parts[index]
		}
		for _, part := range parts {
			for _, yard := range gate.Order {
				if strings.HasPrefix(part, "yard "+yard+":") || strings.HasPrefix(part, "yard "+yard+",") ||
					strings.HasPrefix(part, "yard "+yard+" ") {
					state := gate.Yards[yard]
					if !slices.Contains(state.Messages, part) {
						state.Messages = append(state.Messages, part)
					}
					if state.Retry == "" && strings.HasSuffix(blocker.Resource, ".pending-configuration") {
						state.Retry = blocker.Retry
					}
					break
				}
			}
		}
	}
	return gate, true
}

// activationOwner parses exactly activation.<owner> with a dotless safe owner.
func activationOwner(resource string) (string, bool) {
	owner, found := strings.CutPrefix(resource, "activation.")
	return owner, found && domain.SafeID(owner) && !strings.Contains(owner, ".")
}
