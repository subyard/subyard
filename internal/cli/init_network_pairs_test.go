package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type pairChangesPolicy struct {
	reconcileruntime.YardNetworkPolicy
	calls int
	pair  yardnetwork.Pair
}

func (policy *pairChangesPolicy) PairChanges(context.Context, yardnetwork.Yard) (added, removed []yardnetwork.Pair, err error) {
	policy.calls++
	return []yardnetwork.Pair{policy.pair}, nil, nil
}

func TestInitSkipsNetworkPairsWhileIncusIsUnavailable(t *testing.T) {
	policy := &pairChangesPolicy{pair: yardnetwork.Pair{From: "default", To: "broker", Protocol: "tcp", Port: 22, Profile: "fixture"}}
	incus := &testkit.Incus{Err: errors.New("Incus is unreachable")}
	runtime := reconcileruntime.Runtime{Incus: incus, NetworkPolicy: policy}
	execution := &initExecution{plan: application.ReconcilePlan{Steps: []application.ReconcileStep{
		{Stage: application.ReconcileStage{ID: ports.ReconcileStageIncus}},
		{Stage: application.ReconcileStage{ID: ports.ReconcileStageNetworkPolicy}, Conditional: true},
	}}}
	if err := execution.assessNetworkPairs(context.Background(), runtime); err != nil || policy.calls != 0 {
		t.Fatalf("assess without Incus = %v after %d reads, want no read", err, policy.calls)
	}
	// Incus stays unconverged because the bridge needs repair. Reachability is
	// sufficient to include the pair and the peer restart in the approval plan.
	incus.Err = nil
	if err := execution.assessNetworkPairs(context.Background(), runtime); err != nil || policy.calls != 1 {
		t.Fatalf("assess with a reachable Incus and bridge drift = %v after %d reads", err, policy.calls)
	}
	if consequence := networkPairConsequence("", execution.networkPairs, 0); !strings.Contains(consequence, "restarts target yards broker") {
		t.Fatalf("peer restart missing from the approval plan: %q", consequence)
	}
}
