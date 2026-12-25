// Package profiles runs what installed profiles add to a yard: their provision,
// integrations and services.
package profiles

import (
	"context"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
)

// Service runs the profile commands of one invocation.
type Service struct {
	*resources.Service
	OperationID, DispatcherPath string
	// Hold takes the lock of the yard's integrations.
	Hold func(context.Context, config.Loaded) (func(), error)
	// InstallationOwner is the identity of this installation.
	InstallationOwner func() (string, error)
	PlanIntegrations  func(context.Context, config.Loaded) (IntegrationPlan, error)
	// CheckRunner runs the read-only checks of a command's adapter.
	CheckRunner func(config.Loaded, command.Definition) ports.AdapterRunner
	Power       func() (application.PowerService, error)
	// AuthorizeStart acquires the root a temporary start needs and reports
	// whether its adapter may use it without asking.
	AuthorizeStart func(context.Context, config.Loaded, ports.InstanceInfo) (bool, error)
}
