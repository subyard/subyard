package reconcileruntime

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/adapters/securityruntime"
	"github.com/Subyard/Subyard/internal/adapters/testvmsruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/operatoraccess"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/sshidentity"
	"github.com/Subyard/Subyard/internal/sshrelay"
	"github.com/Subyard/Subyard/internal/systemdunit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"golang.org/x/term"
)

type YardNetworkPolicy interface {
	Check(context.Context, yardnetwork.Yard) error
	Ensure(context.Context, yardnetwork.Yard) error
	WithStart(context.Context, yardnetwork.Yard, func() error) error
}

// networkStagePlanner plans and applies the network-policy stage of yard init.
type networkStagePlanner interface {
	PlanStage(context.Context, yardnetwork.Yard) (yardnetwork.StagePlan, error)
	EnsureInit(context.Context, yardnetwork.Yard) error
}

// NetworkStage plans the network-policy stage for this yard: what it saves
// and whether it turns isolation on for a new host. A policy without the
// planner reports the drift of its start check as work.
func (runtime Runtime) NetworkStage(ctx context.Context) (yardnetwork.StagePlan, error) {
	if planner, ok := runtime.NetworkPolicy.(networkStagePlanner); ok {
		return planner.PlanStage(ctx, runtime.networkPolicyYard())
	}
	err := runtime.NetworkPolicy.Check(ctx, runtime.networkPolicyYard())
	// Host egress rules behind the policy are drift that the stage applies.
	if errors.Is(err, yardnetwork.ErrNotConverged) || errors.Is(err, yardnetwork.ErrEgressNotConverged) {
		return yardnetwork.StagePlan{Work: true}, nil
	}
	return yardnetwork.StagePlan{Refusal: err}, nil
}

// NetworkStageConverged is the network-policy stage's convergence from its
// plan, with every refusal of the plan.
func (runtime Runtime) NetworkStageConverged(ctx context.Context, stage yardnetwork.StagePlan) (bool, error) {
	if err := domain.CollectRefusals(stage.Bridge, stage.Refusal); err != nil {
		return false, err
	}
	ctx = readOnlyProbeContext(ctx)
	drift, routeErr := runtime.previewRouteDrift(ctx, runtime.previewHost(ctx))
	return !stage.Work && !drift && routeErr == nil, routeErr
}

type vmIPv4Pinner interface {
	PinVMIPv4(context.Context, yardnetwork.Yard, bool) (bool, error)
}

// IncusReader is the required read-only Incus surface for reconciliation and reset.
type IncusReader = ports.IncusReader

type Runtime struct {
	// appliedIntegrationInspection inspects committed consumers for passive
	// release admission (AppliedIntegrationPlan, WithInstalledConfiguration).
	appliedIntegrationInspection bool
	profileDiagnostics           bool
	persistProjection            map[string]string
	// installedPreviewPort is the port that the installed guest projection read.
	installedPreviewPort string
	// InitProven lets yard adoption accept an interrupted initialization.
	InitProven     bool
	RepositoryRoot string
	// LogicalRepositoryRoot labels durable recipes while RepositoryRoot may be
	// the helper's own retained descriptor used only for physical source reads.
	LogicalRepositoryRoot string
	// SourceReader replaces the read of a desired asset, for example with bytes an
	// operation already captured; nil uses normal asset policy.
	SourceReader func(config.MaterializedAsset) ([]byte, error)
	// PreparedSources marks sources that a planned publication would write. No
	// product operation sets it; nil means every source is a native file.
	PreparedSources *config.ProspectiveFiles
	// TeardownResources is the approved pre-consent reset inventory; nil is unprepared.
	TeardownResources []ports.TeardownResource
	TeardownServices  []uninstall.RecoveryService
	TeardownArtifacts []ports.TeardownArtifact
	// Profiles is the immutable per-operation profile snapshot when supplied by
	// the caller. Nil falls back to loading the shipped declarations from disk.
	Profiles     []profile.Definition
	Integrations []profile.IntegrationDefinition
	// RuntimePlan retains the individual native contracts approved before init.
	RuntimePlan               *ProfileRuntimePlan
	HookPlan                  *ProjectHookPlan
	projectMetadataProjection []byte
	Environment               []string
	// FromUpdate marks stages applied by yard update, so their next steps name the update.
	FromUpdate bool
	// AdoptLegacyIntegrations permits one initial, exact ownership adoption during
	// a reviewed init plan. Ordinary integration commands leave it false.
	AdoptLegacyIntegrations bool
	// Release activation only finishes an already committed persist
	// transfer; a new adoption stays pending configuration for yard init.
	PersistFinishOnly bool
	// UnreadInstalled are installed integrations this release cannot read.
	// The installed view keeps their records for yard init to retire.
	UnreadInstalled []string
	// ApprovedPersist, when set, is the persist observation fingerprint that an
	// init plan disclosed and the operator confirmed ("" when it disclosed no
	// transfer). Execution refuses a fresh transfer that differs from it.
	ApprovedPersist *string
	// LegacyIntegrationFingerprint binds the reviewed initial adoption until its
	// first inventory publication. Retries with established evidence ignore it.
	LegacyIntegrationFingerprint string
	// LaunchEnvironment retains unresolved caller inputs separately from yard settings.
	LaunchEnvironment []string
	// InitProfile preserves the explicitly selected profile.
	InitProfile string
	// ProvisionProfile retains composed provisioning selection.
	ProvisionProfile string
	// ResourceCommand and ResourceArguments retain validated resource bring-up.
	ResourceCommand   string
	ResourceArguments []string
	Stdin             io.Reader
	Stdout            io.Writer
	Stderr            io.Writer
	Incus             IncusReader
	ConfigWriter      ports.InstanceConfigWriter
	Executor          ports.InstanceExecutor
	Yard              domain.Context
	PowerYards        []domain.Context
	SRVPool           string
	SRVVolume         string
	HostDeviceRoot    string
	// ProcRoot replaces /proc for the host's user namespace map when supplied.
	ProcRoot      string
	NetworkPolicy YardNetworkPolicy
	// AuthorizeRoot asks for root right before a stage step that needs it and
	// names the step. Set it through WithRootAuthorization.
	AuthorizeRoot func(ctx context.Context, why string) error
	rootGranted   *atomic.Bool
	// rootRefusal is the file in which a script records root work it was refused.
	rootRefusal string
	// ACLToolsAvailable overrides the native read-only prerequisite probe when supplied.
	ACLToolsAvailable func() (bool, error)
}

type readOnlyProbeKey struct{}

func readOnlyProbeContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyProbeKey{}, struct{}{})
}

func (runtime Runtime) CheckStage(ctx context.Context, stage ports.ReconcileStageID) (bool, error) {
	ctx = readOnlyProbeContext(ctx)
	var err error
	switch stage {
	case ports.ReconcileStageProject:
		return runtime.projectConverged(ctx)
	case ports.ReconcileStageInstance:
		return runtime.instanceConverged(ctx, nil)
	case ports.ReconcileStageMounts:
		return runtime.mountsConverged(ctx)
	case ports.ReconcileStagePowerImport:
		return runtime.powerImportsConverged(ctx)
	case ports.ReconcileStageGitIdentity:
		return runtime.gitIdentityConverged(ctx)
	case ports.ReconcileStageNetwork:
		err = runtime.runObservedPowerScript(ctx, nil, true, "06-network.sh", "--check")
	case ports.ReconcileStageNetworkPolicy:
		if runtime.NetworkPolicy == nil {
			return false, errors.New("yard network policy service is required")
		}
		stage, err := runtime.NetworkStage(ctx)
		if err != nil {
			return false, err
		}
		return runtime.NetworkStageConverged(ctx, stage)
	case ports.ReconcileStagePower, ports.ReconcileStageFinalize:
		return runtime.powerReadyForFinalize(ctx)
	case ports.ReconcileStageNetworkGuard:
		return hostruntime.NetworkManagerGuardCurrent(networkManagerGuardPath)
	case ports.ReconcileStageTestVMs:
		return runtime.testVMsConverged(ctx)
	case ports.ReconcileStageKeys:
		return runtime.keysConverged(ctx)
	case ports.ReconcileStageProfileServices:
		return runtime.profileServicesConverged(ctx)
	case ports.ReconcileStageSSH:
		return runtime.sshConverged(ctx, false)
	case ports.ReconcileStageProvision:
		return runtime.provisionConverged(ctx)
	case ports.ReconcileStageIncus:
		return runtime.incusConverged(ctx)
	case ports.ReconcileStageExtras:
		desired, desiredErr := runtime.extrasContext()
		if desiredErr != nil {
			return false, desiredErr
		}
		state, observeErr := runtime.reconcileState(ctx)
		if observeErr != nil {
			return false, observeErr
		}
		if !state.InstanceFound {
			return false, nil
		}
		policyErr := runtime.extrasNativePolicy(state, desired, true, nil)
		return policyErr == nil, nil
	case ports.ReconcileStageSecurity:
		return runtime.securityConverged(ctx)
	case ports.ReconcileStageProfileRuntimes:
		observations, err := runtime.ObserveProfileRuntimes(ctx)
		if err != nil {
			return false, err
		}
		return runtime.profileRuntimesConverged(observations), nil
	default:
		return false, fmt.Errorf("unknown reconcile stage %q", stage)
	}
	return probeConverged(err)
}

// PreparedProfileRuntimesConverged reads only the initial captured contracts.
// Fresh approval and execution checks must continue to observe native state.
func (runtime Runtime) PreparedProfileRuntimesConverged(plan *ProfileRuntimePlan) bool {
	return runtime.profileRuntimesConverged(plan.approved)
}

func (runtime Runtime) profileRuntimesConverged(observations map[string]ports.RuntimeObservation) bool {
	activationIDs := make([]string, 0, len(observations))
	for activationID := range observations {
		activationIDs = append(activationIDs, activationID)
	}
	sort.Strings(activationIDs)
	for _, activationID := range activationIDs {
		observation := observations[activationID]
		if observation.State == ports.RuntimeStateDeferred {
			runtime.reportProfileRuntimeDeferred(activationID, observation)
		}
		if observation.State == ports.RuntimeStateStale {
			return false
		}
	}
	return true
}

func (runtime Runtime) ObserveStage(ctx context.Context, stage ports.ReconcileStageID) (ports.ReconcileStageObservation, error) {
	if stage == ports.ReconcileStageProfileServices {
		return runtime.observeProfileServices(ctx, false)
	}
	if stage == ports.ReconcileStageInstance {
		var diagnostics []string
		converged, err := runtime.instanceConverged(readOnlyProbeContext(ctx), &diagnostics)
		if !converged {
			diagnostics = nil
		}
		return ports.ReconcileStageObservation{Converged: converged, Diagnostics: diagnostics}, err
	}
	converged, err := runtime.CheckStage(ctx, stage)
	observation := ports.ReconcileStageObservation{Converged: converged}
	if err == nil && stage == ports.ReconcileStageExtras {
		var requests profileRequests
		requests, err = runtime.profileRequests()
		observation.Diagnostics = requests.diagnostics
	}
	return observation, err
}

func (runtime Runtime) ApplyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	// The parts of provision and profile-runtimes ask themselves, once their
	// need is known.
	if runtime.AuthorizeRoot != nil && stage != ports.ReconcileStageProvision && stage != ports.ReconcileStageProfileRuntimes {
		if err := runtime.authorizeRoot(ctx, runtime.StageRoot(ctx, stage)); err != nil {
			return err
		}
	}
	return runtime.askUnforeseenRoot(ctx, func(runtime Runtime) error { return runtime.applyStage(ctx, stage) })
}

func (runtime Runtime) applyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	switch stage {
	case ports.ReconcileStageProject:
		return runtime.runScript(ctx, runtime.Stderr, "02-create-project.sh", "--yes")
	case ports.ReconcileStageInstance:
		return runtime.applyInstanceStage(ctx)
	case ports.ReconcileStageMounts:
		return runtime.runScript(ctx, runtime.Stderr, "05-mount-host-paths.sh", "--yes")
	case ports.ReconcileStagePowerImport:
		return runtime.importPowerState(ctx)
	case ports.ReconcileStageGitIdentity:
		return runtime.applyGitIdentity(ctx)
	case ports.ReconcileStageNetwork:
		operator, err := runtime.operatorIdentity()
		if err != nil {
			return err
		}
		arguments := []string{"--yes", "--operator-uid=" + operator.Uid}
		if runtime.FromUpdate {
			arguments = append(arguments, "--from-update")
		}
		return runtime.runScriptEnvironment(ctx, runtime.Stderr,
			map[string]string{"SUBYARD_USER": operator.Username}, "06-network.sh", arguments...)
	case ports.ReconcileStageNetworkPolicy:
		if runtime.NetworkPolicy == nil {
			return errors.New("yard network policy service is required")
		}
		if err := runtime.preparePreviewRoute(ctx, runtime.previewHost(ctx)); err != nil {
			return err
		}
		if planner, ok := runtime.NetworkPolicy.(networkStagePlanner); ok {
			return runtime.ensureNetworkPolicyWith(ctx, planner.EnsureInit)
		}
		return runtime.ensureNetworkPolicy(ctx)
	case ports.ReconcileStagePower:
		return runtime.ApplyHostPowerRuntime(ctx)
	case ports.ReconcileStageNetworkGuard:
		operator, err := runtime.operatorIdentity()
		if err != nil {
			return err
		}
		return runtime.runScriptEnvironment(ctx, runtime.Stderr, map[string]string{"SUBYARD_USER": operator.Username}, "install-power-reconciler.sh", "--guard-only", "--yes")
	case ports.ReconcileStageFinalize:
		return runtime.finalizePowerState(ctx)
	case ports.ReconcileStageTestVMs:
		return runtime.ApplyTestVMBrokerRuntime(ctx)
	case ports.ReconcileStageKeys:
		if err := runtime.runScript(ctx, runtime.Stderr, "install-key-tools.sh", "--yes"); err != nil {
			return err
		}
		credentials, err := runtime.credentialRuntime()
		if err != nil {
			return err
		}
		if err := credentials.Initialize(ctx); err != nil {
			return err
		}
		return runtime.runScript(ctx, runtime.Stderr, "install-keys-auto-sync.sh", "--yes")
	case ports.ReconcileStageProfileServices:
		return runtime.runScript(ctx, runtime.Stderr, "profile-services.sh", "--yes")
	case ports.ReconcileStageSSH:
		if err := runtime.runScript(ctx, runtime.Stderr, "07-ssh-access.sh", "--yes"); err != nil {
			return err
		}
		return runtime.renewAccess(ctx)
	case ports.ReconcileStageProvision:
		if err := runtime.ProvisionBase(ctx); err != nil {
			return err
		}
		// Native runtimes can consume the canonical authenticated SSH transport.
		// Base provisioning supplies the guest user/server before its existing owner runs.
		if err := runtime.ApplyStage(ctx, ports.ReconcileStageSSH); err != nil {
			return err
		}
		if err := runtime.applyProfileRuntimes(ctx); err != nil {
			return err
		}
		return runtime.withPromptSudoGrant(ctx, func() error {
			plan, err := runtime.IntegrationPlan(ctx)
			if err != nil {
				return err
			}
			return runtime.ApplyIntegrations(ctx, plan)
		})
	case ports.ReconcileStageIncus:
		return runtime.installIncus(ctx)
	case ports.ReconcileStageExtras:
		desired, err := runtime.extrasContext()
		if err != nil {
			return err
		}
		return runtime.runScriptEnvironment(ctx, runtime.Stderr, desired,
			"09-yard-extras.sh", "--yes")
	case ports.ReconcileStageSecurity:
		_, err := runtime.securityRuntime().CheckSecurity(ctx, true, false)
		return err
	case ports.ReconcileStageProfileRuntimes:
		return runtime.applyProfileRuntimes(ctx)
	default:
		return fmt.Errorf("unknown reconcile stage %q", stage)
	}
}

// ProvisionBase installs the generic guest substrate without entering profile,
// integration or project-hook reconciliation. Callers may restore project data
// before continuing with the ordinary provision stage.
func (runtime Runtime) ProvisionBase(ctx context.Context) error {
	endpoint, err := runtime.preparePreview(ctx)
	if err != nil {
		return err
	}
	return runtime.runScriptEnvironment(ctx, runtime.Stderr,
		map[string]string{"SUBYARD_PREVIEW_ENDPOINT": string(endpoint)},
		"04-provision-subyard.sh", "--yes")
}

func (runtime Runtime) VerifyStage(ctx context.Context, stage ports.ReconcileStageID) (bool, error) {
	switch stage {
	case ports.ReconcileStageProfileServices:
		observation, err := runtime.observeProfileServices(ctx, true)
		return observation.Converged, err
	case ports.ReconcileStageNetwork:
		return runtime.observedPowerScriptConverged(ctx, true, "06-network.sh", "--verify")
	case ports.ReconcileStageTestVMs:
		return runtime.testVMsConverged(ctx)
	case ports.ReconcileStageKeys:
		return runtime.keysConverged(ctx)
	case ports.ReconcileStageSSH:
		return runtime.sshConverged(ctx, false)
	case ports.ReconcileStageProvision:
		return runtime.provisionConverged(ctx)
	case ports.ReconcileStagePower:
		return runtime.verifyPowerReconciler(ctx)
	case ports.ReconcileStageNetworkGuard:
		return hostruntime.NetworkManagerGuardCurrent(networkManagerGuardPath)
	case ports.ReconcileStageFinalize:
		return runtime.powerReadyForFinalize(ctx)
	default:
		return runtime.CheckStage(ctx, stage)
	}
}

// VerifyStageWithDiagnostic is used at the post-apply boundary, where remaining
// drift is a failure and its observed reason must reach the operator.
func (runtime Runtime) VerifyStageWithDiagnostic(ctx context.Context, stage ports.ReconcileStageID) (bool, error) {
	if stage == ports.ReconcileStageTestVMs {
		return runtime.testVMsReadiness(ctx, true)
	}
	if stage == ports.ReconcileStageProvision {
		return runtime.provisionReadiness(ctx, true)
	}
	if stage == ports.ReconcileStageSSH {
		return runtime.sshConverged(ctx, true)
	}
	return runtime.VerifyStage(ctx, stage)
}

func (runtime Runtime) scriptConverged(ctx context.Context, name string, arguments ...string) (bool, error) {
	return probeConverged(runtime.runScript(ctx, nil, name, arguments...))
}

func probeConverged(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func (runtime Runtime) vmPageReporting() (bool, error) {
	if runtime.environmentValue("VM_FREE_PAGE_REPORTING") != "1" {
		return false, nil
	}
	if runtime.Yard.YardKind != domain.YardVM {
		return false, errors.New("VM_FREE_PAGE_REPORTING requires YARD_KIND=vm")
	}
	return true, nil
}

// vmRawQEMUDeferred is the readiness diagnostic of a VM that keeps a previous
// owner raw.qemu.conf until QEMU starts again.
const vmRawQEMUDeferred = "headless VM device policy applies at the next yard start"

// vmRawQEMUPolicy refuses every foreign raw QEMU override of the VM or its
// project default profile together; such values are never overwritten. An
// owner value that differs from the target is converged while QEMU runs or the
// yard is intentionally stopped: Incus refuses the change on a running VM, and
// the next product start writes it (deferred). Only an explicit reporting
// opt-in still needs the existing restart, because its guest check depends on
// the property. Any other stopped VM converges through init, which writes the
// value without a restart.
func (runtime Runtime) vmRawQEMUPolicy(state ports.ReconcileState, reporting bool) (converged, deferred bool, err error) {
	var refusals []error
	for _, key := range slices.Sorted(maps.Keys(state.ProfileConfig)) {
		if strings.HasPrefix(key, "raw.qemu") && state.ProfileConfig[key] != "" {
			refusals = append(refusals, fmt.Errorf("unexpected inherited %s in VM project %s", key, runtime.Yard.IncusProject))
		}
	}
	for _, finding := range domain.VMRawQEMURefusals(state.Instance.Config, state.Instance.LocalConfig) {
		refusals = append(refusals, errors.New(finding))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return false, false, err
	}
	current := state.Instance.LocalConfig["raw.qemu.conf"]
	if runtime.environmentValue("SUBYARD_PRESERVE_VM_REPORTING") == "1" && domain.VMRawQEMUReporting(current) {
		return true, current != domain.VMRawQEMUConfig(true), nil
	}
	if target, _ := domain.VMRawQEMUTarget(current, reporting); current == target {
		return true, false, nil
	}
	if reporting && !domain.VMRawQEMUReporting(current) {
		return false, false, nil
	}
	if strings.EqualFold(state.Instance.Status, "running") ||
		strings.EqualFold(state.Instance.Status, "stopped") && instanceIntentionallyStopped(state.Instance) {
		return true, true, nil
	}
	return false, false, nil
}

func (runtime Runtime) projectConverged(ctx context.Context) (bool, error) {
	reporting, err := runtime.vmPageReporting()
	if err != nil {
		return false, err
	}
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.ProjectFound {
		return false, err
	}
	if state.ProjectConfig["user.subyard.installation"] == domain.AdoptedInstallation && state.ProjectConfig["user.subyard.adopted_uuid"] == "" {
		return false, errors.New("adopted project native identity is incomplete or changed")
	}
	if _, present := state.ProjectConfig["user.subyard.adopted_uuid"]; present && state.ProjectConfig["user.subyard.installation"] == "1" {
		return false, errors.New("project has conflicting creation and adoption ownership")
	}
	if runtime.environmentValue("SUBYARD_HOME") == "" || runtime.environmentValue("SUBYARD_CONFIG_HOME") == "" ||
		(state.ProjectConfig["user.subyard.installation"] != "1" && state.ProjectConfig["user.subyard.installation"] != domain.AdoptedInstallation) ||
		state.ProjectConfig["user.subyard.operator_uid"] != strconv.Itoa(os.Getuid()) ||
		state.ProjectConfig["user.subyard.data_home"] != runtime.environmentValue("SUBYARD_HOME") ||
		state.ProjectConfig["user.subyard.config_home"] != runtime.environmentValue("SUBYARD_CONFIG_HOME") {
		return false, nil
	}
	lowLevel := reporting || runtime.Yard.YardKind == domain.YardVM
	current := state.Instance.LocalConfig["raw.qemu.conf"]
	target, owned := domain.VMRawQEMUTarget(current, false)
	if runtime.Yard.YardKind == domain.YardVM && state.InstanceFound && owned && current != target &&
		state.ProjectConfig["restricted.virtual-machines.lowlevel"] != "allow" {
		// A converged VM with a previous owner value gets the grant at its
		// next product start. Instance reconciliation needs the grant now.
		converged, err := runtime.instanceConverged(readOnlyProbeContext(ctx), nil)
		if err != nil {
			return false, err
		}
		lowLevel = !converged
	}
	return runtime.projectPolicyConverged(state, lowLevel), nil
}

// lowLevel requires the VM low-level grant that the owner raw.qemu.conf needs.
func (runtime Runtime) projectPolicyConverged(state ports.ReconcileState, lowLevel bool) bool {
	wantInterception := "block"
	if runtime.Yard.NestedE2EVMs {
		wantInterception = "allow"
	}
	want := map[string]string{
		"restricted":                         "true",
		"restricted.containers.nesting":      "allow",
		"restricted.containers.privilege":    "unprivileged",
		"restricted.containers.interception": wantInterception,
		"restricted.devices.disk":            "allow",
		"restricted.devices.disk.paths":      "",
		"restricted.devices.unix-char":       "allow",
		"restricted.devices.proxy":           "allow",
	}
	for key, value := range want {
		if state.ProjectConfig[key] != value {
			return false
		}
	}
	if lowLevel && state.ProjectConfig["restricted.virtual-machines.lowlevel"] != "allow" {
		return false
	}
	_, root := state.ProfileDevices["root"]
	_, network := state.ProfileDevices["eth0"]
	return state.ProfileFound && root && network
}

// vmIPv4PollInterval separates guest address observations while a booted VM
// configures its network.
var vmIPv4PollInterval = time.Second

// pinVMIPv4AfterBoot pins the address of a VM that has just booted. Its guest
// may still be configuring its network, so it waits within one bounded
// deadline, SUBYARD_VM_IPV4_TIMEOUT seconds (60 by default) as for the shell
// address wait, and fails closed naming the last observation.
func (runtime Runtime) pinVMIPv4AfterBoot(ctx context.Context, pinner vmIPv4Pinner) error {
	timeout := 60 * time.Second
	if value := runtime.environmentValue("SUBYARD_VM_IPV4_TIMEOUT"); value != "" {
		seconds, err := strconv.Atoi(value)
		if err != nil || seconds < 1 || strconv.Itoa(seconds) != value {
			return errors.New("SUBYARD_VM_IPV4_TIMEOUT must be a positive whole number of seconds")
		}
		timeout = time.Duration(seconds) * time.Second
	}
	started := time.Now()
	deadline := started.Add(timeout)
	for {
		// Each probe has only the remaining budget; a result after the deadline is late.
		probe, cancel := context.WithDeadline(ctx, deadline)
		pinned, err := pinner.PinVMIPv4(probe, runtime.networkPolicyYard(), true)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		late := !time.Now().Before(deadline)
		switch {
		case err == nil && pinned && !late:
			return nil
		case err == nil && !pinned:
			return errors.New("VM IPv4 was not pinned after its guarded boot")
		case err == nil:
			err = errors.New("the address was confirmed only after the deadline")
		case !late && !errors.Is(err, yardnetwork.ErrVMIPv4Pending):
			return err
		}
		if late {
			return fmt.Errorf("VM %s/%s has no pinnable IPv4 address after %s: %w; check the guest network with yard -Y %s shell, then rerun yard -Y %s init",
				runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, time.Since(started).Round(time.Second), err, runtime.Yard.YardName, runtime.Yard.YardName)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(vmIPv4PollInterval, time.Until(deadline))):
		}
	}
}

// instanceConverged appends readiness diagnostics of a converged instance to
// diagnostics when it is not nil; the operation boundary renders them.
func (runtime Runtime) instanceConverged(ctx context.Context, diagnostics *[]string) (bool, error) {
	reporting, err := runtime.vmPageReporting()
	if err != nil {
		return false, err
	}
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	appArmorDisabled := false
	if runtime.Yard.YardKind == domain.YardContainer {
		appArmorDisabled, err = runtime.incusAppArmorDisabled(ctx)
		if err != nil {
			return false, err
		}
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.InstanceFound || !state.VolumeFound {
		return false, err
	}
	// The device boundary and the raw QEMU policy are independent findings of
	// the same read, so both refusals are reported together.
	bounded, boundaryErr := runtime.vmDeviceBoundary(state)
	rawConverged, deferred, rawErr := true, false, error(nil)
	if runtime.Yard.YardKind == domain.YardVM {
		rawConverged, deferred, rawErr = runtime.vmRawQEMUPolicy(state, reporting)
	}
	if err := domain.CollectRefusals(boundaryErr, rawErr); err != nil || !bounded || !rawConverged {
		return false, err
	}
	if deferred && diagnostics != nil {
		*diagnostics = append(*diagnostics, vmRawQEMUDeferred)
	}
	for key, want := range map[string]string{"limits.cpu": runtime.environmentValue("LIMITS_CPU"),
		"limits.memory": runtime.environmentValue("LIMITS_MEMORY")} {
		if want != "" && state.Instance.LocalConfig[key] != want {
			return false, nil
		}
	}
	if want := runtime.environmentValue("VM_CPU_WEIGHT"); want != "" && state.Instance.LocalConfig["user.subyard.vm_cpu_weight"] != want {
		return false, nil
	}
	if state.Instance.Config["user.subyard.vm_cpu_weight"] != "" {
		scheduler, ok := runtime.Incus.(interface {
			VMCPUConverged(context.Context, string, string, bool) (bool, error)
		})
		if !ok {
			return false, errors.New("native VM host CPU scheduling is unavailable")
		}
		ready, err := scheduler.VMCPUConverged(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, false)
		if err != nil || !ready {
			return false, err
		}
	}
	if runtime.environmentValue("VM_PIN_IPV4") == "1" {
		if runtime.Yard.YardKind != domain.YardVM {
			return false, errors.New("VM_PIN_IPV4 requires YARD_KIND=vm")
		}
		pinner, ok := runtime.Incus.(vmIPv4Pinner)
		if !ok {
			return false, errors.New("native VM IPv4 pinning is unavailable")
		}
		pinned, err := pinner.PinVMIPv4(ctx, runtime.networkPolicyYard(), false)
		if err != nil || !pinned {
			return false, err
		}
	} else if runtime.Yard.YardKind == domain.YardVM && state.Instance.Devices["eth0"]["ipv4.address"] == "" {
		return false, nil
	}
	switch {
	case strings.EqualFold(state.Instance.Status, "running"):
		if reporting {
			if err := runtime.runScript(ctx, io.Discard, "03-create-subyard.sh", "--check-page-reporting-guest"); err != nil {
				var exit *exec.ExitError
				if errors.As(err, &exit) && exit.ExitCode() == 10 {
					return false, nil
				}
				return false, fmt.Errorf("VM Free Page Reporting guest check: %w", err)
			}
		}
	case strings.EqualFold(state.Instance.Status, "stopped"):
		// A completed desired=stopped yard is intentionally idle. Every other stopped state
		// needs the existing instance stage to enter its guarded temporary-power fence before
		// provision/SSH and the other live reconciliation stages run.
		if !instanceIntentionallyStopped(state.Instance) {
			return false, nil
		}
	default:
		return false, nil
	}
	pool, volume := runtime.volumeNames()
	devices := state.Instance.LocalDevices
	srv, exists := devices["srv"]
	wantPath := "/srv"
	if runtime.environmentValue("SRV_VOLUME_TYPE") == "block" {
		wantPath = ""
	}
	if !exists || srv["source"] != volume || srv["path"] != wantPath || srv["pool"] != pool {
		return false, nil
	}
	if runtime.environmentValue("SRV_VOLUME_TYPE") == "block" {
		if err := runtime.runScript(ctx, runtime.Stderr, "03-create-subyard.sh", "--check-vm-storage"); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 10 {
				return false, nil
			}
			return false, err
		}
	}
	routes, err := runtime.serviceRouteMounts()
	if err != nil {
		return false, err
	}
	for name, want := range routes {
		if !maps.Equal(devices[name], want) {
			return false, nil
		}
	}
	for name, device := range devices {
		if _, declared := routes[name]; !declared && runtime.serviceRouteDevice(name, device) {
			return false, nil
		}
	}
	dockerAppArmor, dockerAppArmorPresent := devices["subyard-docker-apparmor"]
	if runtime.Yard.YardKind != domain.YardContainer {
		return !dockerAppArmorPresent, nil
	}
	config := state.Instance.LocalConfig
	if config["security.nesting"] != "true" {
		return false, nil
	}
	if appArmorDisabled {
		if !dockerAppArmorPresent ||
			dockerAppArmor["type"] != "disk" ||
			dockerAppArmor["path"] != "/sys/module/apparmor/parameters/enabled" ||
			dockerAppArmor["readonly"] != "true" {
			return false, nil
		}
		source, err := runtime.dockerAppArmorMaskSource()
		if err != nil {
			return false, err
		}
		if dockerAppArmor["source"] != source {
			return false, nil
		}
		if source != "/dev/null" {
			info, err := os.Lstat(source)
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if !info.Mode().IsRegular() || info.Size() != 0 {
				return false, nil
			}
		}
	} else if dockerAppArmorPresent {
		return false, nil
	}
	if runtime.Yard.NestedE2EVMs {
		if config["security.syscalls.intercept.bpf"] != "true" ||
			config["security.syscalls.intercept.bpf.devices"] != "true" ||
			!charDeviceMatches(devices["kvm"], "/dev/kvm") ||
			!charDeviceMatches(devices["e2e-vsock"], "/dev/vsock") ||
			!charDeviceMatches(devices["e2e-vhost-vsock"], "/dev/vhost-vsock") ||
			!charDeviceMatches(devices["e2e-tun"], "/dev/net/tun") {
			return false, nil
		}
	} else {
		if config["security.syscalls.intercept.bpf"] != "" ||
			config["security.syscalls.intercept.bpf.devices"] != "" {
			return false, nil
		}
		// Core attaches /dev/kvm only for the nested-VM boundary; a profile's
		// YARD_DEVICES=kvm attaches its own extras device.
		for _, name := range []string{"e2e-vsock", "e2e-vhost-vsock", "e2e-tun", "kvm"} {
			if _, exists := devices[name]; exists {
				return false, nil
			}
		}
	}
	return true, nil
}

// vmDeviceBoundary checks the effective Incus devices, including profile inheritance.
// A local root override can bypass a project profile disk limit; a foreign disk or
// host device can bypass a role that forbids host access. Neither is safe to repair
// by silently deleting devices that Subyard does not own.
func (runtime Runtime) vmDeviceBoundary(state ports.ReconcileState) (bool, error) {
	size := runtime.environmentValue("ROOT_DISK_SIZE")
	noHost := runtime.environmentValue("ALLOWS_HOST_ACCESS") == "false"
	if size == "" && !noHost {
		return true, nil
	}
	profileRoot := state.ProfileDevices["root"]
	if size != "" && profileRoot["size"] != size {
		return false, nil
	}
	var findings []error
	root := state.Instance.Devices["root"]
	if _, overridden := state.Instance.LocalDevices["root"]; overridden {
		findings = append(findings, errors.New("local root disk overrides the managed project profile"))
	} else if profileRoot["type"] != "disk" || profileRoot["path"] != "/" ||
		profileRoot["pool"] == "" || profileRoot["source"] != "" ||
		!maps.Equal(root, profileRoot) {
		findings = append(findings, errors.New("effective root disk differs from the managed project profile"))
	}
	if !noHost {
		err := domain.CollectRefusals(findings...)
		return err == nil, err
	}
	profileNIC := state.ProfileDevices["eth0"]
	effectiveNIC := maps.Clone(state.Instance.Devices["eth0"])
	managedNIC := maps.Clone(profileNIC)
	for _, key := range []string{"ipv4.address", "hwaddr"} {
		delete(effectiveNIC, key)
		delete(managedNIC, key)
	}
	if profileNIC["type"] != "nic" || profileNIC["network"] == "" ||
		!maps.Equal(effectiveNIC, managedNIC) {
		findings = append(findings, errors.New("effective eth0 differs from the managed project profile"))
	}
	pool, volume := runtime.volumeNames()
	for name, device := range state.Instance.Devices {
		switch device["type"] {
		case "disk":
			if name == "root" {
				continue
			}
			if name == "srv" {
				local := state.Instance.LocalDevices[name]
				path := "/srv"
				if runtime.environmentValue("SRV_VOLUME_TYPE") == "block" {
					path = ""
				}
				if maps.Equal(device, local) && device["pool"] == pool &&
					device["source"] == volume && device["path"] == path &&
					(path != "" || device["io.bus"] == "virtio-scsi") {
					continue
				}
			}
		case "nic":
			if name == "eth0" {
				continue
			}
		case "proxy":
			// Host-bound proxies admit traffic into the guest. Instance-bound
			// proxies expose host services to the guest and violate this role.
			if device["bind"] != "instance" {
				continue
			}
		}
		findings = append(findings, fmt.Errorf("effective device %q violates ALLOWS_HOST_ACCESS=false", name))
	}
	err := domain.CollectRefusals(findings...)
	return err == nil, err
}

func (runtime Runtime) reconcileState(ctx context.Context) (ports.ReconcileState, error) {
	pool, volume := runtime.volumeNames()
	return runtime.Incus.ReconcileState(
		ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, pool, volume, runtime.hostBridge(),
	)
}

func (runtime Runtime) hostBridge() string {
	if runtime.Yard.IncusBridge != "" {
		return runtime.Yard.IncusBridge
	}
	return runtime.environmentDefault("INCUS_BRIDGE", "incusbr0")
}

func (runtime Runtime) mountsConverged(ctx context.Context) (bool, error) {
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.InstanceFound {
		return false, err
	}
	desired := make(map[string]map[string]string)
	for _, entry := range strings.Fields(runtime.environmentValue("HOST_MOUNTS")) {
		parts := strings.Split(entry, ":")
		if len(parts) != 4 || parts[0] == "" {
			continue
		}
		desired[parts[0]] = map[string]string{
			"source": filepath.Join(runtime.Yard.Paths.HostBase, parts[0]),
			"path":   parts[1], "readonly": fmt.Sprint(parts[2] == "ro"),
		}
	}
	for name, want := range desired {
		device, found := state.Instance.LocalDevices[name]
		actualReadonly := device["readonly"] == "true"
		if !found || device["source"] != want["source"] || device["path"] != want["path"] ||
			fmt.Sprint(actualReadonly) != want["readonly"] {
			return false, nil
		}
	}
	for name := range state.Instance.LocalDevices {
		if strings.HasPrefix(name, "host-") && desired[name] == nil {
			return false, nil
		}
	}
	return true, nil
}

func (runtime Runtime) environmentValue(name string) string {
	prefix := name + "="
	for _, entry := range runtime.Environment {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

func runtimeEnvironment(environment []string) map[string]string {
	result := make(map[string]string, len(environment))
	for _, pair := range environment {
		name, value, found := strings.Cut(pair, "=")
		if found {
			result[name] = value
		}
	}
	return result
}

func (runtime Runtime) volumeNames() (string, string) {
	pool, volume := runtime.SRVPool, runtime.SRVVolume
	if pool == "" {
		pool = "default"
	}
	if volume == "" {
		volume = "yard-srv"
	}
	return pool, volume
}

func (runtime Runtime) incusReady(ctx context.Context) (bool, error) {
	if runtime.Incus == nil {
		return false, errors.New("Incus reader is required")
	}
	if _, err := runtime.Incus.Server(ctx); err != nil {
		return false, nil
	}
	return true, nil
}

func (runtime Runtime) incusConverged(ctx context.Context) (bool, error) {
	if os.Getuid() != 0 {
		probe := runtime.ACLToolsAvailable
		if probe == nil {
			probe = operatoraccess.NativeACLToolsAvailable
		}
		available, err := probe()
		if err != nil || !available {
			return false, err
		}
	}
	if runtime.Yard.YardKind == domain.YardVM {
		path := runtime.environmentValue("PATH")
		if path == "" {
			path = os.Getenv("PATH")
		}
		qemuFound := false
		for _, directory := range filepath.SplitList(path) {
			if executable(filepath.Join(directory, "qemu-system-x86_64")) {
				qemuFound = true
				break
			}
		}
		if !qemuFound {
			return false, nil
		}
		if _, found := hostruntime.FindConntrack(path, "/usr/sbin", "/sbin"); !found {
			return false, nil
		}
	}
	if runtime.Incus == nil {
		return false, errors.New("Incus reader is required")
	}
	server, err := runtime.Incus.Server(ctx)
	if err != nil {
		return false, nil
	}
	if !versionAtLeast(server.Version, runtime.environmentDefault("MIN_INCUS_VER", "6.0.6")) {
		return false, nil
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.HostPoolFound || !state.HostNetworkFound {
		return false, err
	}
	if util.IsNoneOrEmpty(state.HostBridgeConfig["ipv4.address"]) {
		return true, nil
	}
	nested, err := runtime.hostUsesUserNamespace()
	if err != nil || !nested {
		return err == nil, err
	}
	// A refusal leaves the stage pending; Preflight reports it.
	convert, refusal := incusclient.AssessBridgeFirewall(runtime.hostBridge(), state.HostNetworkStatus, state.HostBridgeConfig, runtime.bridgeOwner())
	return !convert && refusal == nil && state.HostNetworkStatus == api.NetworkStatusCreated, nil
}

func (runtime Runtime) bridgeOwner() ports.InstallationResourceOwner {
	return ports.InstallationResourceOwner{
		UID: strconv.Itoa(os.Getuid()), DataHome: runtime.Yard.Paths.DataHome, ConfigHome: runtime.Yard.Paths.ConfigHome,
	}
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

// BridgeFirewallConversion reports whether init turns off the Incus IPv4
// filter of the owned host bridge on a host inside a user namespace.
func (runtime Runtime) BridgeFirewallConversion(ctx context.Context) (BridgeConversion, error) {
	if runtime.Incus == nil {
		return BridgeConversionNone, nil
	}
	nested, err := runtime.hostUsesUserNamespace()
	if err != nil || !nested {
		return BridgeConversionNone, err
	}
	if ready, err := runtime.incusReady(ctx); err != nil || !ready {
		return BridgeConversionPossible, err
	}
	name := runtime.hostBridge()
	status, config, err := runtime.Incus.HostBridge(ctx, name)
	if err != nil {
		return BridgeConversionNone, err
	}
	if convert, _ := incusclient.AssessBridgeFirewall(name, status, config, runtime.bridgeOwner()); convert {
		return BridgeConversionNeeded, nil
	}
	return BridgeConversionNone, nil
}

func versionAtLeast(current, minimum string) bool {
	parse := func(value string) ([]int, bool) {
		value = strings.TrimPrefix(value, "v")
		parts := strings.Split(value, ".")
		if len(parts) < 2 {
			return nil, false
		}
		result := make([]int, 3)
		for index := range result {
			if index >= len(parts) {
				break
			}
			end := 0
			for end < len(parts[index]) && parts[index][end] >= '0' && parts[index][end] <= '9' {
				end++
			}
			digits := parts[index][:end]
			if digits == "" {
				return nil, false
			}
			number, err := strconv.Atoi(digits)
			if err != nil {
				return nil, false
			}
			result[index] = number
		}
		return result, true
	}
	left, leftOK := parse(current)
	right, rightOK := parse(minimum)
	if !leftOK || !rightOK {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return left[index] > right[index]
		}
	}
	return true
}

func (runtime Runtime) operatorIdentity() (*user.User, error) {
	// An outer sudo may leave ambient account names for a different caller.
	// Bind both the shell identity and approved UID to this process instead.
	uid := strconv.Itoa(os.Getuid())
	var operator *user.User
	var err error
	if actor := runtime.environmentValue("SUBYARD_USER"); actor != "" {
		operator, err = user.Lookup(actor)
	} else {
		operator, err = user.LookupId(uid)
	}
	if err != nil {
		return nil, errors.New("approved native operator identity is unavailable")
	}
	if operator.Uid != uid {
		return nil, errors.New("approved native operator differs from the current caller")
	}
	return operator, nil
}

func (runtime Runtime) installIncus(ctx context.Context) error {
	if endpoint, ok := runtime.Incus.(interface{ DefaultLocalEndpoint() bool }); ok && !endpoint.DefaultLocalEndpoint() {
		return errors.New("Incus installation requires the default local server endpoint")
	}
	for _, name := range []string{"INCUS_SOCKET", "INCUS_DIR", "SUBYARD_INCUS_SOCKET"} {
		if runtime.environmentValue(name) != "" {
			return errors.New("Incus installation requires the default local server endpoint")
		}
	}
	operator, err := runtime.operatorIdentity()
	if err != nil {
		return err
	}
	pool, _ := runtime.volumeNames()
	if err := runtime.runScriptEnvironment(ctx, runtime.Stderr,
		map[string]string{"STORAGE_POOL": pool, "SUBYARD_USER": operator.Username},
		"01-install-incus.sh", "--yes", "--operator-uid="+operator.Uid); err != nil {
		return err
	}
	if ready, _ := runtime.incusReady(ctx); ready {
		return nil
	}
	return errors.New("native Incus access is still unavailable after installation; open a fresh incus-admin session, then rerun the same yard command for a new assessment")
}

func charDeviceMatches(device map[string]string, path string) bool {
	return device["type"] == "unix-char" && device["source"] == path && device["path"] == path
}

func (runtime Runtime) Preflight(ctx context.Context, fresh bool) error {
	basePresent := false
	if !fresh && runtime.Incus != nil {
		if _, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName); err == nil {
			basePresent = true
		}
	}
	hostErr := (hostruntime.HostCheck{
		Yard: runtime.Yard, Yards: runtime.powerYards(),
		Environment: runtimeEnvironment(runtime.Environment),
		Incus:       runtime.Incus, Output: runtime.Stdout,
	}).Run(ctx, hostruntime.CheckOptions{Strict: true, BasePresent: basePresent})
	return domain.CollectRefusals(hostErr, runtime.bridgeFirewallPreflight(ctx))
}

func (runtime Runtime) bridgeFirewallPreflight(ctx context.Context) error {
	if runtime.Incus == nil {
		return nil
	}
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return err
	}
	nested, err := runtime.hostUsesUserNamespace()
	if err != nil || !nested {
		return err
	}
	name := runtime.hostBridge()
	status, config, err := runtime.Incus.HostBridge(ctx, name)
	if err != nil {
		return err
	}
	_, refusal := incusclient.AssessBridgeFirewall(name, status, config, runtime.bridgeOwner())
	return refusal
}

// PrepareServiceRecreation binds an existing guard before a refused recreation
// asks for a reboot. It never reloads NetworkManager or stops a yard.
func (runtime Runtime) PrepareServiceRecreation(ctx context.Context) error {
	operator, err := runtime.operatorIdentity()
	if err != nil {
		return err
	}
	return runtime.runScriptEnvironment(ctx, runtime.Stderr, map[string]string{"SUBYARD_USER": operator.Username},
		"install-power-reconciler.sh", "--prepare-recreation", "--yes")
}

func (runtime Runtime) CheckServiceRecreation(ctx context.Context) error {
	return runtime.serviceRecreationNetworkGuard().Check(ctx, []string{runtime.Yard.IncusBridge})
}

func (runtime Runtime) serviceRecreationNetworkGuard() hostruntime.NetworkGuard {
	return hostruntime.NetworkGuard{
		State: hostruntime.LocalNetworkManagerGuardState, NextStep: "yard update",
		Run: func(ctx context.Context, name string, arguments ...string) ([]byte, error) {
			if filepath.Base(name) == "NetworkManager" && slices.Equal(arguments, []string{"--print-config"}) {
				var output bytes.Buffer
				err := runtime.runScript(ctx, &output, "install-power-reconciler.sh", "--print-network-manager-config")
				return output.Bytes(), err
			}
			command := exec.CommandContext(ctx, name, arguments...)
			command.Env = runtime.Environment
			return command.CombinedOutput()
		},
	}
}

func (runtime Runtime) Teardown(ctx context.Context) error {
	if runtime.TeardownResources == nil || runtime.TeardownArtifacts == nil {
		return errors.New("approved exact reset teardown inventory is required")
	}
	current, err := runtime.TeardownInventory(ctx)
	if err != nil {
		return err
	}
	if err := ports.CheckTeardownResources(runtime.TeardownResources, current); err != nil {
		return err
	}
	payload, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if len(payload) > 64<<10 {
		return errors.New("reset teardown inventory exceeds physical guard limit")
	}
	artifacts, err := json.Marshal(ports.ArtifactBindings(runtime.TeardownArtifacts))
	if err != nil {
		return err
	}
	if len(artifacts) > 64<<10 {
		return errors.New("reset teardown artifacts exceed physical guard limit")
	}
	bound, err := runtime.networkPolicyBindsYard(ctx)
	if err != nil {
		return err
	}
	keepShared := "0"
	if RetainsShared(runtime.Yard.YardName, runtime.powerYards(), bound, 0, nil) {
		keepShared = "1"
	}
	services := runtime.TeardownServices
	if services == nil {
		services = []uninstall.RecoveryService{}
	}
	producerPayload, err := json.Marshal(services)
	if err != nil || len(producerPayload) > 64<<10 {
		return errors.New("reset producer inventory exceeds physical guard limit")
	}
	err = runtime.withNetworkStart(ctx, func() error {
		return runtime.runScriptEnvironment(ctx, runtime.Stdout,
			map[string]string{
				"SUBYARD_TEARDOWN_KEEP_DATA":   "0",
				"SUBYARD_TEARDOWN_INVENTORY":   string(payload),
				"SUBYARD_TEARDOWN_ARTIFACTS":   string(artifacts),
				"SUBYARD_TEARDOWN_SERVICES":    string(producerPayload),
				"SUBYARD_TEARDOWN_KEEP_SHARED": keepShared,
			}, "teardown-physical.sh", "--yes")
	})
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == ports.TeardownPlanStaleExitCode {
		return fmt.Errorf("%w: reset teardown artifact changed before deletion", domain.ErrPlanStale)
	}
	if err != nil {
		return err
	}
	remaining, err := runtime.TeardownInventory(ctx)
	if err != nil {
		return err
	}
	survivors, err := runtime.Incus.ListInstances(ctx)
	if err != nil {
		return err
	}
	sharedRetained := RetainsShared(runtime.Yard.YardName, runtime.powerYards(), bound, len(survivors), remaining)
	for _, resource := range remaining {
		index := slices.IndexFunc(runtime.TeardownResources, func(original ports.TeardownResource) bool {
			return original.Kind == resource.Kind && original.Pool == resource.Pool && original.Name == resource.Name
		})
		if index < 0 {
			return fmt.Errorf("%w: unapproved resource remains after reset teardown", domain.ErrPlanStale)
		}
		original := runtime.TeardownResources[index]
		if resource.Binding != original.Binding && !(resource.Kind == "host-profile" && slices.Contains(original.Bindings, resource.Binding)) {
			return fmt.Errorf("%w: retained reset resource changed outside approved removal", domain.ErrPlanStale)
		}
		if (resource.Kind == "network" || resource.Kind == "pool" || resource.Kind == "host-profile") && sharedRetained {
			continue
		}
		return errors.New("reset teardown did not establish approved absence or shared retention")
	}
	return nil

}

// RetainsShared reports whether a teardown of yard current keeps the shared
// bridge, pool and host profile: another local yard is registered, the saved
// network policy binds the yard to an address on the bridge, an Incus
// instance survives, or anything but the default profile uses the bridge or
// pool among resources.
func RetainsShared(current string, registered []domain.Context, bound bool, survivors int, resources []ports.TeardownResource) bool {
	if bound || survivors != 0 || HasOtherRegisteredLocalYard(current, registered) {
		return true
	}
	for _, resource := range resources {
		if resource.Kind == "pool" || resource.Kind == "network" {
			for _, consumer := range resource.UsedBy {
				if !strings.HasPrefix(consumer, "/1.0/profiles/default") {
					return true
				}
			}
		}
	}
	return false
}

// HasOtherRegisteredLocalYard reports a registered local yard other than
// current and the default yard.
func HasOtherRegisteredLocalYard(current string, yards []domain.Context) bool {
	for _, yard := range yards {
		if yard.AccessKind == domain.AccessLocal &&
			yard.YardName != "default" && yard.YardName != current {
			return true
		}
	}
	return false
}

func (runtime Runtime) powerImportsConverged(ctx context.Context) (bool, error) {
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	for _, yard := range runtime.powerYards() {
		if yard.AccessKind == domain.AccessRemote {
			continue
		}
		converged, err := runtime.powerService().Converged(ctx, yard)
		if errors.Is(err, ports.ErrInstanceNotFound) {
			continue
		}
		if err != nil || !converged {
			return false, err
		}
	}
	return true, nil
}

func (runtime Runtime) importPowerState(ctx context.Context) error {
	if runtime.ConfigWriter == nil {
		return errors.New("Incus instance config writer is required")
	}
	var refusals []error
	for _, yard := range runtime.powerYards() {
		if yard.AccessKind == domain.AccessRemote {
			continue
		}
		intent, err := runtime.powerService().Ensure(ctx, yard)
		if errors.Is(err, ports.ErrInstanceNotFound) {
			continue
		}
		if err != nil {
			refusals = append(refusals, fmt.Errorf("yard %s: %w", yard.YardName, err))
			continue
		}
		if intent.Imported && runtime.Stderr != nil {
			fmt.Fprintf(runtime.Stderr, "  [ ok ] imported %s power state: %s\n",
				yard.YardName, intent.Desired)
		}
	}
	return domain.CollectRefusals(refusals...)
}

func (runtime Runtime) powerService() application.PowerService {
	return application.PowerService{Instances: runtime.Incus, Config: runtime.ConfigWriter}
}

func (runtime Runtime) applyInstanceStage(ctx context.Context) error {
	reporting, err := runtime.vmPageReporting()
	if err != nil {
		return err
	}
	if reporting {
		// The fixed override, project/profile and QEMU capability must be known
		// before any power metadata or target state is changed.
		if err := runtime.runScript(ctx, runtime.Stderr, "03-create-subyard.sh", "--check-page-reporting"); err != nil {
			return fmt.Errorf("VM Free Page Reporting preflight: %w", err)
		}
	}
	if runtime.NetworkPolicy == nil {
		return errors.New("yard network policy service is required")
	}
	// Assess once at the mutation boundary, before even power metadata changes.
	// The shell consumes this observation instead of probing again after Set.
	appArmor := "restored"
	if runtime.Yard.YardKind == domain.YardContainer {
		disabled, err := runtime.incusAppArmorDisabled(ctx)
		if err != nil {
			return err
		}
		if disabled {
			appArmor = "disabled"
		}
	}
	routes, err := runtime.serviceRouteMounts()
	if err != nil {
		return err
	}
	roots := make([]string, 0, len(routes))
	for _, device := range routes {
		roots = append(roots, strings.TrimPrefix(device["source"], runtime.Yard.Paths.DataHome+"/"))
	}
	slices.Sort(roots)
	routeRoots := strings.Join(roots, " ")
	desired := application.InitialPower(runtime.Yard)
	vmWeight := runtime.environmentValue("VM_CPU_WEIGHT")
	instance, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
	if err == nil {
		if vmWeight == "" {
			vmWeight = instance.Config["user.subyard.vm_cpu_weight"]
		}
		for key, want := range map[string]string{"limits.cpu": runtime.environmentValue("LIMITS_CPU"),
			"limits.memory": runtime.environmentValue("LIMITS_MEMORY")} {
			if want != "" && instance.LocalConfig[key] != want &&
				!strings.EqualFold(instance.Status, "running") && !strings.EqualFold(instance.Status, "stopped") {
				return errors.New("cannot reconcile resource limits from unknown yard power state")
			}
		}
		intent, ensureErr := runtime.powerService().Ensure(ctx, runtime.Yard)
		if ensureErr != nil {
			return ensureErr
		}
		desired = intent.Desired
	} else if !errors.Is(err, ports.ErrInstanceNotFound) {
		return err
	}
	existing := err == nil
	if err := runtime.withNetworkStart(ctx, func() error {
		// Mark an existing yard uninitialized under the host network policy
		// lock that the boot power reconciler holds at its power boundary, so
		// boot never powers a yard this init has entered.
		if existing {
			if err := runtime.powerService().Set(ctx, runtime.Yard, desired, false); err != nil {
				return err
			}
		}
		environment := map[string]string{"SUBYARD_POWER_DESIRED": string(desired), "SUBYARD_PREPARED_INCUS_APPARMOR": appArmor, "VM_CPU_WEIGHT": vmWeight, "SUBYARD_SERVICE_ROUTES": routeRoots}
		return runtime.runScriptEnvironment(ctx, runtime.Stderr, environment, "03-create-subyard.sh", "--yes")
	}); err != nil {
		return err
	}
	if runtime.environmentValue("VM_PIN_IPV4") == "1" {
		if runtime.Yard.YardKind != domain.YardVM {
			return errors.New("VM_PIN_IPV4 requires YARD_KIND=vm")
		}
		pinner, ok := runtime.Incus.(vmIPv4Pinner)
		if !ok {
			return errors.New("native VM IPv4 pinning is unavailable")
		}
		if err := runtime.pinVMIPv4AfterBoot(ctx, pinner); err != nil {
			return err
		}
	}
	return runtime.powerService().Set(ctx, runtime.Yard, desired, false)
}

func (runtime Runtime) testVMsConverged(ctx context.Context) (bool, error) {
	return runtime.testVMsReadiness(ctx, false)
}

func (runtime Runtime) testVMsReadiness(ctx context.Context, diagnostic bool) (bool, error) {
	intent, err := runtime.powerService().Intent(ctx, runtime.Yard)
	if err != nil {
		if errors.Is(err, ports.ErrInstanceNotFound) ||
			errors.Is(err, application.ErrPowerUnmanaged) {
			if diagnostic {
				return false, testvmsruntime.NewReadinessError(runtime.Yard.YardName,
					"managed desired power is missing", err)
			}
			return false, nil
		}
		return false, testvmsruntime.NewReadinessError(runtime.Yard.YardName,
			"cannot inspect managed desired power", err)
	}
	if runtime.Yard.NestedE2EVMs {
		if err := runtime.testVMHostSinkFailure(ctx); err != nil {
			if diagnostic {
				return false, err
			}
			return false, nil
		}
	}
	backend, err := runtime.testVMBackend(intent.Desired)
	if err != nil {
		return false, err
	}
	if diagnostic {
		return backend.Verify(ctx)
	}
	return backend.Converged(ctx)
}

func (runtime Runtime) testVMHostSinkFailure(ctx context.Context) error {
	failure := func(reason string, err error) error {
		return testvmsruntime.NewReadinessError(runtime.Yard.YardName, reason, err)
	}
	sink := runtime.environmentDefault(
		"SUBYARD_TEST_VMS_SINK_PATH",
		"/usr/local/libexec/subyard/test-vms-host-sink",
	)
	engine := runtime.environmentValue("SUBYARD_DISPATCHER_PATH")
	if engine == "" {
		return failure("physical-host sink has no selected engine source", nil)
	}
	if !executable(sink) {
		return failure("physical-host sink executable is missing or unusable", nil)
	}
	if !sameFile(engine, sink) {
		return failure("physical-host sink engine differs from the selected release", nil)
	}
	service := runtime.environmentDefault(
		"SUBYARD_TEST_VMS_SINK_SERVICE_PATH",
		"/etc/systemd/system/subyard-test-vms-host-sink.service",
	)
	timer := runtime.environmentDefault(
		"SUBYARD_TEST_VMS_SINK_TIMER_PATH",
		"/etc/systemd/system/subyard-test-vms-host-sink.timer",
	)
	contents, err := os.ReadFile(service)
	if err != nil {
		return failure("physical-host sink service cannot be read", err)
	}
	if !hasLine(string(contents), "ExecStart="+sink+" _test-vms-host-sink sync") {
		return failure("physical-host sink service uses a different engine command", nil)
	}
	if !strings.Contains(string(contents), `Environment="SUBYARD_HOME=`+runtime.Yard.Paths.DataHome+`"`) {
		return failure("physical-host sink service uses a different log root", nil)
	}
	if !strings.Contains(string(contents), `Environment="SUBYARD_CONFIG_HOME=`+runtime.Yard.Paths.ConfigHome+`"`) {
		return failure("physical-host sink service uses a different grant root", nil)
	}
	systemctl, err := runtime.executableFromPath("systemctl")
	if err != nil {
		return failure("systemctl is unavailable for physical-host sink verification", err)
	}
	command := exec.CommandContext(ctx, systemctl, "is-enabled", "--quiet", filepath.Base(timer))
	command.Env = runtime.Environment
	if err := command.Run(); err != nil {
		return failure("physical-host sink timer is not enabled", err)
	}
	return nil
}

// StageEngineChanged reports whether a stage's installed engine differs from
// this release's. Only the test-VM broker carries an engine of its own.
func (runtime Runtime) StageEngineChanged(ctx context.Context, stage ports.ReconcileStageID) (bool, error) {
	if stage != ports.ReconcileStageTestVMs {
		return false, nil
	}
	// The engine revision does not depend on desired power.
	backend, err := runtime.testVMBackend(domain.PowerRunning)
	if err != nil {
		return false, err
	}
	return backend.EngineChanged(ctx)
}

func (runtime Runtime) testVMBackend(desired domain.DesiredPower) (*testvmsruntime.Backend, error) {
	environment := runtimeEnvironment(runtime.Environment)
	extras, err := runtime.extrasContext()
	if err != nil {
		return nil, err
	}
	return &testvmsruntime.Backend{
		RepositoryRoot:        runtime.RepositoryRoot,
		LogicalRepositoryRoot: runtime.LogicalRepositoryRoot,
		DataHome:              runtime.Yard.Paths.DataHome,
		ConfigHome:            runtime.Yard.Paths.ConfigHome,
		Dispatcher:            environment["SUBYARD_DISPATCHER_PATH"],
		Project:               runtime.Yard.IncusProject,
		Instance:              runtime.Yard.YardInstanceName,
		YardName:              runtime.Yard.YardName,
		DesiredPower:          desired,
		HostMemory:            extras["SUBYARD_EXTRAS_HOST_MEMORY"] == "1",
		Environment:           environment,
		Output:                runtime.Stderr,
		Start: func(ctx context.Context) error {
			return runtime.withNetworkStart(ctx, func() error {
				return runtime.runScript(ctx, runtime.Stderr,
					"lifecycle-guard.sh", "start", "--reconcile")
			})
		},
		Stop: func(ctx context.Context) error {
			return runtime.runScript(ctx, runtime.Stderr,
				"lifecycle-guard.sh", "stop", "--reconcile")
		},
	}, nil
}

// ExtrasDetach is the device loss of a pending extras stage. Unverified means
// the instance could not be read: the stage then detaches any attached yx-*
// device that no selected profile requests, and Devices is empty.
type ExtrasDetach struct {
	Devices    []string
	Unverified bool
}

// ExtrasDetachPlanned names the Subyard-owned yx-* devices of the yard that the
// extras stage detaches because no selected profile requests them, resolved as
// 09-yard-extras.sh resolves them. This includes a device that only an operator
// assignment supplied before the loader started ignoring it. A profile
// declaration refusal is returned. A yard without an instance detaches nothing.
// When the instance cannot be read, for example while Incus is stopped, the
// result is unverified.
func (runtime Runtime) ExtrasDetachPlanned(ctx context.Context) (ExtrasDetach, error) {
	requests, err := runtime.profileRequests()
	if err != nil {
		return ExtrasDetach{}, err
	}
	instance, err := runtime.Incus.Instance(readOnlyProbeContext(ctx), runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return ExtrasDetach{}, nil
	}
	if err != nil {
		return ExtrasDetach{Unverified: true}, nil
	}
	// A source refusal belongs to the stage itself; its device is still named.
	wanted, _, _ := runtime.extrasDevices(ports.ReconcileState{Instance: instance}, requests.extras, nil)
	var detached []string
	for _, name := range slices.Sorted(maps.Keys(instance.LocalDevices)) {
		if strings.HasPrefix(name, "yx-") && wanted[name] == nil {
			detached = append(detached, name)
		}
	}
	return ExtrasDetach{Devices: detached}, nil
}

func (runtime Runtime) extrasContext() (map[string]string, error) {
	requests, err := runtime.profileRequests()
	return requests.extras, err
}

type profileRequests struct {
	extras map[string]string
	// diagnostics are readiness state: declarations this yard kind does not
	// apply. They are neither refusals nor warnings.
	diagnostics []string
}

// profileRequests resolves the yard extras of the selected profiles in one
// pass. Only a profile's own profile.conf declares YARD_MOUNTS, YARD_CAPS and
// YARD_DEVICES: operator values never reach its evaluation. Every independent
// declaration refusal is reported together. A VM yard reports each declared
// container-only device as a "not applicable to VM yards" diagnostic.
func (runtime Runtime) profileRequests() (profileRequests, error) {
	mounts := map[string]bool{}
	mountNames := map[string]string{}
	capabilities := map[string]bool{}
	devices := map[string]bool{}
	hostMemory := "0"
	var diagnostics []string
	environment := runtimeEnvironment(runtime.Environment)
	forbidHost := environment["ALLOWS_HOST_ACCESS"] == "false"
	declarations, refusals := config.SelectedYardDeclarations(environment, func(name string) (profile.Package, error) {
		return profile.ResolvePackage(runtime.RepositoryRoot, name)
	})
	for _, declaration := range declarations {
		path, values := declaration.Path, declaration.Values
		if forbidHost {
			for _, name := range []string{"YARD_MOUNTS", "YARD_CAPS", "YARD_DEVICES"} {
				if strings.TrimSpace(values[name]) != "" {
					refusals = append(refusals, fmt.Errorf("selected yard role forbids %s in %s", name, path))
				}
			}
		}
		for _, mount := range strings.Fields(values["YARD_MOUNTS"]) {
			parts := strings.Split(mount, ":")
			if len(parts) != 4 || !domain.SafeName(parts[0]) ||
				!filepath.IsAbs(parts[1]) ||
				(parts[2] != "ro" && parts[2] != "rw") ||
				!safeDirectoryMode(parts[3]) {
				refusals = append(refusals, fmt.Errorf("invalid YARD_MOUNTS entry %q in %s", mount, path))
				continue
			}
			if previous := mountNames[parts[0]]; previous != "" && previous != mount {
				refusals = append(refusals, fmt.Errorf("conflicting YARD_MOUNTS declaration for %q", parts[0]))
				continue
			}
			mountNames[parts[0]] = mount
			mounts[mount] = true
		}
		for _, capability := range strings.Fields(values["YARD_CAPS"]) {
			switch capability {
			case "host-memory":
				// VMs have their own physical procfs counters. Containers need
				// the exact, owned read-only source reconciled with the backend.
				if runtime.Yard.YardKind != domain.YardVM {
					hostMemory = "1"
				}
			case "nesting", "rootless-docker", "fuse":
				capabilities[capability] = true
			default:
				refusals = append(refusals, fmt.Errorf("invalid YARD_CAPS entry %q in %s", capability, path))
			}
		}
		for _, device := range strings.Fields(values["YARD_DEVICES"]) {
			switch device {
			case "kvm", "fuse", "gpu":
				// The extras adapter implements devices as container-only unix-char mounts.
				if runtime.Yard.YardKind == domain.YardVM {
					diagnostics = append(diagnostics, fmt.Sprintf("YARD_DEVICES entry %q in %s is not applicable to VM yards", device, path))
				} else {
					devices[device] = true
				}
			default:
				refusals = append(refusals, fmt.Errorf("invalid YARD_DEVICES entry %q in %s", device, path))
			}
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return profileRequests{}, err
	}
	return profileRequests{extras: map[string]string{
		"SUBYARD_EXTRAS_MOUNTS":       sortedSet(mounts),
		"SUBYARD_EXTRAS_CAPABILITIES": sortedSet(capabilities),
		"SUBYARD_EXTRAS_DEVICES":      sortedSet(devices),
		"SUBYARD_EXTRAS_HOST_MEMORY":  hostMemory,
	}, diagnostics: diagnostics}, nil
}

func safeDirectoryMode(value string) bool {
	if len(value) != 3 && len(value) != 4 {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '7' {
			return false
		}
	}
	return true
}

func sortedSet(values map[string]bool) string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return strings.Join(result, " ")
}

func (runtime Runtime) runObservedPowerScript(
	ctx context.Context,
	output io.Writer,
	allowUnmanaged bool,
	name string,
	arguments ...string,
) error {
	intent, err := runtime.powerService().Intent(ctx, runtime.Yard)
	if err != nil {
		if allowUnmanaged && (errors.Is(err, ports.ErrInstanceNotFound) ||
			errors.Is(err, application.ErrPowerUnmanaged)) {
			return runtime.runScript(ctx, output, name, arguments...)
		}
		return err
	}
	return runtime.runScriptEnvironment(ctx, output, map[string]string{
		"SUBYARD_POWER_DESIRED": string(intent.Desired),
	}, name, arguments...)
}

func (runtime Runtime) observedPowerScriptConverged(
	ctx context.Context,
	allowUnmanaged bool,
	name string,
	arguments ...string,
) (bool, error) {
	return probeConverged(
		runtime.runObservedPowerScript(ctx, nil, allowUnmanaged, name, arguments...),
	)
}

func (runtime Runtime) finalizePowerState(ctx context.Context) error {
	intent, err := runtime.powerService().Ensure(ctx, runtime.Yard)
	if err != nil {
		return err
	}
	action := "stop"
	if intent.Desired == domain.PowerRunning {
		action = "start"
	}
	run := func() error {
		return runtime.runScript(
			ctx, runtime.Stderr, "lifecycle-guard.sh", action, "--reconcile",
		)
	}
	var runErr error
	if action == "start" {
		runErr = runtime.withNetworkStart(ctx, run)
	} else {
		runErr = run()
	}
	if runErr != nil {
		return runErr
	}
	if err := runtime.powerService().Commit(ctx, runtime.Yard, intent.Desired); err != nil {
		return err
	}
	if intent.Desired == domain.PowerRunning {
		instance, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
		if err != nil {
			return err
		}
		if len(ownerpublication.Deferred(instance)) != 0 {
			return runtime.runScript(ctx, runtime.Stderr, "lifecycle-guard.sh", "start", "--publication-retry-only")
		}
	}
	return nil
}

func (runtime Runtime) withNetworkStart(ctx context.Context, start func() error) error {
	if runtime.NetworkPolicy == nil {
		return errors.New("yard network policy service is required")
	}
	if start == nil {
		return errors.New("yard start callback is required")
	}
	if err := runtime.NetworkPolicy.WithStart(ctx, runtime.networkPolicyYard(), start); err != nil {
		return err
	}
	// Without isolation a foreign bridge port refuses nothing; the start shows
	// it. Under isolation WithStart has checked the bridge already.
	service, ok := runtime.NetworkPolicy.(*yardnetwork.Service)
	if !ok || service == nil || runtime.Stderr == nil {
		return nil
	}
	if stored, err := service.Host.ReadPolicy(ctx); err != nil || stored.Policy.Isolation || stored.Policy.AppliedIsolation {
		return nil
	}
	var finding *yardnetwork.BridgePortError
	if errors.As(service.CheckEgress(ctx, runtime.networkPolicyYard().Network), &finding) {
		fmt.Fprintf(runtime.Stderr, "warning: %v\n", finding)
	}
	return nil
}

// networkPolicyBindsYard reports whether the saved network policy binds this
// yard: the reset keeps the shared bridge its binding's fixed address is on.
func (runtime Runtime) networkPolicyBindsYard(ctx context.Context) (bool, error) {
	policy, ok := runtime.NetworkPolicy.(interface {
		BindsYard(context.Context, string) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return policy.BindsYard(ctx, runtime.Yard.YardName)
}

func (runtime Runtime) networkPolicyYard() yardnetwork.Yard {
	return yardnetwork.Yard{
		Name: runtime.Yard.YardName, Project: runtime.Yard.IncusProject,
		Instance: runtime.Yard.YardInstanceName, Network: runtime.Yard.IncusBridge,
	}
}

func (runtime Runtime) powerYards() []domain.Context {
	if len(runtime.PowerYards) != 0 {
		return runtime.PowerYards
	}
	return []domain.Context{runtime.Yard}
}

func (runtime Runtime) keysConverged(ctx context.Context) (bool, error) {
	credentials, err := runtime.credentialRuntime()
	if err != nil || !credentials.Initialized() {
		return false, err
	}
	// A classic host converges once it has its post-quantum identity.
	if pending, err := credentials.PQIdentityPending(); err != nil || pending {
		return false, err
	}
	for _, command := range [][]string{
		{"install-key-tools.sh", "--check"},
		{"install-keys-auto-sync.sh", "--check"},
	} {
		converged, err := runtime.scriptConverged(ctx, command[0], command[1:]...)
		if err != nil || !converged {
			return false, err
		}
	}
	return true, nil
}

func (runtime Runtime) credentialRuntime() (*credentialruntime.Runtime, error) {
	root := runtime.environmentDefault("SUBYARD_KEYS_ROOT", filepath.Join(runtime.Yard.Paths.ConfigHome, "keys"))
	consumerRoot := runtime.environmentDefault("SUBYARD_KEYS_CONSUMER_ROOT",
		filepath.Join(runtime.Yard.Paths.ConfigHome, "generated"))
	dispatcher := runtime.environmentDefault("SUBYARD_DISPATCHER_PATH", filepath.Join(runtime.RepositoryRoot, "bin", "yard"))
	// An unreadable identity leaves only the assignment by name.
	yardID, _ := config.ReadYardID(runtime.Yard.Paths.ConfigHome, cmp.Or(runtime.Yard.YardName, "default"))
	return credentialruntime.New(credentialruntime.Config{
		RepositoryRoot: runtime.RepositoryRoot,
		Root:           root,
		ConsumerRoot:   consumerRoot,
		ToolsDirectory: runtime.environmentValue("SUBYARD_KEYS_TOOLS_DIR"),
		HostBase:       runtime.Yard.Paths.HostBase,
		Context:        runtime.Yard.YardName,
		ContextID:      yardID,
		Dispatcher:     dispatcher,
		Environment:    runtime.Environment,
		Stdin:          runtime.Stdin,
		Stdout:         runtime.Stdout,
		Stderr:         runtime.Stderr,
	})
}

func (runtime Runtime) securityRuntime() securityruntime.Runtime {
	var contracts []resource.ProxyContract
	if registry, err := resource.Load(runtime.RepositoryRoot); err == nil {
		contracts = registry.ProxyContracts(strings.Fields(runtime.environmentValue("ENVIRONMENT_PROFILES")))
	}
	return securityruntime.Runtime{
		RepositoryRoot: runtime.RepositoryRoot,
		Environment:    runtimeEnvironment(runtime.Environment),
		Yard:           runtime.Yard,
		Incus:          runtime.Incus,
		Stdout:         runtime.Stdout,
		Stderr:         runtime.Stderr,
		ProxyContracts: contracts,
	}
}

func (runtime Runtime) securityConverged(ctx context.Context) (bool, error) {
	checker := runtime.securityRuntime()
	checker.Stdout, checker.Stderr = io.Discard, io.Discard
	_, err := checker.CheckSecurity(ctx, true, true)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, securityruntime.ErrContract) {
		return false, nil
	}
	return false, err
}

func (runtime Runtime) gitIdentityConverged(ctx context.Context) (bool, error) {
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.InstanceFound {
		return false, err
	}
	instance := state.Instance
	if strings.EqualFold(instance.Status, "stopped") {
		return instanceIntentionallyStopped(instance), nil
	}
	if !strings.EqualFold(instance.Status, "running") {
		return false, nil
	}
	if runtime.Executor == nil {
		return false, errors.New("Incus executor is required")
	}
	user := runtime.devUser()
	if !domain.SafeName(user) {
		return false, errors.New("invalid developer user")
	}
	uid := runtime.Yard.DevUID
	if uid <= 0 {
		uid = 1000
	}
	// Git writes an existing XDG global config when ~/.gitconfig is absent.
	// Observe the same developer/global setting that applyGitIdentity writes,
	// rather than assuming one of Git's supported storage locations.
	result, err := runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName,
		ports.InstanceExecRequest{
			Command: []string{"git", "config", "--global", "--fixed-value", "--get-all", "safe.directory", "*"},
			User:    uint32(uid), Group: uint32(uid), Environment: map[string]string{"HOME": "/home/" + user},
		})
	if result.ExitCode != 0 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	converged := true
	var findings []error
	for _, identity := range []struct{ setting, key string }{
		{"GIT_USER_NAME", "user.name"}, {"GIT_USER_EMAIL", "user.email"},
	} {
		want := runtime.environmentValue(identity.setting)
		if want == "" {
			continue
		}
		result, err := runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName,
			ports.InstanceExecRequest{
				Command: []string{"git", "config", "--global", "--get", identity.key},
				User:    uint32(uid), Group: uint32(uid), Environment: map[string]string{"HOME": "/home/" + user},
			})
		if err != nil && result.ExitCode == 0 {
			findings = append(findings, err)
		}
		converged = converged && result.ExitCode == 0 && strings.TrimSuffix(string(result.Stdout), "\n") == want
	}
	return converged, domain.CollectRefusals(findings...)
}

// sshConverged ignores keys that still need renewal once the stage was applied:
// renewAccess has already warned about them, and the next run sees them as drift.
func (runtime Runtime) sshConverged(ctx context.Context, applied bool) (bool, error) {
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.InstanceFound {
		return false, err
	}
	port := runtime.environmentDefault("SSH_PORT", "2222")
	if runtime.Yard.SSHPort != 0 {
		port = strconv.Itoa(runtime.Yard.SSHPort)
	}
	device := state.Instance.LocalDevices["ssh"]
	connect := "tcp:127.0.0.1:22"
	if runtime.Yard.YardKind == domain.YardVM {
		address := state.Instance.Devices["eth0"]["ipv4.address"]
		if runtime.environmentValue("VM_PIN_IPV4") == "1" {
			if _, overridden := state.Instance.LocalDevices["eth0"]; overridden {
				return false, errors.New("VM SSH transport requires profile-pinned eth0 without a local override")
			}
			address = state.ProfileDevices["eth0"]["ipv4.address"]
		}
		if address == "" || !runtime.vmSSHRelayConverged(ctx, address, port) {
			return false, nil
		}
	} else if device["type"] != "proxy" || device["listen"] != "tcp:127.0.0.1:"+port ||
		device["connect"] != connect {
		return false, nil
	}
	home := runtime.Yard.Paths.OperatorHome
	if home == "" {
		home = runtime.environmentValue("HOME")
	}
	yardName := runtime.Yard.YardName
	snippet := domain.NameArtifacts(home, "", yardName).SSHSnippet
	snippetContents, err := os.ReadFile(snippet)
	sshHost := runtime.Yard.SSHHost
	if sshHost == "" {
		sshHost = runtime.environmentDefault("SSH_HOST", "yard")
	}
	if err != nil || !hasLine(string(snippetContents), "Host "+sshHost) ||
		hasLine(string(snippetContents), "Host "+sshHost+".code") ||
		hasLine(string(snippetContents), "    LocalForward 127.0.0.1:8765 127.0.0.1:8765") ||
		!hasLine(string(snippetContents), "    Port "+port) ||
		!hasLine(string(snippetContents), "    StrictHostKeyChecking yes") {
		return false, nil
	}
	if runtime.Yard.ForwardSSHAgent != hasDirective(string(snippetContents), "ForwardAgent", "yes") {
		return false, nil
	}
	if !hasDirective(string(snippetContents), "IdentitiesOnly", "yes") {
		return false, nil
	}
	configContents, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if err != nil || !hasLine(string(configContents), "Include "+filepath.Base(snippet)) {
		return false, nil
	}
	subyardHome := runtime.Yard.Paths.DataHome
	if subyardHome == "" {
		subyardHome = runtime.environmentValue("SUBYARD_HOME")
	}
	if sshidentity.Classify(home, subyardHome, yardName) != sshidentity.Dedicated {
		return false, nil
	}
	knownHosts := filepath.Join(subyardHome, "ssh", "known_hosts")
	sshKeygen, err := runtime.executableFromPath("ssh-keygen")
	if err != nil {
		return false, nil
	}
	command := exec.CommandContext(ctx, sshKeygen, "-F", "[127.0.0.1]:"+port, "-f", knownHosts)
	command.Env = runtime.Environment
	if command.Run() != nil {
		return false, nil
	}
	instance := state.Instance
	if strings.EqualFold(instance.Status, "stopped") {
		return instanceIntentionallyStopped(instance), nil
	}
	if !strings.EqualFold(instance.Status, "running") {
		return false, nil
	}
	if runtime.Executor == nil {
		return false, errors.New("Incus executor is required")
	}
	user := runtime.Yard.DevUser
	if user == "" {
		user = runtime.environmentDefault("DEV_USER", "dev")
	}
	publicKey, valid := sshidentity.CanonicalPublicKey(subyardHome)
	if !valid {
		return false, nil
	}
	authorizedLine := publicKey
	if runtime.Yard.NestedE2EVMs {
		authorizedLine = `from="127.0.0.1,::1" ` + publicKey
	}
	request := ports.InstanceExecRequest{Command: []string{
		"grep", "-qxF", "--", authorizedLine, "/home/" + user + "/.ssh/authorized_keys",
	}}
	result, err := runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, request)
	if result.ExitCode != 0 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !applied {
		if _, change, err := runtime.accessRenewal(ctx); err == nil && change.Changed {
			return false, nil
		}
	}
	script, err := os.ReadFile(filepath.Join(runtime.RepositoryRoot, "scripts", "ssh-agent-environment.sh"))
	if err != nil {
		return false, err
	}
	result, err = runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName,
		ports.InstanceExecRequest{Command: []string{"sh", "-eu", "-s", "--", "check", user}, Stdin: script})
	if result.ExitCode != 0 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !domain.SafeName(user) {
		return false, errors.New("profile guest environment requires a valid development user")
	}
	definitions, err := runtime.profileDefinitions()
	if err != nil {
		return false, err
	}
	for _, definition := range definitions {
		if definition.GuestEnvironment == nil {
			continue
		}
		hook, err := runtime.readProfileHook(definition, definition.GuestEnvironment.Handler)
		if err != nil {
			return false, fmt.Errorf("read profile guest environment hook for %s: %w", definition.Name, err)
		}
		result, err := runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName,
			ports.InstanceExecRequest{Command: []string{"sh", "-eu", "-s", "--", "check", user}, Stdin: hook})
		if err != nil {
			return false, err
		}
		if result.ExitCode != 0 {
			return false, nil
		}
	}
	keepalive, err := os.ReadFile(filepath.Join(runtime.RepositoryRoot, "scripts", "ssh-client-alive.sh"))
	if err != nil {
		return false, err
	}
	result, err = runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName,
		ports.InstanceExecRequest{Command: []string{"sh", "-eu", "-s", "--", "check"}, Stdin: keepalive})
	var guestExit *ports.GuestExitError
	if result.ExitCode == 1 && errors.As(err, &guestExit) && guestExit.Code == 1 {
		return false, nil
	}
	if result.ExitCode != 0 || err != nil {
		return false, err
	}
	// Releases 0.35 and 0.36 published an owner SSH route that nothing reads any more.
	result, err = runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName,
		ports.InstanceExecRequest{Command: []string{"sh", "-eu", "-c", retiredOwnerSSHRouteCheck}})
	if result.ExitCode != 0 {
		return false, nil
	}
	return err == nil, err
}

const retiredOwnerSSHRouteCheck = `[ ! -e /etc/subyard/ssh.json ] && [ ! -L /etc/subyard/ssh.json ]`

func (runtime Runtime) vmSSHRelayConverged(ctx context.Context, address, port string) bool {
	unitDir := runtime.environmentDefault("SUBYARD_SSH_RELAY_UNIT_DIR", "/etc/systemd/system")
	systemctl, err := runtime.executableFromPath("systemctl")
	if err != nil {
		return false
	}
	expectedUID := 0
	if raw := runtime.environmentValue("SUBYARD_SSH_RELAY_EXPECTED_UID"); raw != "" {
		expectedUID, err = strconv.Atoi(raw)
		if err != nil {
			return false
		}
	}
	portNumber, err := strconv.Atoi(port)
	return err == nil && sshrelay.Ready(ctx, unitDir, expectedUID,
		portNumber, address, systemctl)
}

// integrationPlanConverged reports whether the integration plan has no work.
// The provision stage recreates a missing integration substrate (the bare
// precondition), so that is pending work, not a refusal.
func integrationPlanConverged(plan IntegrationPlan, err error) (bool, error) {
	if err == errIntegrationSubstrateUnavailable {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !plan.Changed, nil
}

func provisionPasswdProbe(user string) []string {
	return []string{"sh", "-c", `id "$1" >/dev/null && getent passwd "$1"`, "subyard", user}
}

func provisionUsageProbe(path, owner string) []string {
	return []string{"sh", "-c", `
status=$(stat -c '%F|%a|%u:%g' "$1") || exit 1
[ "$status" = "$2" ] || exit 1
magic=$(od -An -tx1 -N4 "$1") || exit 1
[ "$(printf '%s' "$magic" | tr -d '[:space:]')" = 7f454c46 ] || exit 1
exec "$1" --version
`, "subyard", path, "regular file|755|" + owner}
}

func (runtime Runtime) provisionAgentCommands() ([]string, error) {
	commands := make([]string, 0)
	for _, agent := range strings.Fields(runtime.environmentValue("CODING_TOOL_INTEGRATIONS")) {
		provision := runtime.environmentValue("AGENT_" + agent + "_PROVISION")
		if provision == "" {
			continue
		}
		if !regularFile(provision) {
			return nil, owned(agent, fmt.Errorf("agent %s provision hook is missing", agent))
		}
		command := runtime.environmentValue("AGENT_" + agent + "_COMMAND")
		if command == "" && safeCommand(runtime.environmentValue("AGENT_"+agent+"_CHECK")) {
			// Configuration-only hooks publish no executable. Their explicit package
			// check supplies convergence in init, prepared integration and activation.
			continue
		}
		if !safeCommand(command) {
			return nil, owned(agent, fmt.Errorf("agent %s command is invalid", agent))
		}
		commands = append(commands, command)
	}
	return commands, nil
}

func (runtime Runtime) provisionAgentChecks() ([]string, error) {
	checks := make([]string, 0)
	for _, agent := range strings.Fields(runtime.environmentValue("CODING_TOOL_INTEGRATIONS")) {
		check := runtime.environmentValue("AGENT_" + agent + "_CHECK")
		if check == "" {
			continue
		}
		if !safeCommand(check) {
			return nil, owned(agent, fmt.Errorf("agent %s check command is invalid", agent))
		}
		checks = append(checks, check)
	}
	return checks, nil
}

func (runtime Runtime) provisionLinksConverged(ctx context.Context, home string) (bool, error) {
	for _, entry := range strings.Fields(runtime.environmentValue("HOST_LINKS")) {
		parts := strings.Split(entry, ":")
		if len(parts) < 2 || parts[0] == "" || !filepath.IsAbs(parts[1]) {
			continue
		}
		components := strings.Split(strings.TrimPrefix(parts[1], "/"), "/")
		if len(components) < 3 {
			continue
		}
		mountRoot := "/" + filepath.Join(components[:3]...)
		mounted, err := runtime.guestCheck(ctx, []string{"test", "-d", mountRoot})
		if err != nil {
			return false, err
		}
		if !mounted {
			continue
		}
		link := filepath.Join(home, parts[0])
		present, err := runtime.guestCheck(ctx,
			[]string{"sh", "-c", `[ -e "$1" ] || [ -L "$1" ]`, "subyard", link})
		if err != nil || !present {
			return false, err
		}
	}
	return true, nil
}

func (runtime Runtime) guestCheck(ctx context.Context, command []string) (bool, error) {
	_, ok, err := runtime.guestObserve(ctx, command)
	return ok, err
}

func (runtime Runtime) guestObserve(
	ctx context.Context,
	command []string,
) (ports.InstanceExecResult, bool, error) {
	result, err := runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName,
		ports.InstanceExecRequest{Command: command})
	if err == nil {
		return result, true, nil
	}
	if result.ExitCode != 0 {
		return result, false, nil
	}
	return result, false, err
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func safeCommand(command string) bool {
	if command == "" {
		return false
	}
	for _, character := range command {
		if !((character >= 'A' && character <= 'Z') || (character >= 'a' && character <= 'z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("._-", character)) {
			return false
		}
	}
	return true
}

func instanceIntentionallyStopped(instance ports.InstanceInfo) bool {
	return application.InstanceIntentionallyStopped(instance)
}

func (runtime Runtime) verifyPowerReconciler(ctx context.Context) (bool, error) {
	if runtime.powerReconcilerConverged(ctx) {
		return true, nil
	}
	// The power installer applies the host egress rules, which a foreign
	// bridge port refuses: refuse before it runs.
	if service, ok := runtime.NetworkPolicy.(*yardnetwork.Service); ok && service != nil {
		if err := service.CheckEgress(ctx, ""); errors.Is(err, yardnetwork.ErrForeignBridgePort) {
			return false, err
		}
	}
	return false, nil
}

func (runtime Runtime) powerReadyForFinalize(ctx context.Context) (bool, error) {
	ready, err := runtime.incusReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.InstanceFound {
		return false, err
	}
	bridge := runtime.environmentDefault("INCUS_BRIDGE",
		runtime.environmentDefault("INCUS_NETWORK", "incusbr0"))
	if !application.PowerMetadataReadyForFinalize(state.Instance, bridge) {
		return false, nil
	}
	return runtime.powerReconcilerConverged(ctx), nil
}

// networkManagerGuardPath is replaced only by tests.
var networkManagerGuardPath = hostruntime.NetworkManagerGuardPath

func (runtime Runtime) powerReconcilerConverged(ctx context.Context) bool {
	reconciler := runtime.environmentDefault("SUBYARD_POWER_RECONCILER_PATH",
		"/usr/local/libexec/subyard/yard-boot-reconcile")
	engineSource := runtime.environmentValue("SUBYARD_POWER_ENGINE_SOURCE")
	unit := runtime.environmentDefault("SUBYARD_POWER_UNIT_PATH",
		"/etc/systemd/system/subyard-power-reconcile.service")
	if engineSource == "" || !executable(reconciler) || !sameFile(engineSource, reconciler) {
		return false
	}
	contents, err := os.ReadFile(unit)
	template, templateErr := os.ReadFile(filepath.Join(runtime.RepositoryRoot,
		"config", "systemd", "subyard-power-reconcile.service.in"))
	if err != nil || templateErr != nil {
		return false
	}
	contracts, err := ownerpublication.Load(runtime.RepositoryRoot)
	if err != nil {
		return false
	}
	snapshot, err := ownerpublication.Encode(contracts)
	if err != nil {
		return false
	}
	suffix := "\n[Service]\nEnvironment=SUBYARD_PUBLICATION_CONTRACTS=" + snapshot + "\n"
	if string(contents) != strings.ReplaceAll(string(template), "@SUBYARD_POWER_RECONCILER@", reconciler)+suffix {
		return false
	}
	// The guest-reset watcher beside the unit runs the same engine.
	watchUnit := filepath.Join(filepath.Dir(unit), "subyard-guest-reset-watch.service")
	watch, err := os.ReadFile(watchUnit)
	watchTemplate, templateErr := os.ReadFile(filepath.Join(runtime.RepositoryRoot,
		"config", "systemd", "subyard-guest-reset-watch.service.in"))
	if err != nil || templateErr != nil ||
		string(watch) != strings.ReplaceAll(string(watchTemplate), "@SUBYARD_POWER_RECONCILER@", reconciler)+suffix {
		return false
	}
	// The nftables.service drop-in beside the unit re-applies the egress table.
	dropIn, err := os.ReadFile(filepath.Join(filepath.Dir(unit), "nftables.service.d", "subyard-egress.conf"))
	dropInTemplate, templateErr := os.ReadFile(filepath.Join(runtime.RepositoryRoot,
		"config", "systemd", "subyard-nftables-egress.conf.in"))
	if err != nil || templateErr != nil ||
		string(dropIn) != strings.ReplaceAll(string(dropInTemplate), "@SUBYARD_POWER_RECONCILER@", reconciler) {
		return false
	}
	systemctl, err := runtime.executableFromPath("systemctl")
	if err != nil {
		return false
	}
	for _, name := range []string{filepath.Base(unit), filepath.Base(watchUnit)} {
		if err := systemdunit.RequireFreshLoaded(ctx, systemctl, runtime.Environment, name); err != nil {
			return false
		}
		command := exec.CommandContext(ctx, systemctl, "is-enabled", "--quiet", name)
		command.Env = runtime.Environment
		if command.Run() != nil {
			return false
		}
	}
	return true
}

func (runtime Runtime) executableFromPath(name string) (string, error) {
	for _, directory := range filepath.SplitList(runtime.environmentValue("PATH")) {
		candidate := filepath.Join(directory, name)
		if executable(candidate) {
			return candidate, nil
		}
	}
	return exec.LookPath(name)
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func sameFile(left, right string) bool {
	leftContents, leftError := os.ReadFile(left)
	rightContents, rightError := os.ReadFile(right)
	return leftError == nil && rightError == nil && string(leftContents) == string(rightContents)
}

func hasLine(contents, wanted string) bool {
	for _, line := range strings.Split(contents, "\n") {
		if line == wanted {
			return true
		}
	}
	return false
}

func hasDirective(contents, name, value string) bool {
	for _, line := range strings.Split(contents, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == name && fields[1] == value {
			return true
		}
	}
	return false
}

func (runtime Runtime) environmentDefault(name, fallback string) string {
	if value := runtime.environmentValue(name); value != "" {
		return value
	}
	return fallback
}

func (runtime Runtime) runScript(
	ctx context.Context,
	output io.Writer,
	name string,
	arguments ...string,
) error {
	path := filepath.Join(runtime.RepositoryRoot, "scripts", name)
	return runtime.runPath(ctx, output, path, arguments...)
}

func (runtime Runtime) runScriptEnvironment(
	ctx context.Context,
	output io.Writer,
	overrides map[string]string,
	name string,
	arguments ...string,
) error {
	path := filepath.Join(runtime.RepositoryRoot, "scripts", name)
	environment := append([]string(nil), runtime.rootEnvironment(runtime.Environment)...)
	for name, value := range overrides {
		prefix := name + "="
		replaced := false
		for index := range environment {
			if strings.HasPrefix(environment[index], prefix) {
				environment[index] = prefix + value
				replaced = true
			}
		}
		if !replaced {
			environment = append(environment, prefix+value)
		}
	}
	return runtime.runPathEnvironment(ctx, output, environment, path, arguments...)
}

func (runtime Runtime) runPath(
	ctx context.Context,
	output io.Writer,
	path string,
	arguments ...string,
) error {
	return runtime.runPathEnvironment(ctx, output, runtime.rootEnvironment(runtime.Environment), path, arguments...)
}

func (runtime Runtime) runPathEnvironment(
	ctx context.Context,
	output io.Writer,
	environment []string,
	path string,
	arguments ...string,
) error {
	childRoot := runtime.RepositoryRoot
	if strings.HasPrefix(childRoot, "/proc/self/fd/") {
		// A script interpreter reopens its named script after exec has closed
		// our CLOEXEC repository descriptor. Qualify only this retained root;
		// the helper owns it throughout every read-only probe. Mutations use
		// their separately retained immutable execution tree.
		childRoot = strings.Replace(childRoot, "/proc/self/", fmt.Sprintf("/proc/%d/", os.Getpid()), 1)
		path = replaceRepositoryLabel(path, runtime.RepositoryRoot, childRoot)
		environment = append([]string(nil), environment...)
		for index := range environment {
			environment[index] = replaceRepositoryLabel(environment[index], runtime.RepositoryRoot, childRoot)
		}
	}
	if (filepath.Base(path) == "04-provision-subyard.sh" || filepath.Base(path) == "refresh-installed-guest-runtime.sh") && runtime.guestFactsAvailable() {
		environment = append(append([]string(nil), environment...), "SUBYARD_GUEST_RUNTIME_FACTS="+string(runtime.guestRuntimeFacts()))
	}
	probe := ctx.Value(readOnlyProbeKey{}) != nil
	command := exec.Command(path, arguments...)
	if probe {
		command = exec.CommandContext(ctx, path, arguments...)
	}
	command.Dir = childRoot
	command.Env = environment
	command.Stdin = runtime.Stdin
	command.Stdout = output
	command.Stderr = output
	if probe {
		// The child's own group is a background group of the operator's terminal.
		// Reading it or changing its modes, as `incus exec` does, stops the child.
		if input, ok := command.Stdin.(*os.File); ok && term.IsTerminal(int(input.Fd())) {
			command.Stdin = nil
		}
		childwork.Probe(command)
	}
	// Resolve only the current engine's transport label. The parent remains
	// alive while its child uses the same executing image through this
	// process-qualified path.
	if self, err := os.Executable(); err == nil && strings.HasPrefix(self, "/memfd:") {
		command.Env = append([]string(nil), command.Env...)
		for index, entry := range command.Env {
			key, value, _ := strings.Cut(entry, "=")
			if value == self && (key == "SUBYARD_DISPATCHER_PATH" || key == "SUBYARD_POWER_ENGINE_SOURCE") {
				command.Env[index] = key + "=" + fmt.Sprintf("/proc/%d/exe", os.Getpid())
			}
		}
	}
	run := func() error { return childwork.RunScript(ctx, command) }
	if probe {
		run = command.Run
	}
	if err := run(); err != nil {
		return fmt.Errorf("reconcile adapter %s: %w", strings.Join(arguments, " "), err)
	}
	return nil
}

func (runtime Runtime) profileServicesConverged(ctx context.Context) (bool, error) {
	observation, err := runtime.observeProfileServices(ctx, false)
	return observation.Converged, err
}

// Post-apply checks get SUBYARD_PROFILE_POST_APPLY=1: a hook may accept an external
// source that apply could not fetch, while its ordinary check retries it on the next init.
func (runtime Runtime) observeProfileServices(ctx context.Context, postApply bool) (ports.ReconcileStageObservation, error) {
	ctx = readOnlyProbeContext(ctx)
	environment := map[string]string{"SUBYARD_PROFILE_DIAGNOSTICS": "1"}
	if postApply {
		environment["SUBYARD_PROFILE_POST_APPLY"] = "1"
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil {
		return ports.ReconcileStageObservation{}, err
	}
	if state.InstanceFound && strings.EqualFold(state.Instance.Status, "stopped") && instanceIntentionallyStopped(state.Instance) {
		environment["SUBYARD_PROFILE_STOPPED"] = "1"
	}
	output := &profileRuntimeBoundedBuffer{limit: 256}
	err = runtime.runScriptEnvironment(ctx, output, environment, "profile-services.sh", "--check")
	return profileServiceObservation(output.String(), output.exceeded, err)
}

func profileServiceObservation(output string, exceeded bool, err error) (ports.ReconcileStageObservation, error) {
	if err == nil {
		observation := ports.ReconcileStageObservation{Converged: true}
		for _, line := range strings.Split(output, "\n") {
			owner, code, found := strings.Cut(strings.TrimPrefix(line, "profile service advisory owner="), " code=")
			if !exceeded && found && "profile service advisory owner="+owner+" code="+code == line && domain.SafeName(owner) && profile.ValidServiceAdvisory(code) {
				observation.Advisories = append(observation.Advisories, ports.ProfileAdvisory{Owner: owner, Code: code})
			}
		}
		return observation, nil
	}
	observation := ports.ReconcileStageObservation{}
	var exit *exec.ExitError
	fields := strings.Fields(output)
	if !exceeded && errors.As(err, &exit) && (len(fields) == 5 || len(fields) == 6) && strings.Join(fields[:3], " ") == "profile service check" {
		if len(fields) == 6 {
			reason := strings.TrimPrefix(fields[5], "reason=")
			if fields[5] != "reason="+reason || !profile.ValidServiceReadinessReason(reason) {
				return observation, errors.New("profile service check unavailable")
			}
			observation.Reason = reason
		}
		owner := strings.TrimPrefix(fields[3], "owner=")
		code, parseErr := strconv.Atoi(strings.TrimPrefix(fields[4], "native-exit="))
		if fields[3] == "owner="+owner && fields[4] == "native-exit="+strconv.Itoa(code) && domain.SafeName(owner) && parseErr == nil && code == exit.ExitCode() && code > 0 && code <= 255 {
			observation.Owner, observation.NativeExit = owner, code
			if code == 1 {
				return observation, nil
			}
			return observation, fmt.Errorf("profile service check failed (owner=%s native-exit=%d)", owner, code)
		}
	}
	return observation, errors.New("profile service check unavailable")
}

// Scoped profile operations never enter the general init reconciler.
func (runtime Runtime) ProfileServiceConverged(ctx context.Context, name string) (bool, error) {
	observation, err := runtime.ProfileServiceObservation(ctx, name)
	return observation.Converged, err
}

// ProfileServiceObservation retains the same bounded check used for convergence.
func (runtime Runtime) ProfileServiceObservation(ctx context.Context, name string) (ports.ReconcileStageObservation, error) {
	return runtime.scopedProfileServiceObservation(ctx, name, map[string]string{"SUBYARD_PROFILE_DIAGNOSTICS": "1"})
}

// ProfileServicePostApplyConverged is the scoped post-apply check, with the same
// SUBYARD_PROFILE_POST_APPLY contract as the init post-apply stage check.
func (runtime Runtime) ProfileServicePostApplyConverged(ctx context.Context, name string) (bool, error) {
	observation, err := runtime.scopedProfileServiceObservation(ctx, name, map[string]string{"SUBYARD_PROFILE_DIAGNOSTICS": "1", "SUBYARD_PROFILE_POST_APPLY": "1"})
	return observation.Converged, err
}

func (runtime Runtime) scopedProfileServiceObservation(ctx context.Context, name string, environment map[string]string) (ports.ReconcileStageObservation, error) {
	ctx = readOnlyProbeContext(ctx)
	output := &profileRuntimeBoundedBuffer{limit: 256}
	err := runtime.runScriptEnvironment(ctx, output, environment, "profile-services.sh", "--check", name)
	return profileServiceObservation(output.String(), output.exceeded, err)
}

func (runtime Runtime) ApplyProfileService(ctx context.Context, name string, artifacts []ports.TeardownArtifact) error {
	if artifacts != nil {
		payload, err := json.Marshal(artifacts)
		if err != nil {
			return err
		}
		return runtime.runScriptEnvironment(ctx, runtime.Stderr, map[string]string{"SUBYARD_TEARDOWN_ARTIFACTS": string(payload)}, "profile-services.sh", "--remove", name)
	}
	return runtime.runScript(ctx, runtime.Stderr, "profile-services.sh", "--yes", name)
}

// RefreshProfiles runs the best-effort init refresh of profile owner services.
// Its failure is a warning for the caller; profiles report details themselves.
func (runtime Runtime) RefreshProfiles(ctx context.Context) error {
	return runtime.runScript(ctx, runtime.Stderr, "profile-services.sh", "--init-refresh")
}

// TeardownInventory is read-only and must be called when the reset is planned.
func (runtime Runtime) TeardownInventory(ctx context.Context) ([]ports.TeardownResource, error) {
	if runtime.Incus == nil {
		return nil, errors.New("exact reset teardown inventory adapter is required")
	}
	resources, err := runtime.Incus.TeardownInventory(ctx, runtime.Yard.IncusProject)
	if err != nil {
		return nil, err
	}
	shared, err := runtime.Incus.TeardownSharedInventory(ctx, firstTeardownPool(runtime.environmentValue("STORAGE_POOL"), runtime.environmentValue("SRV_POOL")), runtime.Yard.IncusBridge)
	resources = append(resources, shared...)
	if resources == nil && err == nil {
		resources = []ports.TeardownResource{}
	}
	return resources, err
}

func firstTeardownPool(pool, srvPool string) string {
	if pool != "" {
		return pool
	}
	return srvPool
}

// ApplyHostPowerRuntime is the fixed host-power component operation. Its ordinary
// stage caller and the release native helper share the same implementation.
func (runtime Runtime) ApplyHostPowerRuntime(ctx context.Context) error {
	operator, err := runtime.operatorIdentity()
	if err != nil {
		return err
	}
	return runtime.runScriptEnvironment(ctx, runtime.Stderr, map[string]string{"SUBYARD_USER": operator.Username}, "install-power-reconciler.sh", "--yes")
}

// ApplyTestVMBrokerRuntime owns broker configuration semantics, not release order.
func (runtime Runtime) ApplyTestVMBrokerRuntime(ctx context.Context) error {
	intent, err := runtime.powerService().Ensure(ctx, runtime.Yard)
	if err != nil {
		return err
	}
	if runtime.Yard.NestedE2EVMs {
		if err := runtime.runScriptEnvironment(ctx, runtime.Stderr, map[string]string{
			"SUBYARD_TEST_VMS_SINK_ENGINE_SOURCE": runtime.environmentValue(
				"SUBYARD_DISPATCHER_PATH",
			),
		}, "install-test-vms-host-sink.sh", "--yes"); err != nil {
			return err
		}
	}
	backend, err := runtime.testVMBackend(intent.Desired)
	if err != nil {
		return err
	}
	return backend.Apply(ctx)
}
