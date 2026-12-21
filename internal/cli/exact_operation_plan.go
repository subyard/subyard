package cli

import (
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
)

// exactBinding is what an exact plan of this command binds.
func (prepared *preparedCommand) exactBinding() appoperation.Binding {
	return appoperation.Binding{Plan: prepared.Plan, Context: prepared.Loaded.Context, Arguments: prepared.Arguments,
		State: prepared.exactState, StepsComplete: prepared.stepsComplete}
}

func exactOperationDigest(prepared *preparedCommand, plan appoperation.ExactPlan) string {
	return plan.DigestFor(prepared.exactBinding())
}

func bindExactOperationPlan(prepared *preparedCommand, now time.Time) appoperation.ExactPlan {
	return appoperation.Bind(prepared.exactBinding(), now)
}

func validateExactOperationPlan(plan appoperation.ExactPlan, prepared *preparedCommand, digest string, now time.Time) error {
	return plan.Validate(prepared.exactBinding(), digest, now)
}
