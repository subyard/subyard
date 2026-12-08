package cli

import (
	"context"
	"errors"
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
