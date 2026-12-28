// Package setup initializes a yard: it assesses what a yard and its host still
// need, plans it for one approval and runs exactly that plan.
package setup

import (
	"context"
	"io"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Platform is the native platform of a yard on this host. A platform without
// it is supplied by a caller that owns its native observations.
type Platform interface {
	ports.InitPlatform
	// The With methods return the platform with one input changed.
	WithInitApproval(ports.InitApproval) Platform
	WithRootAuthorization(authorize func(ctx context.Context, why string) error) Platform
	WithRuntimePlan(RuntimePlan) Platform
	WithHookPlan(HookPlan) Platform
	// WithProbeOutput is for an observation that reads no operator input.
	WithProbeOutput(io.Writer) Platform
	WithSudoPreauthorized() Platform

	// Instances reads Incus; nil without it. ReconcileState is what it has of
	// this yard.
	Instances() ports.IncusReader
	ReconcileState(context.Context) (ports.ReconcileState, error)
	// Network is the network policy with its declarations; nil without one,
	// and HasNetworkPolicy is false without any.
	Network() *yardnetwork.Service
	HasNetworkPolicy() bool
	NetworkStage(context.Context) (yardnetwork.StagePlan, error)
	NetworkStageConverged(context.Context, yardnetwork.StagePlan) (bool, error)
	// ParallelReads says that stages read this host itself, so several can be
	// observed at once.
	ParallelReads() bool
	ObserveStage(context.Context, ports.ReconcileStageID) (ports.ReconcileStageObservation, error)
	StageRoot(context.Context, ports.ReconcileStageID) string

	PrepareProfileRuntimes(ctx context.Context, unavailable, reconstruct bool, dependent ...bool) (RuntimePlan, error)
	DeferredIdentityRuntimes() (RuntimePlan, error)
	CheckProfileRuntimePlan(context.Context) error
	PreparedProfileRuntimesConverged(RuntimePlan) bool
	CheckedProfileRuntimesConverged(RuntimePlan) bool
	PrepareProjectHooks(ctx context.Context, unavailable bool, temporaryPower ...bool) (HookPlan, error)
	CheckProjectHookPlan(ctx context.Context, beforeWrites bool) error
	PrepareProjectMetadata(context.Context) error
	ProfileProvisionReady(ctx context.Context, profile string) (bool, any, error)

	// What a pending stage changes beyond its label.
	ExtrasDetachPlanned(context.Context) (ExtrasDetach, error)
	RouteMountsRemoved(context.Context) ([]string, error)
	CoreKVMDetached(context.Context) bool
	IntentionallyStopped(context.Context) bool
	IncusStagePackages() ([]string, error)
	BridgeFirewallConversion(context.Context) (BridgeConversion, error)

	// LegacyIntegrations is the first adoption of agent files that this plan
	// would make; PrepareLegacyIntegrationAdoption permits it.
	LegacyIntegrations(context.Context) (IntegrationAdoption, error)
	PrepareLegacyIntegrationAdoption(context.Context) (Platform, IntegrationAdoption, error)
	IntegrationOwnershipNotices(context.Context) ([]string, error)

	// InspectYardAdoption accepts an interrupted initialization with initProven.
	InspectYardAdoption(ctx context.Context, initProven bool) (ports.ReconcileState, []ports.TeardownResource, map[string]string, map[string]string, error)
	YardAdoptionProjects(context.Context, ports.InstanceInfo) ([]domain.ProjectRecord, error)

	PrepareDeveloperIdentity(ctx context.Context, recovery ...bool) (IdentityPlan, error)
	PrepareDeveloperIdentityProof(ctx context.Context, proof, binding string) (IdentityPlan, error)
	AdvanceDeveloperIdentity(context.Context, IdentityPlan) error
	FinishDeveloperIdentity(context.Context, IdentityPlan) error
	VerifyCompletedDeveloperIdentity(ctx context.Context, proof, binding string) error
	VerifiedAppliedDeveloperIdentity(context.Context) (string, int, error)
	DeveloperIdentityObservationBinding(context.Context) (source, uuid string, err error)
	RunMigrationPhysicalLifecycle(ctx context.Context, action string) error
}

// RuntimePlan is the platform's plan of profile runtimes.
type RuntimePlan interface {
	ports.InitPlan
	OperationSteps(target string) []domain.OperationStep
	Consequences() []string
}

// HookPlan is the platform's plan of project hooks and project metadata.
type HookPlan interface {
	ports.InitPlan
	OperationStep(target string) domain.OperationStep
	MetadataOperationStep(target string) *domain.OperationStep
	HasMetadataRepair() bool
	NoProjectHookWork() bool
	CaptureOwnerProjects([]domain.ProjectRecord)
	CheckContinuationScope(current ports.InitPlan) error
}

// IdentityPlan is the platform's plan of a developer account rename.
type IdentityPlan interface {
	ports.InitPlan
	Description() string
	CompletionProof() string
	IntegrationOwnershipNotices(context.Context) ([]string, error)
}

// IntegrationAdoption names the agent files that a first adoption takes under
// integration management, with their fingerprint; "" adopts none. Binding is
// the whole integration plan it belongs to.
type IntegrationAdoption struct {
	Paths                []string
	Fingerprint, Binding string
}

// AdoptsIntegrations reports a persistent, ordinary yard selection: only one
// can authorize first-inventory adoption.
func AdoptsIntegrations(selection config.IntegrationSelection) bool {
	return selection.Present && selection.AllowsCodingTools && selection.Provenance.Scope != "command"
}

// ExtrasDetach is the device loss of a pending extras stage. Unverified means
// the instance could not be read: the stage then detaches any attached yx-*
// device that no selected profile requests, and Devices is empty.
type ExtrasDetach struct {
	Devices    []string
	Unverified bool
}

// BridgeConversion is init's assessment of the nested host bridge's IPv4 filter.
type BridgeConversion int

const (
	BridgeConversionNone BridgeConversion = iota
	// BridgeConversionPossible: the host is nested and the bridge could not be
	// read, so the installer may still convert an owned bridge.
	BridgeConversionPossible
	BridgeConversionNeeded
)
