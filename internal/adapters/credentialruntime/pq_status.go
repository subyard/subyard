package credentialruntime

import (
	"context"
	"fmt"

	"github.com/Subyard/Subyard/internal/domain"
)

type pqStatus struct {
	own        string
	problems   []string
	peers      []domain.CredentialPeer
	peersErr   error
	peerStates map[string]string
	conflicts  []string
	err        error
}

func (runtime *Runtime) inspectPQStatus(ctx context.Context) pqStatus {
	problems, identityErr := runtime.InspectPQIdentity(ctx)
	pending, pendingErr := runtime.PQIdentityPending()
	peers, peersErr := runtime.peers()
	peerStates, peerPQErr := runtime.pqPeerStates(peers)
	conflicts, conflictErr := runtime.pqConflicts()
	own := "yes"
	switch {
	case identityErr != nil || pendingErr != nil:
		own = "unknown"
	case len(problems) != 0:
		own = "blocked"
	case pending:
		own = "pending"
	}
	return pqStatus{own: own, problems: problems, peers: peers, peersErr: peersErr,
		peerStates: peerStates, conflicts: conflicts,
		err: domain.CollectRefusals(identityErr, pendingErr, peersErr, peerPQErr, conflictErr)}
}

// PQRotationHint observes whether active shared credentials can be rotated to
// post-quantum encryption. An uninitialized ledger has no rotation hint.
func (runtime *Runtime) PQRotationHint(ctx context.Context) (string, error) {
	missing, err := runtime.InspectInitialization()
	if err != nil || len(missing) != 0 {
		return "", err
	}
	if err := runtime.assertBoundary(); err != nil {
		return "", err
	}
	pq := runtime.inspectPQStatus(ctx)
	return runtime.pqRotationHint(ctx, pq, nil)
}

// A caller that has already read the shared ledger can supply its revisions.
func (runtime *Runtime) pqRotationHint(ctx context.Context, pq pqStatus, shared []domain.CredentialMetadata) (string, error) {
	if pq.own != "yes" || pq.peersErr != nil {
		return "", pq.err
	}
	for _, peer := range pq.peers {
		if pq.peerStates[peer.Name] != "yes" {
			return "", pq.err
		}
	}
	if shared == nil {
		var err error
		shared, err = runtime.records(ctx, sharedLedger)
		if err != nil {
			return "", domain.CollectRefusals(pq.err, fmt.Errorf("read shared credential ledger: %w", err))
		}
	}
	classic, classicErr := runtime.classicActiveHeads(shared)
	if err := domain.CollectRefusals(pq.err, classicErr); err != nil || classic == 0 {
		return "", err
	}
	if len(pq.conflicts) != 0 {
		identity, err := runtime.rawIdentity()
		if err != nil {
			return "", err
		}
		if len(involvedPQConflicts(pq.conflicts, []string{identity.ActorID}, pq.peers)) != 0 {
			return "", nil
		}
	}
	return fmt.Sprintf("pq-classic credentials=%d (every host is post-quantum now; %s keys rotate <id> protects a value, re-encrypting an unchanged value does not)",
		classic, YardCommand(runtime.config.Program, runtime.config.Context)), nil
}

// YardCommand explicitly names the yard that selects the credential ledger.
func YardCommand(program, yard string) string {
	return fmt.Sprintf("%s -Y %s", firstNonEmpty(program, "yard"), yard)
}
