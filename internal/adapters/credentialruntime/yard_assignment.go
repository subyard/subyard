package credentialruntime

import (
	"context"
	"slices"

	"github.com/Subyard/Subyard/internal/credential"
)

// AssignedToYard lists the exclusive credentials whose current head is
// assigned to a yard of this host. Records are only read.
func (runtime *Runtime) AssignedToYard(ctx context.Context, yard string) ([]string, error) {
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
	var assigned []string
	for _, records := range scopes {
		seen := map[string]bool{}
		for _, record := range records {
			if seen[record.CredentialID] {
				continue
			}
			seen[record.CredentialID] = true
			for _, head := range credential.Heads(records, record.CredentialID) {
				if head.Exclusive && head.AssignedYard == assignment && !slices.Contains(assigned, record.CredentialID) {
					assigned = append(assigned, record.CredentialID)
				}
			}
		}
	}
	slices.Sort(assigned)
	return assigned, nil
}
