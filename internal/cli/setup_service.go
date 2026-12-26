package cli

import (
	"context"
	"io"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
)

// setupService initializes the yards of one invocation.
type setupService struct {
	Catalog        config.Catalog
	Registry       resource.Registry
	RepositoryRoot string
	// BaseEnvironment is what the operation's caller set.
	BaseEnvironment     map[string]string
	Output, Diagnostics io.Writer

	// Open returns the platform of a yard among its peers. Supplied says that a
	// caller replaced it, and owns its native observations.
	Open     func(loaded config.Loaded, peers []domain.Context) ports.InitPlatform
	Supplied bool
	// ParallelReads says that no port is replaced, so stages may be read at once.
	ParallelReads bool
	// ReleaseChild runs init for a release transition, which owns the release
	// state; Migrated is an init that already moved its registered yard.
	ReleaseChild, Migrated bool

	// The Incus stage may grant access while init runs, so every use asks again.
	Incus     func() ports.IncusReader
	Resources func() *resources.Service
	Profiles  func() *profiles.Service
	Teardown  func() *teardown.Service
	Power     func() (application.PowerService, error)
	Endpoints func() resourceendpoint.Manager
	// OwnerAddresses are the IPv4 addresses an ingress can be bound to.
	OwnerAddresses func() ([]resource.OwnerIPv4, error)

	// Peers are the registered local yards; locked says that the caller holds
	// the configuration.
	Peers         func(current config.Loaded, locked bool) ([]domain.Context, error)
	CaptureInputs func(loaded config.Loaded, preset string, peers []domain.Context) (setupInputs, error)
	// CheckOwner refuses a yard that another one or another installation owns.
	// Before the Incus stage, a cold host without access is not refused;
	// CheckGrantedOwner repeats it strictly after that stage.
	CheckOwner        func(context.Context, config.Loaded, initArguments) error
	CheckGrantedOwner func(context.Context, config.Loaded) error
	// AdoptionSource binds an adoption to the verified installed release.
	AdoptionSource func(context.Context, config.Loaded) (string, error)
	// MissingTools refuses a host whose missing tools the yard's init installs.
	MissingTools func(yard string) error
	// LacksJQ says that teardown scripts cannot run before the Incus stage.
	LacksJQ      func() bool
	CheckSandbox func(setting, integrations string) error

	// ConfigConsent is what a config apply parent consented to; its descriptor
	// is zero without one.
	ConfigConsent  func(descriptor int) (*ports.ConfigConsent, error)
	ReportRefusals func(error)
	// PendingRecords are the owners with a recorded runtime failure of the yard.
	PendingRecords      func(domain.Context) ([]string, error)
	RetirePendingRecord func(yard domain.Context, owner string) error
	EnsureYardID        func(ctx context.Context, loaded config.Loaded, markers bool) error
	ProvisionHint       func(ctx context.Context, loaded config.Loaded, output io.Writer) error

	// VerifyRelease reads back that the release admits the initialized yard.
	VerifyRelease func(ctx context.Context, yard string, diagnostics io.Writer) error

	AuthorizeRoot     func(ctx context.Context, diagnostics io.Writer, operation string, steps []rootStep) error
	SudoPreauthorized func() bool
	// StartRoot and ProvisionRoot are what starting a stopped yard and a
	// provision plan use root for.
	StartRoot     func(context.Context, config.Loaded, ports.InstanceInfo) ([]rootStep, error)
	ProvisionRoot func(context.Context, config.Loaded, *profiles.Provision) []rootStep
	Provision     func(ctx context.Context, orchestrator *application.Orchestrator, loaded config.Loaded, plan domain.OperationPlan, provision *profiles.Provision, output io.Writer) (domain.AdapterResult, error)

	// Hold takes the yard's operation lock and HoldRegistrations the one of all
	// named-yard definitions.
	Hold              func(context.Context, config.Loaded) (func(), error)
	HoldRegistrations func(context.Context, config.Loaded) (func(), error)
}

// setupInputs are the captured owner configuration and sources of an operation.
type setupInputs interface {
	Binding() string
	Check(ctx context.Context, locked bool) error
}
