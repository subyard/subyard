package operation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/Subyard/Subyard/internal/domain"
)

// OwnerResponse is what an owner returns for an executed operation.
type OwnerResponse struct {
	Plan   domain.OperationPlan `json:"plan"`
	Result domain.AdapterResult `json:"result"`
}

// ValidateOwnerPlan checks only the shared owner envelope; command-specific
// scope and status remain with the caller. Expiry is enforced by the issuing
// owner's clock.
func ValidateOwnerPlan(exact ExactPlan, operationID, command string) error {
	digest, err := hex.DecodeString(exact.Digest)
	if err != nil || len(digest) != sha256.Size || exact.Schema != 1 || exact.StepSchema != 1 || len(exact.Plan.Steps) == 0 || exact.Plan.OperationID != operationID || exact.Plan.Command != command || exact.Plan.Target != domain.TargetLocalOwner || exact.Plan.Effect != domain.CommandMutate || exact.ExpiresAt.IsZero() || exact.Plan.Confirmed && exact.Plan.Confirmation != domain.ConfirmationNever {
		return errors.New("owner returned an invalid exact operation plan")
	}
	return domain.ValidateOperationSteps(exact.Plan.Steps)
}
