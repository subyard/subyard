package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type pairChangesPolicy struct {
	reconcileruntime.YardNetworkPolicy
	calls int
}

func (policy *pairChangesPolicy) PairChanges(context.Context, yardnetwork.Yard) (added, removed []yardnetwork.Pair, err error) {
	policy.calls++
	return nil, nil, errors.New("Incus is unreachable")
}

func TestInitSkipsNetworkPairsWhileIncusIsUnavailable(t *testing.T) {
	steps := func(incusConverged bool) []application.ReconcileStep {
		return []application.ReconcileStep{
			{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}, Converged: incusConverged},
			{Stage: application.ReconcileStage{ID: ports.ReconcileStageNetworkPolicy}, Conditional: !incusConverged},
		}
	}
	policy := &pairChangesPolicy{}
	runtime := reconcileruntime.Runtime{NetworkPolicy: policy}
	execution := &initExecution{plan: application.ReconcilePlan{Steps: steps(false)}}
	if err := execution.assessNetworkPairs(context.Background(), runtime); err != nil || policy.calls != 0 {
		t.Fatalf("assess without Incus = %v after %d reads, want no read", err, policy.calls)
	}
	execution.plan.Steps = steps(true)
	if err := execution.assessNetworkPairs(context.Background(), runtime); err == nil || policy.calls != 1 {
		t.Fatalf("assess with Incus = %v after %d reads, want the read error", err, policy.calls)
	}
}

type isolationPolicy struct {
	reconcileruntime.YardNetworkPolicy
	unsupported, restarts bool
}

func (policy isolationPolicy) DefaultIsolation(context.Context, string) (bool, error) {
	if policy.unsupported {
		return true, fmt.Errorf("%w: Incus is clustered; fix it or opt out with yard network isolation off", yardnetwork.ErrIsolationUnsupported)
	}
	return true, nil
}

func (policy isolationPolicy) RestartsToIsolate(context.Context, yardnetwork.Yard) (bool, error) {
	return policy.restarts, nil
}

// Init refuses a host that cannot isolate yards while isolation is on by
// default, and records that isolating its running yard restarts it.
func TestInitAssessesDefaultIsolation(t *testing.T) {
	steps := []application.ReconcileStep{
		{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}, Converged: true},
		{Stage: application.ReconcileStage{ID: ports.ReconcileStageNetworkPolicy}},
	}
	execution := &initExecution{plan: application.ReconcilePlan{Steps: steps}}
	err := execution.assessNetworkPairs(context.Background(), reconcileruntime.Runtime{NetworkPolicy: isolationPolicy{unsupported: true}})
	if !errors.Is(err, yardnetwork.ErrIsolationUnsupported) || strings.Contains(err.Error(), "check init stage") {
		t.Fatalf("unsupported host: %v", err)
	}
	if err := execution.assessNetworkPairs(context.Background(), reconcileruntime.Runtime{NetworkPolicy: isolationPolicy{restarts: true}}); err != nil || !execution.networkRestart {
		t.Fatalf("running pending yard: restart=%t err=%v", execution.networkRestart, err)
	}
}
