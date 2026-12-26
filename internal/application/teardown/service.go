// Package teardown removes yards from the host, one of them or all with their
// installation.
package teardown

import (
	"context"
	"io"

	"github.com/Subyard/Subyard/internal/application/sessions"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Service removes yards, or the whole installation with them.
type Service struct {
	Catalog config.Catalog
	// RepositoryRoot has the public assets a removal runs with and
	// DispatcherPath their engine; Program is the command's own name.
	RepositoryRoot, DispatcherPath, Program string
	Environment                             map[string]string
	Incus                                   ports.IncusReader
	Grants                                  func(domain.Context) sessions.SSHAgentGrants
	Network                                 func([]domain.Context) *yardnetwork.Service
	// CommandContext and AdapterContext are a yard's values for an adapter.
	CommandContext func(config.Loaded) map[string]string
	AdapterContext func(domain.Context) map[string]string
	// Peers are the registered local yards; Load reads one with the inputs of
	// the current yard's operation.
	Peers func(config.Loaded) ([]domain.Context, error)
	Load  func(name string, current config.Loaded) (config.Loaded, error)
	// CheckTarget refuses a yard whose native instance belongs to another one
	// and, with collisions, one that shares its instance with another yard.
	CheckTarget            func(ctx context.Context, loaded config.Loaded, collisions bool) error
	InstalledOwner         func(context.Context, config.Loaded) domain.YardOwner
	CredentialsInitialized func(config.Loaded) (bool, error)
	// ObserveProducers replaces the native inventory of host services when set.
	ObserveProducers func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error)
	Provenance       Provenance
	LookPath         func(string) (string, error)

	// NativeAdapters: the physical adapters change this host, which needs root.
	NativeAdapters    bool
	PrepareSudo       func(ctx context.Context, diagnostics io.Writer) error
	SudoPreauthorized func() bool
	ApplyEgress       func(context.Context) error
	Diagnostics       func(output io.Writer, text string)
	// RetirePending removes what waits for the init of a removed yard.
	RetirePending func(config.Loaded) error

	// Recovery is the directory of the full uninstall that this one resumes or
	// runs from; "" before one is saved. OwnerLock is the held owner lock.
	Recovery  string
	OwnerLock *uninstall.Tree
	// Retained continues a full uninstall with the assets saved in directory.
	Retained func(directory string) *Service
	// Runner runs the physical adapter with the settings of admitted.
	Runner          func(operationID string, admitted config.Loaded) ports.AdapterRunner
	RetireYardState func(ctx context.Context, dataHome string) (func(io.Writer), error)
}

// Provenance proves what an installation of an earlier release created.
type Provenance interface {
	// ProducerEvidence reads the host services that the sealed release recorded.
	ProducerEvidence(ctx context.Context, runtimeRoot string) (uninstall.ProducerEvidence, error)
	// VerifyLegacySource accepts only a sealed release that created unmarked projects.
	VerifyLegacySource(ctx context.Context, runtimeRoot string) error
}
