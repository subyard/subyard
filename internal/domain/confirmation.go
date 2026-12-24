package domain

import "errors"

const PlanStaleCode = "plan_stale"

var (
	ErrConfirmationRequired = errors.New("confirmation required")
	ErrOperationDeclined    = errors.New("operation declined")
	ErrPlanStale            = errors.New("operation plan is stale")
)
