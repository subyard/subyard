package ports

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

var (
	ErrInstanceNotFound       = errors.New("instance not found")
	ErrIncusUnavailable       = errors.New("Incus is temporarily unavailable")
	ErrHostAddressUnavailable = errors.New("host proxy address is not available")
)

type ServerInfo struct {
	Environment   string   `json:"environment"`
	Version       string   `json:"version"`
	APIExtensions []string `json:"apiExtensions"`
}

type InstanceInfo struct {
	Name         string                       `json:"name"`
	Project      string                       `json:"project"`
	Type         domain.YardKind              `json:"type"`
	Status       string                       `json:"status"`
	Config       map[string]string            `json:"config"`
	Devices      map[string]map[string]string `json:"devices"`
	LocalConfig  map[string]string            `json:"localConfig,omitempty"`
	LocalDevices map[string]map[string]string `json:"localDevices,omitempty"`
}

func (instance InstanceInfo) EffectiveConfig(name string) (string, bool) {
	value, present := instance.Config[name]
	return value, present
}

type ReconcileState struct {
	ProjectConfig     map[string]string
	ProfileConfig     map[string]string
	ProfileDevices    map[string]map[string]string
	Instance          InstanceInfo
	HostPoolFound     bool
	HostNetworkFound  bool
	HostBridgeConfig  map[string]string
	HostNetworkStatus string
	ProjectFound      bool
	ProfileFound      bool
	InstanceFound     bool
	VolumeFound       bool
}

type Incus interface {
	Server(context.Context) (ServerInfo, error)
	Instance(context.Context, string, string) (InstanceInfo, error)
	ReconcileState(context.Context, string, string, string, string, string) (ReconcileState, error)
	Events(context.Context, []string) (<-chan domain.OperationEvent, <-chan error)
}

type InstanceConfigWriter interface {
	SetInstanceConfig(context.Context, string, string, map[string]string) error
}

// ProjectConfigWriter merges values into a project's config under its ETag.
type ProjectConfigWriter interface {
	SetProjectConfig(context.Context, string, map[string]string) error
}

// ProjectAdopter publishes assessed ownership without changing native policy.
type ProjectAdopter interface {
	AdoptProject(context.Context, string, map[string]string, map[string]string) error
}

// RegisteredInstanceAdopter publishes only exact assessed native metadata.
type RegisteredInstanceAdopter interface {
	AdoptRegisteredInstance(context.Context, InstanceInfo, map[string]string) error
}

// InstanceEntryRemover removes the local config keys and devices that selectEntries
// chooses from a fresh read, under that read's ETag. Nothing chosen writes nothing.
type InstanceEntryRemover interface {
	RemoveInstanceEntries(ctx context.Context, project, name string, selectEntries func(InstanceInfo) (keys, devices []string, err error)) error
}

type InstanceInventory interface {
	ListInstances(context.Context) ([]InstanceInfo, error)
}

type InstancePowerManager interface {
	SetInstancePower(context.Context, string, string, string, bool) error
}

type HostNetworkGuard interface {
	Check(context.Context, []string) error
}

type InstanceExecRequest struct {
	Command     []string
	Environment map[string]string
	Stdin       []byte
	User        uint32
	Group       uint32
	// MaxOutput keeps that many bytes of each output stream and drops the
	// rest; zero keeps everything.
	MaxOutput int
}

type InstanceExecResult struct {
	Stdout   []byte `json:"stdout,omitempty"`
	Stderr   []byte `json:"stderr,omitempty"`
	ExitCode int    `json:"exitCode"`
}

// GuestExitError certifies a native guest exit, not a transport failure.
type GuestExitError struct{ Code int }

func (failure *GuestExitError) Error() string {
	return fmt.Sprintf("instance command exited with status %d", failure.Code)
}

func (failure *GuestExitError) GuestExitCode() (int, bool) {
	return failure.Code, true
}

type InstanceExecutor interface {
	Exec(context.Context, string, string, InstanceExecRequest) (InstanceExecResult, error)
}

type InstanceStreamExecutor interface {
	StreamExec(context.Context, string, string, InstanceExecRequest, io.Reader) (InstanceExecResult, error)
}

type YardExecutor interface {
	Execute(context.Context, domain.Context, InstanceExecRequest) (InstanceExecResult, error)
	Stream(context.Context, domain.Context, InstanceExecRequest, io.Reader) (InstanceExecResult, error)
}

type InstanceDeviceManager interface {
	EnsureDiskDevice(context.Context, string, string, string, string, string) (bool, error)
	RemoveDevice(context.Context, string, string, string) (bool, error)
}

type DirectoryArchiver interface {
	Open(context.Context, string) (io.ReadCloser, error)
}

type ProjectExportStore interface {
	Publish(context.Context, string, []byte) (string, error)
}

// ProjectExportPreparer is a ProjectExportStore that can capture the exact
// destination of a project's next patch without creating it.
type ProjectExportPreparer interface {
	PrepareExport(projectID string) (PreparedProjectExport, error)
}

// PreparedProjectExport is the captured destination of one project patch.
type PreparedProjectExport interface {
	ProjectExportStore
	Path() string
	// Binding identifies the captured destination in an operation plan.
	Binding() string
	// Check refuses a destination that changed since it was captured.
	Check() error
}

type VSCode interface {
	Run(context.Context, ...string) ([]byte, error)
}

type ProjectStore interface {
	List(context.Context) ([]domain.ProjectRecord, error)
	Get(context.Context, string) (domain.ProjectRecord, error)
	Put(context.Context, domain.ProjectRecord) error
	Delete(context.Context, string) error
}

type ProjectObserver interface {
	Observe(context.Context, domain.Context, []domain.ProjectRecord, bool) (domain.ProjectObservation, error)
}

type ProjectMetadataConverger interface {
	ConvergeMetadata(context.Context, domain.Context, []domain.ProjectRecord) error
}

type StatusFactsReader interface {
	ReadStatusFacts(context.Context, domain.Context, bool) (domain.StatusFacts, error)
}

type SecurityChecker interface {
	CheckSecurity(context.Context, bool, bool) (string, error)
}

// SecurityFailureChecker is a SecurityChecker that also returns the message
// of each failure the check found, in its report order.
type SecurityFailureChecker interface {
	CheckSecurityFailures(context.Context, bool, bool) (string, []string, error)
}

type CredentialMetadataReader interface {
	ListMetadata(context.Context) ([]domain.CredentialMetadata, error)
}

type CredentialStatusReader interface {
	ReadCredentialStatus(context.Context) (domain.CredentialStatus, error)
}

type CredentialCrypto interface {
	Decrypt(context.Context, domain.CredentialMetadata, io.Writer) error
	Verify(context.Context, domain.CredentialMetadata) error
}

type Clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

type IDSource interface {
	NewID() string
}

type Prompter interface {
	Confirm(context.Context, domain.ConfirmationRequest) (bool, error)
}

// ConfigConsent is the guest state a confirmed configuration refresh may
// replace: the instance it observed and each destination's consent token. A
// nil consent is a refresh that plans itself and observes right before writing.
type ConfigConsent struct {
	InstanceUUID string              `json:"instance_uuid"`
	Files        []ConfigFileConsent `json:"files"`
}

type ConfigFileConsent struct {
	Destination string `json:"destination"`
	Token       string `json:"token"`
}

// ConfigApplier refreshes one yard's guest config files. A refresh that
// refuses files returns the writer's typed file refusals, which name the
// operator's next step, whether it ran in process or as a child.
type ConfigApplier interface {
	ApplyConfig(context.Context, string, *ConfigConsent) error
}

type AdapterRunner interface {
	Run(context.Context, domain.AdapterRequest, io.Reader) (domain.AdapterResult, string, error)
}

type ReconcileStageID string

const (
	ReconcileStageIncus           ReconcileStageID = "incus"
	ReconcileStageProject         ReconcileStageID = "project"
	ReconcileStageNetwork         ReconcileStageID = "network"
	ReconcileStageNetworkPolicy   ReconcileStageID = "network-policy"
	ReconcileStagePowerImport     ReconcileStageID = "power-import"
	ReconcileStageInstance        ReconcileStageID = "instance"
	ReconcileStageMounts          ReconcileStageID = "mounts"
	ReconcileStageProvision       ReconcileStageID = "provision"
	ReconcileStageTestVMs         ReconcileStageID = "test-vms"
	ReconcileStageSSH             ReconcileStageID = "ssh"
	ReconcileStageGitIdentity     ReconcileStageID = "git-identity"
	ReconcileStageProfileServices ReconcileStageID = "profile-services"
	ReconcileStageExtras          ReconcileStageID = "extras"
	ReconcileStagePower           ReconcileStageID = "power"
	ReconcileStageKeys            ReconcileStageID = "keys"
	ReconcileStageSecurity        ReconcileStageID = "security"
	ReconcileStageProfileRuntimes ReconcileStageID = "profile-runtimes"
	ReconcileStageFinalize        ReconcileStageID = "finalize"
	// ReconcileStageNetworkGuard migrates a released NetworkManager guard during update
	// activation; init converges the guard through the network stage instead.
	ReconcileStageNetworkGuard ReconcileStageID = "network-guard"
)

// StageNotStartedError is a stage update that failed before it replaced
// anything: the installed runtime is unchanged and keeps working.
type StageNotStartedError struct {
	Code  string
	Cause error
}

// Stable codes of StageNotStartedError, also recorded in the service history.
const (
	StagePackagesUnavailable   = "packages_unavailable"
	StageHostMemoryUnavailable = "host_memory_unavailable"
	StageEngineCopyFailed      = "engine_copy_failed"
	StageAcquireRunning        = "acquire_running"
)

// StageNotStartedReason names a code's failure without guest output.
func StageNotStartedReason(code string) string {
	switch code {
	case StagePackagesUnavailable:
		return "the packages for its update could not be downloaded"
	case StageHostMemoryUnavailable:
		return "the physical host memory source is unavailable or unsafe"
	case StageEngineCopyFailed:
		return "the new engine could not be copied into the yard"
	case StageAcquireRunning:
		return "test VMs were still being created when the wait for them ended"
	default:
		return "its update could not start"
	}
}

func (failure *StageNotStartedError) Error() string {
	return StageNotStartedReason(failure.Code) + ": " + failure.Cause.Error()
}

func (failure *StageNotStartedError) Unwrap() error { return failure.Cause }

type ReconcileStageRunner interface {
	CheckStage(context.Context, ReconcileStageID) (bool, error)
	ApplyStage(context.Context, ReconcileStageID) error
	VerifyStage(context.Context, ReconcileStageID) (bool, error)
}

// ReconcileStageObserver optionally retains finite facts from the same check.
type ReconcileStageObserver interface {
	ObserveStage(context.Context, ReconcileStageID) (ReconcileStageObservation, error)
}

type ReconcileStageObservation struct {
	Converged  bool
	Owner      string
	NativeExit int
	Reason     string
	// Diagnostics are readiness state of a converged stage that the operation
	// boundary renders, such as a setting that applies at the next start or a
	// profile declaration that this yard kind does not apply.
	// They are neither refusals nor warnings.
	Diagnostics []string
	// Advisories are closed warning codes of converged profiles; see
	// profile.ValidServiceAdvisory.
	Advisories []ProfileAdvisory
}

type ProfileAdvisory struct{ Owner, Code string }

type InitPlatform interface {
	ReconcileStageRunner
	Preflight(context.Context, bool) error
	ConfigsConverged(context.Context) (bool, error)
	RefreshConfigs(context.Context, *ConfigConsent) error
	ObserveProfileRuntimes(context.Context) (map[string]RuntimeObservation, error)
	ApplyProfileRuntime(context.Context, string, string, string, string) error
	ObserveInstalledRuntime(context.Context, string) (RuntimeObservation, error)
	InstalledRuntimePresence(context.Context, string) (RuntimePresence, error)
	ApplyInstalledRuntime(context.Context, string, string, string, string) error
	ProjectHooksApplicable(context.Context) (bool, error)
	RunProjectHooks(context.Context) error
	// RefreshProfiles is best effort: its error is only an init warning.
	RefreshProfiles(context.Context) error
	Teardown(context.Context) error
}

type RuntimeState string

// RuntimePresence binds public installed-leaf metadata without running readiness
// commands or importing credentials. Stopped guest leaves remain conservative.
type RuntimePresence struct {
	Preview, CCUsage, KeyTools, KeyTimer bool
	Actual                               string
}

const (
	RuntimeStateAbsent   RuntimeState = "absent"
	RuntimeStateDeferred RuntimeState = "deferred"
	RuntimeStateCurrent  RuntimeState = "current"
	RuntimeStateStale    RuntimeState = "stale"
)

// RuntimeObservation describes a declared profile hook's installed contract.
// A stopped yard defers observation without starting the instance.
type RuntimeObservation struct {
	State   RuntimeState `json:"state"`
	Actual  string       `json:"actual"`
	Desired string       `json:"desired"`
	// HookBinding is an optional owner-private native project-hook scope digest.
	HookBinding string `json:"hook_binding,omitempty"`
	// OwnershipAbsent proves no owned installation remains after convergence.
	// It is valid only for current, with the ordinary desired digest retained.
	OwnershipAbsent bool `json:"ownership_absent,omitempty"`
	// Consequence is an optional owner-stated effect of applying a stale contract,
	// such as a service restart. The approving plan discloses it.
	Consequence string `json:"consequence,omitempty"`
	// RootCommand is an optional owner-stated host command, words separated by
	// single spaces, that applying a stale contract runs through sudo. Release
	// activation refuses before any change when sudo cannot run without a
	// terminal, and names this command as the fix.
	RootCommand string `json:"root_command,omitempty"`
	// Diagnostics are source-owned public facts, independent of digest authority.
	Diagnostics *RuntimeDiagnostics `json:"diagnostics,omitempty"`
}

type RuntimeDiagnostics []RuntimeDiagnostic

type RuntimeDiagnostic struct {
	Parameter string `json:"parameter"`
	Installed string `json:"installed"`
	Desired   string `json:"desired"`
}

// PreparedSettingsCapture preserves independently verified applied inputs before
// desired configuration changes. Apply rechecks the exact native observation.
type PreparedSettingsCapture interface {
	Binding() string
	Apply(context.Context) error
}

type RemoteTransport interface {
	Call(context.Context, string, []byte) ([]byte, error)
}

type RemoteControl interface {
	Lookup(context.Context, string) (domain.RemoteRecord, bool, error)
	List(context.Context) ([]domain.RemoteRecord, error)
	ProbeOwner(context.Context, domain.RemoteSpec) (domain.RemoteInfo, error)
	ScanYardKeys(context.Context, domain.RemoteSpec, int) ([]domain.RemoteKey, error)
	RecordedYardKeys(context.Context, string) ([]domain.RemoteKey, error)
	Apply(context.Context, domain.RemotePrepared) (domain.RemoteResult, error)
}

type AuditSink interface {
	WriteAudit(context.Context, domain.OperationEvent) error
}

type EventSink interface {
	Publish(context.Context, domain.OperationEvent) error
}

// LocalInstallationAbsent reports whether a native port proves that the local
// host has no Incus installation, or that the installation owns no native state.
func LocalInstallationAbsent(port any) bool {
	probe, ok := port.(interface{ LocalInstallationAbsent() bool })
	return ok && probe.LocalInstallationAbsent()
}
