package credentialruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
)

// activeAssignment reports an active exclusive head assigned to assignment. A
// deleted or revoked credential has no holder, so no rename depends on it.
func activeAssignment(head domain.CredentialMetadata, assignment string) bool {
	return head.State == "active" && head.Exclusive && head.AssignedYard == assignment
}

// AssignedToYard lists the active exclusive credentials whose current head is
// assigned to a yard of this host. Records are only read.
func (runtime *Runtime) AssignedToYard(ctx context.Context, yard string) ([]domain.CredentialYardAssignment, error) {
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
	var assigned []domain.CredentialYardAssignment
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		records := scopes[scope]
		seen := map[string]bool{}
		for _, record := range records {
			if seen[record.CredentialID] {
				continue
			}
			seen[record.CredentialID] = true
			heads := credential.Heads(records, record.CredentialID)
			if !slices.ContainsFunc(heads, func(head domain.CredentialMetadata) bool { return activeAssignment(head, assignment) }) {
				continue
			}
			entry := domain.CredentialYardAssignment{CredentialID: record.CredentialID, Epoch: heads[0].AssignmentEpoch}
			switch {
			case len(heads) != 1:
				entry.Refusal = "has conflicting revisions; resolve them with yard keys first"
			case heads[0].AuthorityHost != identity.ActorID:
				entry.Refusal = "is governed by another authority host; delete it with yard keys delete and add it again in this yard"
			default:
				// The rename publishes the next revision before its commit
				// point; everything that could refuse it is checked now.
				entry.Refusal = runtime.moveRefusal(ctx, scope, heads[0], identity.ActorID)
			}
			assigned = append(assigned, entry)
		}
	}
	slices.SortFunc(assigned, func(a, b domain.CredentialYardAssignment) int {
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

// KeyYardByID assigns every exclusive credential this host assigned to yard
// by name to the yard's stable ID, each with the next assignment epoch. The
// yard keeps each credential under its old name and after a rename, so a
// rename runs it before its commit point and no consumer stops. A credential
// already assigned by ID is kept, so a repeated call converges. Peers learn
// the new revision on their next sync.
func (runtime *Runtime) KeyYardByID(ctx context.Context, yard, id string) error {
	if !domain.SafeName(yard) || id == "" || strings.ContainsAny(id, "/\x00") {
		return errors.New("invalid credential yard key")
	}
	if !runtime.Initialized() {
		return nil
	}
	identity, err := runtime.Identity()
	if err != nil {
		return err
	}
	named, keyed := identity.ActorID+"/"+yard, identity.ActorID+"/"+id
	return runtime.withLock(ctx, func() error {
		scopes, err := runtime.allRecords(ctx)
		if err != nil {
			return err
		}
		for _, scope := range []ledgerScope{sharedLedger, localLedger} {
			records := scopes[scope]
			for _, credentialID := range credentialIDs(records) {
				heads := credential.Heads(records, credentialID)
				if !slices.ContainsFunc(heads, func(head domain.CredentialMetadata) bool { return activeAssignment(head, named) }) {
					continue
				}
				if len(heads) != 1 || heads[0].AuthorityHost != identity.ActorID {
					return fmt.Errorf("exclusive credential %q cannot be keyed by the yard's stable ID", credentialID)
				}
				if err := runtime.reassign(ctx, scope, heads[0], keyed); err != nil {
					return err
				}
			}
		}
		return nil
	})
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
