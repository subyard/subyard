package settings

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
)

type syncConsumers struct {
	execution     *ApplyPlan
	approvedSteps []domain.OperationStep
	all           bool
	names         map[string]bool
	conditional   bool
}

func consumerScope(plan configsync.Plan) (bool, map[string]bool) {
	all, names := false, map[string]bool{}
	for _, change := range plan.Changes {
		if !slices.Contains(change.Applications, config.SettingConfigApply) {
			continue
		}
		if name, scoped := PathYard(change.Path); scoped {
			names[name] = true
		} else {
			all = true
		}
	}
	return all, names
}
func (consumers *syncConsumers) targets(plan configsync.Plan) ([]Target, error) {
	contexts, err := plan.CandidateConfigs()
	if err != nil {
		return nil, err
	}
	var targets []Target
	for _, loaded := range contexts {
		name := loaded.Context.YardName
		if (consumers.all || consumers.names[name]) && loaded.Context.AccessKind != domain.AccessRemote {
			targets = append(targets, Target{Name: name, Loaded: loaded})
		}
	}
	return targets, nil
}
func (service *Service) prepareConsumers(ctx context.Context, execution *SyncPlan) error {
	all, names := consumerScope(execution.Approved)
	if !all && len(names) == 0 {
		return nil
	}
	consumers := &syncConsumers{all: all, names: names, conditional: execution.Approved.NeedsApply()}
	targets, err := consumers.targets(execution.Approved)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}
	native, err := service.PrepareApply(ctx, targets, func() ([]Target, error) { return consumers.targets(execution.current) })
	if err != nil {
		return err
	}
	consumers.execution = native
	consumers.approvedSteps = native.Steps()
	execution.consumers = consumers
	return nil
}
func (consumers *syncConsumers) yards() []string {
	if consumers == nil {
		return nil
	}
	var names []string
	for _, assessment := range consumers.execution.Approved {
		names = append(names, assessment.Target.Name)
	}
	return names
}

func (consumers *syncConsumers) steps() []domain.OperationStep {
	if consumers == nil {
		return nil
	}
	steps := consumers.execution.Steps()
	for index := range steps {
		if consumers.conditional && steps[index].Decision == domain.StepApply {
			steps[index].Decision = domain.StepConditional
		}
		steps[index].DependsOn = []string{"config.sync.manifest"}
		steps[index].Preconditions = append(steps[index].Preconditions, "publish only the captured native configuration candidate before refreshing this target")
	}
	return steps
}
func (consumers *syncConsumers) refresh(ctx context.Context, service *Service) error {
	if consumers == nil {
		return nil
	}
	return service.RefreshApply(ctx, consumers.execution)
}
func (consumers *syncConsumers) apply(ctx context.Context, service *Service, loaded config.Loaded, applied configsync.Plan) error {
	if consumers == nil {
		return nil
	}
	// The refresh is decided again on the release state after publication:
	// ready, it runs the ordinary child; otherwise only as a repair of these
	// consumer yards, in this process under the barrier the sync holds.
	inProcess, finish, err := service.AdmitRefresh(ctx, loaded.Context.YardName, consumers.yards())
	if err != nil {
		return err
	}
	consumers.execution.InProcess = inProcess
	consumers.execution.Selector = func() ([]Target, error) {
		candidateTargets, err := consumers.targets(applied)
		if err != nil {
			return nil, err
		}
		if !SameTargets(consumers.execution.Approved, candidateTargets) {
			return nil, fmt.Errorf("%w: affected configuration yard set changed", domain.ErrPlanStale)
		}
		var targets []Target
		for _, captured := range candidateTargets {
			loaded, err := service.Load(captured.Name, loaded)
			if err != nil {
				return nil, err
			}
			targets = append(targets, Target{Name: captured.Name, Loaded: loaded})
		}
		return targets, nil
	}
	if err := service.Apply(ctx, consumers.execution, consumers.approvedSteps, service.Stdout); err != nil {
		return err
	}
	return finish()
}

// PathYard names the yard whose own settings a synced path holds.
func PathYard(path string) (string, bool) {
	path = strings.TrimPrefix(filepath.ToSlash(path), config.GitSettingsRelativePath+"/")
	parts := strings.Split(path, "/")
	if len(parts) >= 3 && parts[0] == "yards" && domain.SafeName(parts[1]) {
		return parts[1], true
	}
	return "", false
}
