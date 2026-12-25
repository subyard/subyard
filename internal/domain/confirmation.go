package domain

import "errors"

const PlanStaleCode = "plan_stale"

var (
	ErrConfirmationRequired = errors.New("confirmation required")
	ErrOperationDeclined    = errors.New("operation declined")
	ErrPlanStale            = errors.New("operation plan is stale")
	// ErrYardSSHActive refuses an ordinary stop of a yard with an open SSH connection.
	ErrYardSSHActive = errors.New("an SSH connection into the yard is still active")
)
