package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
)

// A stopped guest cannot supply account authority. This prefix authorizes only
// a temporary, guarded boot and the same bounded init scope. Every actual
// account recipe is freshly verified after boot, before any account mutation.
// identityInspectionWithoutIncus reports an unreachable Incus with no pending developer identity
// rename. Before Incus is reachable no yard instance exists to inspect, and ordinary init installs
// Incus or reports its own refusal. A pending rename still fails closed on its native query.
func identityInspectionWithoutIncus(ctx context.Context, runtime Platform, yard domain.Context) bool {
	if runtime.Instances() == nil {
		return false
	}
	if _, err := runtime.Instances().Server(ctx); err == nil {
		return false
	}
	home := yard.Paths.ConfigHome
	if _, err := os.Lstat(home); os.IsNotExist(err) {
		return true
	}
	marker, err := config.ReadPersistentFileSnapshot(home, config.DeveloperIdentityMarkerPath(home, yard.YardName))
	return err == nil && !marker.Exists
}

func (service *Service) PrepareIdentityInspection(ctx context.Context, init IdentityInit) (*Operation, error) {
	loaded, request := init.Loaded, init.Request
	if service.Supplied || service.ReleaseChild {
		return nil, nil
	}
	runtime, yard := service.Open(loaded, nil).(Platform), loaded.Context
	if identityInspectionWithoutIncus(ctx, runtime, yard) {
		return nil, nil
	}
	instance, err := runtime.Instances().Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(instance.Status, "stopped") {
		return nil, nil
	}
	marker, err := config.ReadPersistentFileSnapshot(yard.Paths.ConfigHome, config.DeveloperIdentityMarkerPath(yard.Paths.ConfigHome, yard.YardName))
	if err != nil {
		return nil, err
	}
	if application.InstanceNeverInitialized(instance) && instance.Config["volatile.last_state.power"] == "" && !marker.Exists {
		// An init interrupted before the first start left a guest without accounts
		// to inspect; ordinary init finishes its first boot.
		return nil, nil
	}
	if request.Mode != Reconcile || request.Profile != "" || request.Adopt {
		if !marker.Exists {
			// Other modes keep their own account handling, as for a running
			// yard, and must not depend on identity hints or native bindings.
			return nil, nil
		}
		return nil, errors.New("stopped developer identity inspection requires plain init")
	}
	source, uuid, err := runtime.DeveloperIdentityObservationBinding(ctx)
	if err != nil {
		return nil, err
	}
	release, err := IdentityReleaseBinding(yard.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	hint, hintBefore, err := config.ReadAppliedIdentityHint(yard.Paths.ConfigHome, yard.YardName)
	if err != nil {
		return nil, err
	}
	// Teardown keeps the hint, so it can describe a deleted instance of this yard.
	trusted := hint != nil && hint.UUID == uuid && hint.Source == source && hint.Release == release
	if trusted && hint.User == yard.DevUser && hint.UID == yard.DevUID && !marker.Exists {
		return nil, nil
	}
	peers, err := service.Peers(loaded, false)
	if err != nil {
		return nil, err
	}
	inputs, err := service.CaptureInputs(loaded, "", peers)
	if err != nil {
		return nil, err
	}
	store, err := state.OpenProjectsReadOnly(yard.Paths.StateDir)
	if err != nil {
		return nil, err
	}
	projects, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	execution, hookRuntime, err := service.DeferredInitExecution(ctx, loaded, request, runtime, peers, projects, true)
	if err != nil {
		return nil, err
	}
	if loaded.Integrations.AllowsCodingTools {
		execution.IntegrationWarnings, err = runtime.IntegrationOwnershipNotices(ctx)
		if err != nil {
			return nil, err
		}
	}
	target := yard.IncusProject + "/" + yard.YardInstanceName
	description := fmt.Sprintf("temporarily start stopped yard to inspect its protected applied developer identity; if different, rename to %s and /home/%s preserving UID %d, primary GID and retained data; quiesce captured account services and SSH before account changes; preserve desired power", yard.DevUser, yard.DevUser, yard.DevUID)
	steps := IdentityPrerequisiteSteps(execution.OperationSteps(), target, description)
	steps[0].Decision = domain.StepConditional
	steps = append([]domain.OperationStep{{ID: "init.identity-inspection-start", Target: target, Observed: "stopped native yard; applied identity requires inspection", Desired: "temporary running state with original desired power", Decision: domain.StepApply, Verify: "same native UUID, source, configuration and project scope", Consequence: description}}, steps...)
	steps[1].DependsOn = []string{"init.identity-inspection-start"}
	steps = append(steps, domain.OperationStep{ID: "init.identity-inspection-restore", Target: target, Observed: "temporary inspection startup", Desired: "captured desired physical power", Decision: domain.StepConditional, Verify: "native power equals captured desired intent", Consequence: "restore desired physical power after successful inspected init"})
	var started *ports.InstanceInfo
	check := func(ctx context.Context, stopped bool) error {
		if err := inputs.Check(ctx, false); err != nil {
			return err
		}
		current, err := store.List(ctx)
		if err != nil {
			return err
		}
		if appoperation.StateDigest(current) != appoperation.StateDigest(projects) {
			return domain.ErrPlanStale
		}
		currentRelease, err := IdentityReleaseBinding(yard.Paths.ConfigHome)
		if err != nil {
			return err
		}
		if currentRelease != release {
			return domain.ErrPlanStale
		}
		_, currentHint, err := config.ReadAppliedIdentityHint(yard.Paths.ConfigHome, yard.YardName)
		if err != nil {
			return err
		}
		if config.BindPersistentSnapshot(currentHint) != config.BindPersistentSnapshot(hintBefore) {
			return domain.ErrPlanStale
		}
		currentMarker, err := config.ReadPersistentFileSnapshot(yard.Paths.ConfigHome, config.DeveloperIdentityMarkerPath(yard.Paths.ConfigHome, yard.YardName))
		if err != nil {
			return err
		}
		if config.BindPersistentSnapshot(currentMarker) != config.BindPersistentSnapshot(marker) {
			return domain.ErrPlanStale
		}
		observed, err := runtime.Instances().Instance(ctx, yard.IncusProject, yard.YardInstanceName)
		if err != nil {
			return err
		}
		if stopped && appoperation.StateDigest(observed) != appoperation.StateDigest(instance) || observed.Config["volatile.uuid"] != uuid {
			return domain.ErrPlanStale
		}
		if !stopped && (started == nil || !strings.EqualFold(observed.Status, "running") || identityInspectionInstanceBinding(observed) != identityInspectionInstanceBinding(*started)) {
			return domain.ErrPlanStale
		}
		if !stopped {
			// Guest hook facts become observable only now and can belong to an
			// interrupted rename. The continuation captures them itself, and its
			// hook scope is bound to this plan before anything is applied.
			return nil
		}
		return hookRuntime.CheckProjectHookPlan(ctx, true)
	}
	operation := &Operation{Execution: execution, HookPlan: execution.HookPlan}
	operation.ExactState = appoperation.StateDigest([]string{inputs.Binding(), appoperation.StateDigest(instance), appoperation.StateDigest(projects), source, release, appoperation.StateDigest(config.BindPersistentSnapshot(hintBefore)), execution.Adoption.binding(), strconv.FormatBool(execution.LegacyLeftover)})
	operation.Steps = func() []domain.OperationStep { return domain.CloneOperationSteps(steps) }
	operation.Assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return "yard.init.reconcile", domain.ActionDelta{Changed: true, Consequences: append([]string{description}, execution.Consequences()...)}, nil
	}
	operation.Refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := check(ctx, true); err != nil {
			return "", domain.ActionDelta{}, err
		}
		if err := execution.Adoption.Check(ctx, service, execution); err != nil {
			return "", domain.ActionDelta{}, err
		}
		return operation.Assess(ctx)
	}
	operation.Execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		unlock, err := service.Hold(ctx, loaded)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		err = func() error {
			if err := check(ctx, true); err != nil {
				return err
			}
			if err := execution.Adoption.Check(ctx, service, execution); err != nil {
				return err
			}
			rootSteps, err := service.StartRoot(ctx, loaded, instance)
			if err != nil {
				return err
			}
			if err := service.AuthorizeRoot(ctx, diagnostics, "start", rootSteps); err != nil {
				return err
			}
			power, err := service.Power()
			if err != nil {
				return err
			}
			// The runtime was built before sudo preparation; its guarded start and
			// finalize scripts need the verified result. Bindings exclude this flag.
			if service.SudoPreauthorized() {
				runtime = runtime.WithSudoPreauthorized()
			}
			// Ensure imports legacy missing intent from the captured stopped instance,
			// before temporary startup can make it appear intentionally running.
			expected, err := startIdentityInspectionPower(ctx, power, yard, instance, func() error { return runtime.RunMigrationPhysicalLifecycle(ctx, "start") })
			if err == nil {
				started = &expected
			}
			return err
		}()
		unlock()
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if err := check(ctx, false); err != nil {
			return domain.AdapterResult{}, err
		}
		if trusted && !marker.Exists {
			user, uid, err := runtime.VerifiedAppliedDeveloperIdentity(ctx)
			if err != nil {
				return domain.AdapterResult{}, err
			}
			if user != hint.User || uid != hint.UID {
				return domain.AdapterResult{}, fmt.Errorf("%w: stopped identity hint disagrees with guest authority", domain.ErrPlanStale)
			}
		}
		next := init
		next.Ordinary = init.Continued
		fresh, err := service.PrepareIdentityRename(ctx, next)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if fresh == nil {
			if fresh, err = init.Continued(ctx); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		if err := IdentityContinuationScope(steps, fresh.Steps()); err != nil {
			return domain.AdapterResult{}, err
		}
		if err := execution.HookPlan.CheckContinuationScope(fresh.HookPlan); err != nil {
			return domain.AdapterResult{}, err
		}
		result, err := fresh.Execute(ctx, orchestrator, diagnostics)
		if err != nil {
			return result, err
		}
		if err := service.PublishIdentityHint(ctx, loaded); err != nil {
			return result, err
		}
		if err := runtime.ApplyStage(ctx, ports.ReconcileStageFinalize); err != nil {
			return result, err
		}
		return result, nil
	}
	return operation, nil
}

// Record only the existing power service's writes, so boot's expected native
// envelope includes legacy intent import without accepting unrelated changes.
type identityPowerWriter struct {
	ports.InstanceConfigWriter
	updates map[string]string
}

func (writer *identityPowerWriter) SetInstanceConfig(ctx context.Context, project, name string, values map[string]string) error {
	if err := writer.InstanceConfigWriter.SetInstanceConfig(ctx, project, name, values); err != nil {
		return err
	}
	for key, value := range values {
		writer.updates[key] = value
	}
	return nil
}

func startIdentityInspectionPower(ctx context.Context, power application.PowerService, yard domain.Context, before ports.InstanceInfo, start func() error) (ports.InstanceInfo, error) {
	current, err := power.Instances.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return ports.InstanceInfo{}, err
	}
	if appoperation.StateDigest(current) != appoperation.StateDigest(before) || !strings.EqualFold(current.Status, "stopped") {
		return ports.InstanceInfo{}, domain.ErrPlanStale
	}
	expected := before
	expected.Config = maps.Clone(before.Config)
	expected.LocalConfig = maps.Clone(before.LocalConfig)
	if expected.Config == nil {
		expected.Config = map[string]string{}
	}
	if expected.LocalConfig == nil {
		expected.LocalConfig = map[string]string{}
	}
	writer := &identityPowerWriter{InstanceConfigWriter: power.Config, updates: map[string]string{}}
	power.Config = writer
	if _, err := power.Ensure(ctx, yard); err != nil {
		return ports.InstanceInfo{}, err
	}
	for key, value := range writer.updates {
		expected.Config[key] = value
		expected.LocalConfig[key] = value
	}
	if err := start(); err != nil {
		return ports.InstanceInfo{}, err
	}
	expected.Status = "Running"
	return expected, nil
}
func identityInspectionInstanceBinding(instance ports.InstanceInfo) string {
	instance.Status = ""
	return appoperation.StateDigest(instance.LifecycleBinding())
}
