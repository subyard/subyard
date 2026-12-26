package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/uninstall"
)

func (service *teardownService) restoreFullTeardown(execution *fullTeardown) error {
	saved, binding, err := (uninstall.RecoveryStore{Directory: service.Recovery, UID: uint32(os.Getuid())}).Read()
	if err != nil {
		return err
	}
	execution.RecoveryPlan, execution.RecoveryBinding, execution.resumed = saved, &binding, true
	if err := saved.CheckOwnerLock(); err != nil {
		return err
	}
	return nil
}

// rebindRestartedInstances accepts the yards of a plan whose host rebooted.
func (service *teardownService) rebindRestartedInstances(ctx context.Context, saved *uninstall.RecoveryPlan) error {
	if saved.Stage != uninstall.RecoveryPrepared && saved.Stage != uninstall.RecoveryProducersStopped {
		return nil
	}
	var refusals []error
	for index := range saved.Yards {
		yard := &saved.Yards[index]
		live, err := service.Incus.TeardownInventory(ctx, yard.Context.IncusProject)
		if err == nil {
			err = yard.RebindInstances(live)
		}
		if err != nil {
			refusals = append(refusals, fmt.Errorf("yard %s: %w", yard.Context.YardName, err))
		}
	}
	return domain.CollectRefusals(refusals...)
}

func (service *teardownService) executeFullTeardown(ctx context.Context, orchestrator *application.Orchestrator, current config.Loaded, operation domain.OperationPlan, execution *fullTeardown, diagnostics io.Writer) (result domain.AdapterResult, err error) {
	result = domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: operation.OperationID, Status: "ok"}
	if err = service.prepareTeardownPrivileges(ctx, execution, diagnostics); err != nil {
		return result, err
	}
	directory := service.Recovery
	if directory == "" {
		directory = execution.Installation.DataHome + ".uninstall"
	}
	for _, tree := range execution.Trees {
		if directory == tree.Path || strings.HasPrefix(directory, tree.Path+"/") {
			return result, errors.New("recovery root overlaps an approved removal root")
		}
	}
	store := uninstall.RecoveryStore{Directory: directory, UID: uint32(os.Getuid())}
	defer func() {
		if err != nil {
			fmt.Fprint(diagnostics, store.ResumeHint())
		}
	}()
	saved := &execution.RecoveryPlan
	binding := execution.RecoveryBinding
	if !execution.resumed {
		saved.BindOwnerLock(service.OwnerLock)
		saved.BindInstances()
		// Capture this goal once under the stable owner barrier, before first publication.
		saved.EpochBefore, err = uninstall.ReadOwnerEpoch(saved.Installation.DataHome)
		if err != nil {
			return result, err
		}
		if err = saved.Validate(uint32(os.Getuid())); err != nil {
			return result, err
		}
		if err = os.Mkdir(directory, 0700); err != nil {
			return result, fmt.Errorf("create exact full uninstall recovery root: %w", err)
		}
		if err = os.Chmod(directory, 0700); err != nil {
			return result, err
		}
		captured, saveErr := store.Save(*saved, nil)
		if saveErr != nil {
			return result, saveErr
		}
		binding = &captured
	}
	execution.RecoveryBinding = binding
	if saved.OwnerLock != nil {
		if service.OwnerLock == nil || saved.OwnerLock.Path != service.OwnerLock.Path {
			return result, errors.New("saved owner mutation lock is unavailable")
		}
		if err = saved.CheckOwnerLock(); err != nil {
			return result, err
		}
	}
	if binding != nil && filepath.Base(binding.Path) == ".plan-next" {
		if err = binding.Check(); err != nil {
			return result, err
		}
		original, publishErr := store.Save(*saved, nil)
		if publishErr != nil {
			return result, publishErr
		}
		*binding = original
	}
	if saved.OwnerLockExpired() {
		// One publication carries the new lock and the restarted instances.
		if err = service.rebindRestartedInstances(ctx, saved); err != nil {
			return result, err
		}
		rebound, bindErr := store.RebindOwnerLock(saved, *binding, *service.OwnerLock)
		if bindErr != nil {
			return result, bindErr
		}
		*binding = rebound
	}
	checkpoint := func() error {
		next, saveErr := store.Save(*saved, binding)
		if saveErr == nil {
			*binding = next
		}
		return saveErr
	}
	if !saved.AssetsReady {
		if err = store.PublishRuntime(*saved); err != nil {
			return result, err
		}
		saved.AssetsReady = true
		if err = checkpoint(); err != nil {
			return result, err
		}
	}
	// All following leaves use the retained engine and public assets, never a
	// runtime root that this operation may already have removed.
	retained := service.Retained(directory)
	if execution.resumed && (saved.Stage == uninstall.RecoveryPrepared || saved.Stage == uninstall.RecoveryProducersStopped) {
		for _, yard := range execution.Yards {
			agent, agentErr := service.Grants(yard.Context).CaptureLock(ctx)
			if agentErr != nil {
				return result, agentErr
			}
			if agent.State != "locked" && agent.Binding != yard.Snapshot.AgentBinding {
				return result, domain.ErrPlanStale
			}
			yard.Snapshot.Agent = agent
		}
	}

	// One runner serves every yard, so it admits the settings of each of them.
	admitted := current
	admitted.Environment = map[string]string{}
	maps.Copy(admitted.Environment, current.Environment)
	for _, yard := range saved.Yards {
		maps.Copy(admitted.Environment, yard.Environment)
	}
	orchestrator.Runner = retained.Runner(operation.OperationID, admitted)
	leaf := func(action string, values map[string]string) error {
		if bindErr := retained.bindFullPlanContext(execution, values); bindErr != nil {
			return bindErr
		}
		request := domain.AdapterRequest{Schema: domain.AdapterProtocolSchema, OperationID: operation.OperationID, Adapter: "teardown", Action: action, Arguments: []string{action, "--yes"}, Context: values}
		applied, stderr, runErr := orchestrator.RunAdapter(ctx, operation, request, nil)
		service.Diagnostics(diagnostics, stderr)
		if runErr != nil {
			return runErr
		}
		if applied.Status != "ok" {
			return errors.New("full uninstall physical leaf did not converge")
		}
		return nil
	}
	values := service.CommandContext(current)
	values["SUBYARD_DISPATCHER_PATH"] = retained.DispatcherPath
	values["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	processInfo, readProcessErr := os.ReadFile("/proc/self/stat")
	if readProcessErr != nil {
		return result, readProcessErr
	}
	processFields := strings.Fields(string(processInfo)[strings.LastIndex(string(processInfo), ")")+1:])
	if len(processFields) < 20 {
		return result, errors.New("owner process identity unavailable")
	}
	values["SUBYARD_TEARDOWN_PARENT_ID"] = fmt.Sprintf("%d:%s", os.Getpid(), processFields[19])
	if saved.Stage == uninstall.RecoveryPrepared || saved.Stage == uninstall.RecoveryProducersStopped {
		before := func() error {
			if len(saved.ProfileChecks) > 0 {
				if err := leaf("check-profiles", values); err != nil {
					return err
				}
			}
			if saved.Stage == uninstall.RecoveryPrepared {
				if len(saved.Services) > 0 {
					if err := leaf("stop-services", values); err != nil {
						return err
					}
				}
				saved.Stage = uninstall.RecoveryProducersStopped
				return checkpoint()
			}
			return nil
		}
		after := func() error {
			if len(saved.Shared) > 0 {
				payload, _ := json.Marshal(saved.Shared)
				values["SUBYARD_TEARDOWN_INVENTORY"] = string(payload)
				return leaf("remove-shared", values)
			}
			return nil
		}
		if _, err = retained.executeTeardownYards(ctx, orchestrator, current, operation, execution, diagnostics, before, after, leaf); err != nil {
			return result, err
		}
		saved.Stage = uninstall.RecoveryYardsRemoved
		if err = checkpoint(); err != nil {
			return result, err
		}
	}
	if saved.Stage == uninstall.RecoveryYardsRemoved {
		// No yard state refresh runs or arms a timer while the data home goes;
		// a rerun after an interruption here stops the timers again.
		finishYardState, retireErr := retained.RetireYardState(ctx, saved.Installation.DataHome)
		if retireErr != nil {
			return result, retireErr
		}
		err = removeFilesAfterYards(ctx, diagnostics, saved, func(action string) error { return leaf(action, values) }, checkpoint)
		finishYardState(diagnostics)
		if err != nil {
			return result, err
		}
		// The leaf may durably refine conditional private roots. Reload its exact
		// approved metadata rather than retaining a stale publication identity.
		reloaded, newBinding, readErr := store.Read()
		if readErr != nil {
			return result, readErr
		}
		execution.RecoveryPlan = reloaded
		*binding = newBinding
		saved = &execution.RecoveryPlan

		saved.Stage = uninstall.RecoveryFilesRemoved
		if err = checkpoint(); err != nil {
			return result, err
		}
	}
	for _, tree := range saved.Trees {
		if err = tree.VerifyRemoved(); err != nil {
			return result, err
		}
	}
	for _, launcher := range saved.Launchers {
		if _, statErr := os.Lstat(launcher.Path); !errors.Is(statErr, os.ErrNotExist) {
			return result, fmt.Errorf("approved launcher remains: %s", launcher.Path)
		}
	}
	for _, service := range saved.Services {
		for _, artifact := range service.Artifacts {
			if _, statErr := os.Lstat(artifact.Path); !errors.Is(statErr, os.ErrNotExist) {
				return result, fmt.Errorf("approved service artifact remains: %s", artifact.Path)
			}
		}
	}
	for _, message := range saved.Preserved {
		fmt.Fprintln(diagnostics, "Preserved:", message)
	}
	if err = uninstall.AdvanceOwnerEpoch(saved.Installation.DataHome, saved.EpochBefore, saved.EpochBefore+1); err != nil {
		return result, err
	}
	if err = store.Remove(); err != nil {
		return result, err
	}
	fmt.Fprintln(diagnostics, "Fully removed this Subyard installation and its local yards.")
	return result, nil
}

func (service *teardownService) bindFullPlanContext(execution *teardownExecution, values map[string]string) error {
	if service.Recovery == "" {
		return nil
	}
	if execution.RecoveryBinding == nil {
		return errors.New("full uninstall original plan binding is unavailable")
	}
	body, err := (uninstall.RecoveryStore{Directory: service.Recovery, UID: uint32(os.Getuid())}).ReadBody(*execution.RecoveryBinding)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(body)
	values["SUBYARD_TEARDOWN_PLAN"], values["SUBYARD_TEARDOWN_PLAN_SHA256"] = execution.RecoveryBinding.Path, hex.EncodeToString(digest[:])
	return nil
}

// removeFilesAfterYards runs the full uninstall steps after its yards are
// gone, through the privileged removal of the approved files. As after an
// ordinary removal, a failed host egress apply leaves drift that status
// reports and reconcile repairs, and the uninstall continues.
func removeFilesAfterYards(ctx context.Context, diagnostics io.Writer, saved *uninstall.RecoveryPlan, leaf func(string) error, checkpoint func() error) error {
	// Every yard is gone and the network lock released: the host egress
	// table follows the host policy, which other installations' yards
	// may still bind. Resumed after a reboot, it applies it again.
	if len(saved.Yards) > 0 || len(saved.Services) > 0 || len(saved.Shared) > 0 {
		_ = warnOnEgressFailure(diagnostics, func(context.Context) error { return leaf("converge-egress") })(ctx)
	}
	for index, edit := range saved.Startup {
		preparedEdit, editErr := edit.PrepareApply()
		if editErr != nil {
			return editErr
		}
		saved.Startup[index] = preparedEdit
		if err := checkpoint(); err != nil {
			return err
		}
		updated, editErr := preparedEdit.CommitApply()
		if editErr != nil {
			return editErr
		}
		saved.Startup[index].Before = updated
		saved.Startup[index].Blocks = nil
		saved.Startup[index].Pending = nil
		if err := checkpoint(); err != nil {
			return err
		}
	}
	for _, launcher := range saved.Launchers {
		if err := launcher.Remove(); err != nil {
			return err
		}
	}
	// Privileged exact-tree refinement/removal is bound to this durable plan.
	return leaf("remove-files")
}
