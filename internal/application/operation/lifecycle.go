package operation

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/Subyard/Subyard/internal/domain"
)

// Phase is where a prepared operation is in its lifecycle.
type Phase uint8

const (
	Prepared Phase = iota
	Authorized
	Consumed
	Closed
)

// Lifecycle is the execution authority of one prepared operation. Copies of
// the operation share one Lifecycle. Calls to Confirm, Consume and Close
// serialize; callers must not concurrently mutate the preview or other
// preparation inputs. scope is the caller's digest of everything consent
// covers; a changed scope is a stale plan.
type Lifecycle struct {
	mu sync.Mutex
	// phase changes only under mu; Phase reads it without waiting, also from
	// the execution that holds the consumed lifecycle.
	phase    atomic.Uint32
	scope    string
	plan     domain.OperationPlan
	closeErr error
}

// Seal records the plan and scope the operation awaits confirmation for.
func (lifecycle *Lifecycle) Seal(plan domain.OperationPlan, scope string) {
	lifecycle.plan = plan.Clone()
	lifecycle.scope = scope
}

// Phase is the current phase.
func (lifecycle *Lifecycle) Phase() Phase {
	return Phase(lifecycle.phase.Load())
}

func (lifecycle *Lifecycle) enter(phase Phase) { lifecycle.phase.Store(uint32(phase)) }

// Confirm is the sole transition that grants execution authority. confirm asks
// for consent on a copy of the sealed plan; adopt receives the confirmed plan
// before the scope is sealed again.
func (lifecycle *Lifecycle) Confirm(
	scope func() string,
	confirm func(domain.OperationPlan) (domain.OperationPlan, error),
	adopt func(domain.OperationPlan),
) (domain.OperationPlan, error) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.Phase() != Prepared {
		return domain.OperationPlan{}, errors.New("prepared command is not awaiting confirmation")
	}
	if lifecycle.scope != scope() {
		return domain.OperationPlan{}, domain.ErrPlanStale
	}
	plan, err := confirm(lifecycle.plan.Clone())
	if err != nil {
		return domain.OperationPlan{}, err
	}
	adopt(plan.Clone())
	lifecycle.plan = plan.Clone()
	lifecycle.scope = scope()
	lifecycle.enter(Authorized)
	return plan.Clone(), nil
}

// Consume takes the execution authority and holds the lifecycle until the
// returned function runs. It consumes before admission: a refused attempt
// requires fresh preparation. interrupted runs, still consumed, when ctx is
// already done.
func (lifecycle *Lifecycle) Consume(ctx context.Context, scope func() string, interrupted func()) (func(), error) {
	lifecycle.mu.Lock()
	fail := func(err error) (func(), error) { lifecycle.mu.Unlock(); return nil, err }
	if lifecycle.Phase() == Prepared {
		return fail(domain.ErrConfirmationRequired)
	}
	if lifecycle.Phase() != Authorized {
		return fail(errors.New("prepared command is not executable"))
	}
	if lifecycle.scope != scope() {
		return fail(domain.ErrPlanStale)
	}
	lifecycle.enter(Consumed)
	if err := ctx.Err(); err != nil {
		interrupted()
		return fail(err)
	}
	return lifecycle.mu.Unlock, nil
}

// Close ends the lifecycle once; release frees what preparation held, and its
// error is the result of every Close.
func (lifecycle *Lifecycle) Close(release func() error) error {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.Phase() == Closed {
		return lifecycle.closeErr
	}
	lifecycle.enter(Closed)
	lifecycle.closeErr = release()
	return lifecycle.closeErr
}
