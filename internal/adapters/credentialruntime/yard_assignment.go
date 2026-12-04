package credentialruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
)

// YardAssignment is one exclusive credential assigned to a yard of this host.
type YardAssignment struct {
	CredentialID string
	Epoch        int64
	// Refusal explains why a yard rename cannot move it; empty when it can.
	Refusal string
}

// AssignedToYard lists the exclusive credentials whose current head is
// assigned to a yard of this host. Records are only read.
func (runtime *Runtime) AssignedToYard(ctx context.Context, yard string) ([]YardAssignment, error) {
	if !runtime.Initialized() {
		return nil, nil
	}
	identity, err := runtime.Identity()
	if err != nil {
		return nil, err
	}
	scopes, err := runtime.allRecords(ctx)
	if err != nil {
		return nil, err
	}
	assignment := identity.ActorID + "/" + yard
	var assigned []YardAssignment
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		records := scopes[scope]
		seen := map[string]bool{}
		for _, record := range records {
			if seen[record.CredentialID] {
				continue
			}
			seen[record.CredentialID] = true
			heads := credential.Heads(records, record.CredentialID)
			if !slices.ContainsFunc(heads, func(head domain.CredentialMetadata) bool { return head.Exclusive && head.AssignedYard == assignment }) {
				continue
			}
			entry := YardAssignment{CredentialID: record.CredentialID, Epoch: heads[0].AssignmentEpoch}
			switch {
			case len(heads) != 1:
				entry.Refusal = "has conflicting revisions; resolve them with yard keys first"
			case heads[0].AuthorityHost != identity.ActorID:
				entry.Refusal = "is governed by another authority host; move it there first"
			default:
				// The rename publishes the next revision after its commit
				// point; everything that could refuse it is checked now.
				entry.Refusal = runtime.moveRefusal(ctx, scope, heads[0], identity.ActorID)
			}
			assigned = append(assigned, entry)
		}
	}
	slices.SortFunc(assigned, func(a, b YardAssignment) int {
		if a.CredentialID < b.CredentialID {
			return -1
		}
		if a.CredentialID > b.CredentialID {
			return 1
		}
		return 0
	})
	return assigned, nil
}

// RenameYardAssignments moves every exclusive credential assigned to yard old
// on this host to yard renamed, each with the next assignment epoch. The yard
// instance and its consumers stay, so no consumer stops. A credential already
// assigned to renamed is kept, so a resumed rename converges. Peers learn the
// new revision on their next sync.
func (runtime *Runtime) RenameYardAssignments(ctx context.Context, old, renamed string) ([]string, error) {
	if !domain.SafeName(old) || !domain.SafeName(renamed) || old == renamed {
		return nil, errors.New("invalid credential yard rename")
	}
	if !runtime.Initialized() {
		return nil, nil
	}
	identity, err := runtime.Identity()
	if err != nil {
		return nil, err
	}
	from, to := identity.ActorID+"/"+old, identity.ActorID+"/"+renamed
	var moved []string
	err = runtime.withLock(ctx, func() error {
		scopes, err := runtime.allRecords(ctx)
		if err != nil {
			return err
		}
		for _, scope := range []ledgerScope{sharedLedger, localLedger} {
			records := scopes[scope]
			seen := map[string]bool{}
			for _, record := range records {
				if seen[record.CredentialID] {
					continue
				}
				seen[record.CredentialID] = true
				heads := credential.Heads(records, record.CredentialID)
				if !slices.ContainsFunc(heads, func(head domain.CredentialMetadata) bool { return head.Exclusive && head.AssignedYard == from }) {
					continue
				}
				if len(heads) != 1 || heads[0].AuthorityHost != identity.ActorID {
					return fmt.Errorf("exclusive credential %q cannot follow the yard rename", record.CredentialID)
				}
				head := heads[0]
				next, err := credential.MoveAssignment(head, identity.ActorID, to, head.AssignmentEpoch)
				if err != nil {
					return err
				}
				payload, err := runtime.decrypt(ctx, scope, head)
				if err != nil {
					return fmt.Errorf("credential %q payload cannot be decrypted", record.CredentialID)
				}
				spec := specFromMetadata(head)
				spec.State, spec.Parents = "active", []string{head.RevisionID}
				spec.AssignedYard, spec.AssignmentEpoch = to, next.AssignmentEpoch
				_, err = runtime.publish(ctx, scope, spec, payload)
				clear(payload)
				if err != nil {
					return err
				}
				moved = append(moved, record.CredentialID)
			}
		}
		return nil
	})
	slices.Sort(moved)
	return moved, err
}

// moveRefusal is why the assignment revision of a yard rename could not be
// published from head, or empty when it can.
func (runtime *Runtime) moveRefusal(ctx context.Context, scope ledgerScope, head domain.CredentialMetadata, actor string) string {
	if _, err := credential.MoveAssignment(head, actor, actor+"/"+"renamed", head.AssignmentEpoch); err != nil {
		return "cannot take a new assignment: " + err.Error()
	}
	if _, _, err := runtime.consumerPath(head.Consumer, head.Zone); err != nil {
		return "has an unusable consumer: " + err.Error()
	}
	payload, err := runtime.decrypt(ctx, scope, head)
	if err != nil {
		return "payload cannot be decrypted on this host"
	}
	defer clear(payload)
	if err := runtime.validateConsumerPayload(head.Consumer, payload); err != nil {
		return "payload is not valid for its consumer: " + err.Error()
	}
	return ""
}
