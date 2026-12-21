// Package owners holds the use cases of owner hosts and their inventories.
package owners

import (
	"context"

	"github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
)

// Session is one RPC session with an owner host: negotiation, preview,
// confirmation and execution share it. Closing it discards the owner's plans;
// there is no replay path.
type Session interface {
	// Negotiate requires an owner that supports exact operation plans.
	Negotiate(context.Context) error
	Capabilities() []string
	RequireOperationSteps() error
	// Call is one request; result receives its decoded response.
	Call(ctx context.Context, method, operationID string, params, result any) error
	// Plan plans an operation from its command parameters.
	Plan(ctx context.Context, operationID string, params any) (operation.ExactPlan, error)
	Execute(context.Context, operation.ExactPlan) (operation.OwnerResponse, error)
	// FinalizeProject ends the transfer of an executed project plan. It decodes
	// over response, the one Execute returned.
	FinalizeProject(ctx context.Context, exact operation.ExactPlan, response *operation.OwnerResponse) error
	// Projects are the owner's registered projects.
	Projects(ctx context.Context, operationID string) ([]domain.ProjectRecord, error)
	Close() error
	// Diagnostics is what the SSH process wrote to stderr; read it after Close.
	Diagnostics() []byte
}
