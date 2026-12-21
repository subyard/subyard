package operation

import (
	"errors"
	"fmt"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

// ExactPlanLifetime is how long an exact plan stays executable.
const ExactPlanLifetime = 5 * time.Minute

// The additive capability leaves legacy callers unchanged. Exact clients must
// retain this envelope and execute its digest over the same negotiated session.
type ExactPlan struct {
	Schema     int                  `json:"schema"`
	StepSchema int                  `json:"stepSchema,omitempty"`
	Plan       domain.OperationPlan `json:"plan"`
	Digest     string               `json:"digest"`
	ExpiresAt  time.Time            `json:"expiresAt"`
}

// Binding is what an exact plan binds besides its envelope: the prepared plan,
// its context, arguments and exact state, and whether its steps are complete.
type Binding struct {
	Plan          domain.OperationPlan
	Context       domain.Context
	Arguments     []string
	State         string
	StepsComplete bool
}

// DigestFor is the digest of plan bound to binding.
func (plan ExactPlan) DigestFor(binding Binding) string {
	return StateDigest(struct {
		Schema     int
		StepSchema int
		Plan       domain.OperationPlan
		ExpiresAt  time.Time
		Context    domain.Context
		Arguments  []string
		State      string
	}{plan.Schema, plan.StepSchema, plan.Plan, plan.ExpiresAt, binding.Context, binding.Arguments, binding.State})
}

// Bind envelopes the prepared plan for exact execution until its lifetime ends.
func Bind(binding Binding, now time.Time) ExactPlan {
	plan := ExactPlan{Schema: 1, Plan: binding.Plan.Clone(), ExpiresAt: now.Add(ExactPlanLifetime)}
	if binding.StepsComplete {
		plan.StepSchema = 1
	}
	plan.Digest = plan.DigestFor(binding)
	return plan
}

// Validate requires an unexpired envelope whose digest still binds binding.
func (plan ExactPlan) Validate(binding Binding, digest string, now time.Time) error {
	if !now.Before(plan.ExpiresAt) {
		return fmt.Errorf("%w: operation plan expired", domain.ErrPlanStale)
	}
	if plan.Schema != 1 || plan.StepSchema < 0 || plan.StepSchema > 1 || (plan.StepSchema == 1 && (!binding.StepsComplete || domain.ValidateOperationSteps(plan.Plan.Steps) != nil || len(plan.Plan.Steps) == 0)) || digest == "" || digest != plan.Digest || digest != plan.DigestFor(binding) || StateDigest(plan.Plan) != StateDigest(binding.Plan) {
		return errors.New("operation plan digest does not match the stored plan")
	}
	return nil
}
