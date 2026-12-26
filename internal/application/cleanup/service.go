// Package cleanup frees disposable space in a yard, or recreates the yard with its
// projects.
package cleanup

import (
	"context"
	"io"

	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// Service frees space in a yard, or recreates the yard with its projects.
type Service struct {
	// Setup recreates the yard; Recreation is the init that it runs.
	Setup      *setup.Service
	Recreation func() (setup.Request, error)
	// Guest runs a command in the yard.
	Guest func(context.Context, domain.Context, ports.InstanceExecRequest) (ports.InstanceExecResult, error)
	// CheckTarget refuses a yard that shares its instance with another one.
	CheckTarget func(config.Loaded) error
	PrepareSudo func(ctx context.Context, diagnostics io.Writer) error
	// ProvisionRunner runs the profile provision adapter with the yard's settings.
	ProvisionRunner func(operationID string, loaded config.Loaded) ports.AdapterRunner
}

// Operation is a prepared cleanup.
type Operation struct {
	Consequences    []string
	ExactState      string
	Assess, Refresh func(context.Context) (domain.ActionID, domain.ActionDelta, error)
	Steps           func() []domain.OperationStep
	Execute         func(ctx context.Context, operationID string, out io.Writer) (domain.AdapterResult, error)
}
