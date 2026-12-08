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
	err        error
}

func (runtime *Runtime) inspectPQStatus(ctx context.Context) pqStatus {
	problems, identityErr := runtime.InspectPQIdentity(ctx)
	pending, pendingErr := runtime.PQIdentityPending()
	peers, peersErr := runtime.peers()
	peerStates, peerPQErr := runtime.pqPeerStates(peers)
	own := "yes"
	switch {
	case identityErr != nil || pendingErr != nil:
		own = "unknown"
	case len(problems) != 0:
		own = "blocked"
	case pending:
		own = "pending"
	}
	return pqStatus{own: own, problems: problems, peers: peers, peersErr: peersErr, peerStates: peerStates,
		err: domain.CollectRefusals(identityErr, pendingErr, peersErr, peerPQErr)}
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
	if pq.err != nil || pq.own != "yes" {
		return "", pq.err
	}
	for _, peer := range pq.peers {
		if pq.peerStates[peer.Name] != "yes" {
			return "", nil
		}
	}
	if shared == nil {
		var err error
		shared, err = runtime.records(ctx, sharedLedger)
		if err != nil {
			return "", fmt.Errorf("read shared credential ledger: %w", err)
		}
	}
	classic, err := runtime.classicActiveHeads(shared)
	if err != nil || classic == 0 {
		return "", err
	}
	return fmt.Sprintf("pq-classic credentials=%d (every host is post-quantum now; yard keys rotate <id> protects a value, re-encrypting an unchanged value does not)", classic), nil
}
