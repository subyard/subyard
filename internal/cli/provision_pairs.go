package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// provisionPairs saves, under yard isolation, the network pairs that the
// provisioned yard's selected profiles declare, as yard init does.
type provisionPairs struct {
	service  *yardnetwork.Service
	yard     yardnetwork.Yard
	services map[string][]string
	current  yardnetwork.PairPlan
	approved *yardnetwork.PairPlan
}

// prepareProvisionPairs resolves the pairs from the profile selection that
// provision saves; other yards keep their saved pairs.
func (cli *CLI) prepareProvisionPairs(loaded config.Loaded) (*provisionPairs, error) {
	// Every local yard may be a pair target, also one not isolated yet.
	contexts, err := cli.powerYardContexts(loaded)
	if err != nil {
		return nil, err
	}
	service := cli.networkService(contexts)
	if service == nil {
		return nil, nil
	}
	pairs := &provisionPairs{service: service, yard: networkYard(loaded.Context)}
	self := pairs.yard
	service.PairSource = func(yard yardnetwork.Yard) ([]yardnetwork.Pair, bool, error) {
		if yard != self {
			return nil, false, nil
		}
		declared, services, err := cli.declaredPairServices(yard.Name, loaded)
		if err != nil {
			return nil, false, err
		}
		pairs.services = services
		return declared, true, nil
	}
	return pairs, nil
}

func (pairs *provisionPairs) assess(ctx context.Context) error {
	if pairs == nil {
		return nil
	}
	current, err := pairs.service.PreparePairs(ctx, pairs.yard)
	if err != nil {
		return fmt.Errorf("check network pairs of yard %s: %w", pairs.yard.Name, err)
	}
	pairs.current = current
	if pairs.approved == nil {
		pairs.approved = &current
	}
	return nil
}

func (pairs *provisionPairs) changed() bool { return pairs != nil && !pairs.current.Empty() }

func (pairs *provisionPairs) consequence(plan yardnetwork.PairPlan) string {
	text, _ := networkPairList([2][]yardnetwork.Pair{plan.Added, plan.Removed})
	if len(text) == 0 {
		return ""
	}
	consequence := boundedStepList("", text, "; ", "pairs")
	if len(plan.Restarts) == 0 {
		return consequence
	}
	names := make([]string, 0, len(plan.Restarts))
	services := []string{}
	for _, name := range plan.Restarts {
		served := pairs.services[name]
		if len(served) == 0 {
			names = append(names, name)
			continue
		}
		names = append(names, fmt.Sprintf("%s (service %s)", name, strings.Join(served, ", ")))
		for _, service := range served {
			if !slices.Contains(services, service) {
				services = append(services, service)
			}
		}
	}
	consequence += fmt.Sprintf("; restarts running yards %s, which closes their active connections, including sessions other yards hold through them", strings.Join(names, ", "))
	if len(services) != 0 {
		consequence += fmt.Sprintf(": other clients' %s sessions end", strings.Join(services, ", "))
	}
	return consequence
}

func (pairs *provisionPairs) consequences() []string {
	if !pairs.changed() {
		return nil
	}
	return []string{pairs.consequence(pairs.current)}
}

func (pairs *provisionPairs) operationStep(target string) (domain.OperationStep, bool) {
	if pairs == nil || pairs.approved == nil || pairs.approved.Empty() {
		return domain.OperationStep{}, false
	}
	return domain.OperationStep{ID: "provision.network-pairs", Target: target + ":network pairs",
		Observed: "declared pairs not saved", Desired: "saved network pairs declared by the selected profiles", Decision: domain.StepApply,
		Preconditions: []string{"declared pairs, the saved network policy and the restarted yards are unchanged"},
		Verify:        "applied network policy matches the saved pairs", Consequence: pairs.consequence(*pairs.approved)}, true
}

func (pairs *provisionPairs) stateBinding() any {
	if pairs == nil || pairs.approved == nil {
		return nil
	}
	return struct{ Added, Removed, Restarts []string }{
		pairStrings(pairs.approved.Added), pairStrings(pairs.approved.Removed), pairs.approved.Restarts,
	}
}

func pairStrings(pairs []yardnetwork.Pair) []string {
	text := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		text = append(text, pair.String()+" "+pair.Profile)
	}
	return text
}

// apply saves the approved pairs after the profiles are provisioned.
func (pairs *provisionPairs) apply(ctx context.Context) error {
	if pairs == nil || pairs.approved == nil {
		return nil
	}
	fresh, err := pairs.service.PreparePairs(ctx, pairs.yard)
	if err != nil {
		return fmt.Errorf("save network pairs of yard %s: %w", pairs.yard.Name, err)
	}
	if !fresh.Same(*pairs.approved) {
		return fmt.Errorf("%w: network pairs of yard %s changed", domain.ErrPlanStale, pairs.yard.Name)
	}
	if err := pairs.service.ApplyPairs(ctx, fresh); err != nil {
		return fmt.Errorf("profiles provisioned; save network pairs of yard %s: %w; run yard network reconcile", pairs.yard.Name, err)
	}
	return nil
}
