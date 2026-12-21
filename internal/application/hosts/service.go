// Package hosts holds the use cases of owner hosts: their registration with a
// controller and the identity of the local owner.
package hosts

import (
	"context"
	"errors"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// ErrUsage marks a refusal of the host command line itself.
var ErrUsage = errors.New("invalid host invocation")

// OwnerWrite takes the owner mutation barrier for the owner state it was
// captured from, and refuses another state as stale.
type OwnerWrite func(context.Context) (func(), error)

// SourceInspector verifies the published runtime and the installed release
// metadata that a rename in the Git settings source relies on.
type SourceInspector interface {
	InspectSourceTooling(ctx context.Context, runtimeRoot, repositoryRoot string) (configDir, binding string, err error)
	InspectSourceAdmission(ctx context.Context, runtimeRoot, configHome string) (releasetransition.SourceAdmission, error)
	Close() error
}

// Service registers owner hosts and renames the local one.
type Service struct {
	RepositoryRoot string
	// BaseEnvironment is the environment of the command, without yard settings.
	BaseEnvironment map[string]string
	Clock           ports.Clock
	SSH             func() ownerinventory.SSH
	Remotes         func(config.Loaded) ports.RemoteControl
	AdmitWrite      func(context.Context, config.Loaded) (func(), error)
	// CaptureOwner captures the owner state at the data and configuration
	// homes of the context.
	CaptureOwner func(config.Loaded) (OwnerWrite, error)
	// SourceEnvironment is BaseEnvironment without settings.
	SourceEnvironment func() map[string]string
	OpenInspector     func() SourceInspector
	InspectAdmission  func(context.Context, SourceInspector) (releasetransition.SourceAdmission, error)
	// Installation is the installed release's runtime root and configuration home.
	Installation func() (runtimeRoot, configHome string, installed bool, err error)
	// GateRefuses reports whether protected release history refuses mutations.
	GateRefuses func(context.Context) (bool, error)
}
