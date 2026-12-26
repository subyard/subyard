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
	"github.com/Subyard/Subyard/internal/profile"
)

// Service runs the profile commands of one invocation.
type Service struct {
	*resources.Service
	OperationID, DispatcherPath string
	// InstallationOwner is the identity of this installation.
	InstallationOwner func() (string, error)
	PlanIntegrations  func(context.Context, config.Loaded) (IntegrationPlan, error)
	// Runtime applies the owner services of profiles.
	Runtime func(config.Loaded) Runtime
	// Connection validates a profile's protected connection and returns its binding.
	Connection      func(config.Loaded, profile.Definition) (string, error)
	ArtifactBinding func(path string) (string, error)
	// CheckRunner runs the read-only checks of a command's adapter.
	CheckRunner func(config.Loaded, command.Definition) ports.AdapterRunner
	Power       func() (application.PowerService, error)
	// AuthorizeStart acquires the root a temporary start needs and reports
	// whether its adapter may use it without asking.
	AuthorizeStart func(context.Context, config.Loaded, ports.InstanceInfo) (bool, error)
}
