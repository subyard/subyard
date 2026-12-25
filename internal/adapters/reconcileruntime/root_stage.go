package reconcileruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// StageRoot says what a pending stage does as root on the host in the present
// state, or "" when it needs no root. It is the only table of root stages: a new
// root step of a stage belongs here. A fact that cannot be read counts as root,
// and so does a stage without an entry.
func (runtime Runtime) StageRoot(ctx context.Context, stage ports.ReconcileStageID) string {
	ctx = readOnlyProbeContext(ctx)
	switch stage {
	case ports.ReconcileStageProject, ports.ReconcileStagePowerImport,
		ports.ReconcileStageGitIdentity, ports.ReconcileStageSecurity:
		return ""
	case ports.ReconcileStageIncus:
		return "install or configure Incus"
	case ports.ReconcileStageNetwork:
		return "open the host network for the yard bridge"
	case ports.ReconcileStageNetworkPolicy:
		return runtime.networkPolicyRoot(ctx)
	case ports.ReconcileStageInstance:
		return runtime.startRoot(ctx, true) // it may restart a running yard
	case ports.ReconcileStageMounts:
		return "create and mount the yard's host directories"
	case ports.ReconcileStageProvision:
		// Drifted host egress rules are not foreseen here: ApplyEgressAsRoot asks itself.
		if why := runtime.StageRoot(ctx, ports.ReconcileStageSSH); why != "" {
			return why
		}
		return runtime.profileRuntimesRoot(ctx)
	case ports.ReconcileStageTestVMs:
		if runtime.Yard.NestedE2EVMs {
			return "install the test VM host service"
		}
		instance, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
		if err == nil && strings.EqualFold(instance.Status, "running") {
			return ""
		}
		return runtime.startRoot(ctx, true)
	case ports.ReconcileStageSSH:
		if runtime.Yard.YardKind != domain.YardVM || runtime.sshRelayCurrent(ctx) {
			return ""
		}
		return "install the VM SSH relay"
	case ports.ReconcileStageProfileServices:
		if current, err := runtime.scriptConverged(ctx, "profile-services.sh", "--check-root"); err == nil && current {
			return ""
		}
		return "change profile services on the host"
	case ports.ReconcileStageExtras:
		if extras, err := runtime.extrasContext(); err == nil && extras["SUBYARD_EXTRAS_MOUNTS"] == "" {
			return ""
		}
		return "create the host directories of requested mounts"
	case ports.ReconcileStagePower:
		return "install the host boot reconciler"
	case ports.ReconcileStageKeys:
		if current, err := runtime.scriptConverged(ctx, "install-keys-auto-sync.sh", "--check-root"); err == nil && current {
			return ""
		}
		return "keep your user services running after logout"
	case ports.ReconcileStageProfileRuntimes:
		return runtime.profileRuntimesRoot(ctx)
	case ports.ReconcileStageFinalize:
		return runtime.finalizeRoot(ctx)
	default:
		return "apply init stage " + string(stage)
	}
}

// ProfileServiceRoot is StageRoot for applying, or removing, one profile service.
func (runtime Runtime) ProfileServiceRoot(ctx context.Context, name string, remove bool) string {
	environment := map[string]string{}
	if remove {
		environment["ENVIRONMENT_PROFILES"] = "" // The hook takes away what a deselected profile has.
	}
	if err := runtime.runScriptEnvironment(readOnlyProbeContext(ctx), nil, environment, "profile-services.sh", "--check-root", name); err != nil {
		return "change profile services on the host"
	}
	return ""
}

func (runtime Runtime) networkPolicyRoot(ctx context.Context) string {
	if runtime.NetworkPolicy == nil {
		return "apply the yard network policy"
	}
	stage, err := runtime.NetworkStage(ctx)
	if err != nil {
		return "apply the yard network policy"
	}
	if _, planned := runtime.NetworkPolicy.(networkStagePlanner); !planned && stage.Work {
		return "apply the yard network policy"
	}
	return stage.Root
}

// startRoot is what a guarded yard start of init needs root for. starts is false
// when a running yard is known to stay up.
func (runtime Runtime) startRoot(ctx context.Context, starts bool) string {
	// An instance that does not exist or cannot be read is created or refused
	// by the stage without root.
	instance, _ := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
	steps, err := application.StartRoot(ctx, runtime.Incus, runtime.Yard, instance, runtime.environmentValue("VM_CPU_WEIGHT"), starts,
		func(ctx context.Context) (bool, error) {
			return hostruntime.NetworkManagerActive(ctx, runtime.Environment)
		})
	if err != nil {
		return "start the yard"
	}
	return strings.Join(steps, " and to ")
}

func (runtime Runtime) finalizeRoot(ctx context.Context) string {
	instance, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
	if err == nil && application.ProjectHookStoppedIntentPreserved(instance) {
		return ""
	}
	if err == nil && len(ownerpublication.Deferred(instance)) != 0 {
		return "schedule the publication retry"
	}
	return runtime.startRoot(ctx, err != nil || !strings.EqualFold(instance.Status, "running"))
}

func (runtime Runtime) profileRuntimesRoot(ctx context.Context) string {
	observations, err := runtime.ObserveProfileRuntimes(ctx)
	if err != nil {
		return "refresh a profile runtime"
	}
	for _, observation := range observations {
		if observation.State == ports.RuntimeStateStale && observation.RootCommand != "" {
			return "run " + observation.RootCommand
		}
	}
	return ""
}

func (runtime Runtime) sshRelayCurrent(ctx context.Context) bool {
	state, err := runtime.reconcileState(ctx)
	if err != nil || !state.InstanceFound {
		return false
	}
	address := state.Instance.Devices["eth0"]["ipv4.address"]
	if runtime.environmentValue("VM_PIN_IPV4") == "1" {
		address = state.ProfileDevices["eth0"]["ipv4.address"]
	}
	port := runtime.environmentDefault("SSH_PORT", "2222")
	if runtime.Yard.SSHPort != 0 {
		port = strconv.Itoa(runtime.Yard.SSHPort)
	}
	if address == "" {
		return false
	}
	current, err := runtime.scriptConverged(ctx, "install-ssh-relay.sh", "--check", port, address)
	return err == nil && current
}

// authorizeRoot asks for root right before a step that needs it. Without
// AuthorizeRoot the caller brought the authorization, or the scripts ask.
func (runtime Runtime) authorizeRoot(ctx context.Context, why string) error {
	if runtime.AuthorizeRoot == nil || why == "" {
		return nil
	}
	return runtime.AuthorizeRoot(ctx, why)
}

// rootEnvironment tells a script about an authorization granted after this
// runtime was built. It covers the check after a stage too: only an authorized
// one may read root-owned results back.
func (runtime Runtime) rootEnvironment(environment []string) []string {
	if runtime.rootGranted == nil || !runtime.rootGranted.Load() {
		if runtime.rootRefusal != "" {
			return append(slices.Clone(environment), "SUBYARD_ROOT_REFUSAL="+runtime.rootRefusal)
		}
		return environment
	}
	const authorized = "SUBYARD_SUDO_PREAUTHORIZED="
	return append(slices.DeleteFunc(slices.Clone(environment), func(entry string) bool {
		return strings.HasPrefix(entry, authorized)
	}), authorized+"1")
}

// refuseUnforeseenRoot runs a stage in a session where nobody can answer a
// prompt. A root step that StageRoot did not foresee then fails in its script
// and ends as the refusal of authorize.
func (runtime Runtime) refuseUnforeseenRoot(ctx context.Context, stage func(Runtime) error) error {
	if !runtime.noRootPrompts || runtime.rootRefusal != "" || runtime.rootGranted.Load() {
		return stage(runtime)
	}
	directory, err := os.MkdirTemp("", "subyard-root-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	runtime.rootRefusal = filepath.Join(directory, "refusal")
	err = stage(runtime)
	if err == nil {
		return nil
	}
	why, readErr := os.ReadFile(runtime.rootRefusal)
	if readErr != nil {
		return err
	}
	if refusal := runtime.authorizeRoot(ctx, strings.TrimSpace(string(why))); refusal != nil {
		return fmt.Errorf("%w (%v)", refusal, err)
	}
	return err
}

// WithRootAuthorization makes every root step of a stage ask authorize first,
// right before it: the last guard when nothing foresaw the step. Without
// prompts, a script's root step that still did not ask is refused; with them,
// the script asks at the operator's terminal itself.
func (runtime Runtime) WithRootAuthorization(prompts bool, authorize func(context.Context, string) error) Runtime {
	runtime.noRootPrompts = !prompts
	granted := &atomic.Bool{}
	runtime.rootGranted = granted
	runtime.AuthorizeRoot = func(ctx context.Context, why string) error {
		err := authorize(ctx, why)
		if err == nil {
			granted.Store(true)
		}
		return err
	}
	if service, ok := runtime.NetworkPolicy.(*yardnetwork.Service); ok && service != nil && service.ApplyEgressAsRoot != nil {
		guarded := *service
		guarded.ApplyEgressAsRoot = func(ctx context.Context) error {
			if err := runtime.AuthorizeRoot(ctx, "apply the host egress rules"); err != nil {
				return err
			}
			return service.ApplyEgressAsRoot(ctx)
		}
		runtime.NetworkPolicy = &guarded
	}
	return runtime
}
