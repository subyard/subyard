package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type teardownExecution struct {
	uninstall.RecoveryPlan
	full, keepData, resetConfig, completedReset bool
	// bound is whether the saved network policy bound a reset yard before
	// its teardown, which then keeps the shared bridge.
	bound                                      bool
	configSnapshot                             *teardownConfigSnapshot
	changed, physicalChanged, revokeAgent      bool
	liveSnapshot                               *teardownSnapshot
	activeYard                                 *uninstall.RecoveryYard
	RecoveryBinding                            *uninstall.Tree
	Assessed, resumed                          bool
	assumeYes                                  bool
	ManagedRoots, PreservedRoots, MutableRoots []string
}

type fullTeardown = teardownExecution

func (execution *teardownExecution) snapshot() *teardownSnapshot {
	if execution.activeYard == nil {
		return nil
	}
	return execution.activeYard.Snapshot
}
func (execution *teardownExecution) networkRemoval() *yardnetwork.RemovalPlan {
	if execution.activeYard == nil {
		return nil
	}
	return execution.activeYard.Network
}
func (service *teardownService) selectYard(execution *teardownExecution, loaded config.Loaded) {
	for index := range execution.Yards {
		if execution.Yards[index].Context.YardName == loaded.Context.YardName && execution.Yards[index].Context.IncusProject == loaded.Context.IncusProject && execution.Yards[index].Context.YardInstanceName == loaded.Context.YardInstanceName {
			execution.activeYard = &execution.Yards[index]
			return
		}
	}
	execution.Yards = append(execution.Yards, uninstall.RecoveryYard{Context: loaded.Context, Environment: service.CommandContext(loaded)})
	execution.activeYard = &execution.Yards[len(execution.Yards)-1]
}
func (service *teardownService) teardownLoaded(yard uninstall.RecoveryYard) config.Loaded {
	loaded := config.Loaded{Catalog: service.Catalog, Context: yard.Context, Environment: yard.Environment}
	loaded.Context.Paths.RepositoryRoot = service.RepositoryRoot
	loaded.Context.Paths.ConfigDir = filepath.Join(service.RepositoryRoot, "config")
	return loaded
}

// resetTeardownBaseline retains the same approved physical and artifact scope
// as teardown. Init must check it before its native reset leaf and verify it
// immediately afterwards, before recreating any installation state.
type resetTeardownBaseline struct {
	loaded    config.Loaded
	execution *teardownExecution
}

func (service *teardownService) prepareResetTeardownBaseline(ctx context.Context, loaded config.Loaded) (*resetTeardownBaseline, error) {
	execution := &teardownExecution{}
	if err := service.observeTeardownExecution(ctx, loaded, execution); err != nil {
		return nil, err
	}
	// Read before the reset, as the reset reads it: the yard's ID record the
	// policy keys on need not survive it.
	if network := service.Network([]domain.Context{loaded.Context}); network != nil {
		bound, err := network.BindsYard(ctx, loaded.Context.YardName)
		if err != nil {
			return nil, err
		}
		execution.bound = bound
	}
	return &resetTeardownBaseline{loaded: loaded, execution: execution}, nil
}

func (baseline *resetTeardownBaseline) binding() string {
	return appoperation.StateDigest(struct {
		Snapshot *teardownSnapshot
		Network  *yardnetwork.RemovalPlan
	}{baseline.execution.snapshot(), baseline.execution.networkRemoval()})
}

func (baseline *resetTeardownBaseline) steps() []domain.OperationStep {
	return baseline.execution.steps(baseline.loaded.Context)
}

func (baseline *resetTeardownBaseline) resources() []ports.TeardownResource {
	return append([]ports.TeardownResource{}, baseline.execution.snapshot().Resources...)
}

func (baseline *resetTeardownBaseline) artifacts() []ports.TeardownArtifact {
	return append([]ports.TeardownArtifact{}, baseline.execution.snapshot().Artifacts...)
}

func (baseline *resetTeardownBaseline) approval() ports.ResetApproval {
	return ports.ResetApproval{Resources: baseline.resources(), Artifacts: baseline.artifacts(), Services: baseline.execution.snapshot().Services}
}

func (baseline *resetTeardownBaseline) check(ctx context.Context, service *teardownService) error {
	return service.observeTeardownExecution(ctx, baseline.loaded, baseline.execution)
}

func (baseline *resetTeardownBaseline) verify(ctx context.Context, service *teardownService) error {
	return service.verifyTeardown(ctx, baseline.loaded, baseline.execution)
}

func (execution *teardownExecution) policy(definition command.Definition, yard domain.Context) domain.CommandPolicy {
	consequences := []string{
		"delete yard instance " + yard.YardInstanceName,
		"refuse deletion while a reachable yard has an active SSH session",
		"remove this yard's SSH config and project state",
	}
	if execution.keepData {
		consequences = append(consequences, "keep the project, bridge, storage pool and /srv data")
	} else {
		consequences = append(consequences,
			"delete the yard project and /srv volume",
			"delete the shared bridge, storage pool and disk data only when no other instance or registered local yard uses them",
			"remove the NetworkManager guard only after the bridge disappears",
		)
	}
	if execution.networkRemoval() != nil {
		consequences = append(consequences, execution.networkRemoval().Consequences...)
	}
	if execution.resetConfig {
		consequences = append(consequences, "remove all captured local settings and overrides for this yard after physical cleanup verifies", "keep a local ownership marker that suppresses previous Git and repository yard fallback; preserve shared and host settings")
	}
	return domain.CommandPolicy{
		Name: definition.Name, Effect: domain.CommandEffect(definition.Effect),
		RemotePolicy: domain.RemotePolicy(definition.Remote), Consequences: consequences,
	}
}

func (execution *teardownExecution) actionPlan(
	definition command.Definition,
	yard domain.Context,
) (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil {
		return "", domain.ActionDelta{}, errors.New("teardown execution is required")
	}
	action := domain.ActionID("yard.teardown.purge")
	if execution.keepData {
		action = "yard.teardown.keep-data"
	}
	if !execution.resetConfig && !execution.physicalChanged && execution.snapshot() != nil && execution.snapshot().Agent != nil && execution.snapshot().Agent.State == "locked" && execution.networkRemoval() != nil && execution.networkRemoval().Cleanup {
		action = "yard.network.save"
		if execution.networkRemoval().Stored.Policy.Isolation {
			action = "yard.network.apply"
		}
		return action, domain.ActionDelta{Changed: true, Consequences: execution.networkRemoval().Consequences}, nil
	}
	delta := domain.ActionDelta{Changed: execution.changed}
	if delta.Changed {
		delta.Consequences = execution.policy(definition, yard).Consequences
	}
	return action, delta, nil
}

// The read-only AppArmor indicator is shared by all container yards on this host.
func unusedDockerMask(dataHome string, instances []ports.InstanceInfo, removingProject func(string) bool) (*ports.TeardownArtifact, error) {
	path := filepath.Join(dataHome, "docker-apparmor-disabled")
	for _, instance := range instances {
		if removingProject(instance.Project) {
			continue
		}
		for _, device := range instance.Devices {
			if device["source"] == path {
				return nil, nil
			}
		}
	}
	root, err := uninstall.CaptureRoot(path)
	if err != nil || len(root.Entries) == 0 {
		return nil, err
	}
	entry := root.Entries[0]
	if entry.Mode&syscall.S_IFMT != syscall.S_IFREG || entry.Size != 0 {
		return nil, nil
	}
	artifact, err := uninstall.CaptureArtifact(path)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(artifact.Entries, root.Entries) {
		return nil, domain.ErrPlanStale
	}
	return &artifact, nil
}

func (service *teardownService) observeTeardownExecution(ctx context.Context, loaded config.Loaded, execution *teardownExecution) error {
	return service.observeTeardownYard(ctx, loaded, execution, true)
}
func (service *teardownService) observeTeardownYard(ctx context.Context, loaded config.Loaded, execution *teardownExecution, checkNetwork bool) error {
	if execution == nil {
		return errors.New("teardown execution is required")
	}
	if err := service.CheckTarget(ctx, loaded, !execution.full); err != nil {
		return err
	}
	service.selectYard(execution, loaded)
	if err := service.bindTeardownOwner(ctx, loaded, execution); err != nil {
		return err
	}
	incusState, err := service.Incus.ReconcileState(
		ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName,
		loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"],
		loaded.Context.IncusBridge,
	)
	if err != nil {
		return fmt.Errorf("inspect teardown target: %w", err)
	}
	if execution.full && !incusState.ProjectFound && !incusState.InstanceFound {
		incusState.HostPoolFound = false
		incusState.HostNetworkFound = false
	}
	execution.changed = incusState.InstanceFound
	if !execution.keepData {
		execution.changed = execution.changed || incusState.ProjectFound || incusState.ProfileFound ||
			incusState.VolumeFound || incusState.HostNetworkFound || incusState.HostPoolFound
	}
	artifacts := domain.NameArtifacts(loaded.Context.Paths.OperatorHome, loaded.Context.Paths.DataHome, loaded.Context.YardName)
	paths := append([]string{loaded.Context.Paths.StateDir, artifacts.SSHSnippet}, artifacts.SpaceCache...)
	definitions, err := profile.Load(service.RepositoryRoot)
	if err != nil {
		return err
	}
	for _, definition := range definitions {
		if definition.LifecycleOnly {
			continue // These paths belong to full installation cleanup, after yard verification.
		}
		for _, managed := range definition.ManagedPaths {
			root := loaded.Context.Paths.DataHome
			if managed.Root == "operator" {
				root = loaded.Context.Paths.OperatorHome
			}
			paths = append(paths, filepath.Join(root, strings.ReplaceAll(managed.Path, "{yard}", loaded.Context.YardName)))
		}
	}
	var registered []domain.Context
	if execution.full && (execution.Assessed || execution.resumed) {
		registered = execution.contexts()
	}
	snapshot, err := service.captureTeardownSnapshot(ctx, loaded, incusState, paths, registered)
	if err != nil {
		return err
	}
	if !execution.full {
		owners := []string{"relay"}
		others, err := service.Incus.ListInstances(ctx)
		if err != nil {
			return err
		}
		if !execution.keepData {
			mask, err := unusedDockerMask(loaded.Context.Paths.DataHome, others, func(project string) bool {
				return project == loaded.Context.IncusProject
			})
			if err != nil {
				return err
			}
			if mask != nil {
				snapshot.Artifacts = append(snapshot.Artifacts, *mask)
				execution.changed = true
			}
		}
		managedNeighbor := ports.HasOtherRegisteredLocalYard(loaded.Context.YardName, snapshot.Registered)
		for _, instance := range others {
			managedNeighbor = managedNeighbor || instance.Project != loaded.Context.IncusProject && instance.Config["user.subyard.managed"] == "true"
		}
		if !managedNeighbor {
			owners = append(owners, "power")
		}
		installation := uninstall.Installation{DataHome: loaded.Context.Paths.DataHome, ConfigHome: loaded.Context.Paths.ConfigHome, RuntimeRoot: cmp.Or(loaded.Environment["YARD_RUNTIME_ROOT"], filepath.Join(loaded.Context.Paths.DataHome, "runtime")), OperatorUID: uint32(os.Getuid())}
		snapshot.Services, err = service.captureCoreServices(loaded, uninstall.RecoveryPlan{Installation: installation, Yards: []uninstall.RecoveryYard{{Context: loaded.Context, Snapshot: snapshot}}}, owners, loaded.Context.SSHPort, uninstall.ProducerEvidence{})
		if err != nil {
			return err
		}
		for _, service := range snapshot.Services {
			snapshot.Artifacts = append(snapshot.Artifacts, service.Artifacts...)
		}
	}
	if execution.full && !incusState.ProjectFound && !incusState.InstanceFound {
		filtered := snapshot.Resources[:0]
		for _, resource := range snapshot.Resources {
			if resource.Kind != "pool" && resource.Kind != "network" {
				filtered = append(filtered, resource)
			}
		}
		snapshot.Resources = filtered
	}
	if execution.snapshot() != nil {
		if err := checkTeardownSnapshot(execution.resumeSnapshot(snapshot), snapshot); err != nil {
			if execution.staleUntilReboot(snapshot) {
				return fmt.Errorf("%w; yard %s was only started or stopped since the plan was saved; reboot this host, then run the same command again", err, loaded.Context.YardName)
			}
			return err
		}
	} else {
		execution.activeYard.Snapshot = snapshot
	}
	execution.liveSnapshot = snapshot

	for _, path := range paths {
		_, statErr := os.Lstat(path)
		switch {
		case statErr == nil:
			execution.changed = true
		case errors.Is(statErr, os.ErrNotExist):
		default:
			return fmt.Errorf("inspect teardown artifact %s: %w", path, statErr)
		}
	}
	execution.physicalChanged = execution.changed
	if execution.resetConfig {
		observed, err := captureTeardownConfig(loaded.Context)
		if err != nil {
			return err
		}
		if observed.Reset && loaded.Context.YardName != "default" {
			_, registrationErr := config.FindYardRegistrationFile(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
			if errors.Is(registrationErr, config.ErrUnknownYard) && (incusState.InstanceFound || incusState.ProjectFound || incusState.VolumeFound || incusState.ProfileFound) {
				return errors.New("completed configuration reset has no registered physical target; refusing derived resource deletion")
			}
			if registrationErr != nil && !errors.Is(registrationErr, config.ErrUnknownYard) {
				return registrationErr
			}
			execution.completedReset = errors.Is(registrationErr, config.ErrUnknownYard)
			if execution.completedReset {
				for _, artifact := range snapshot.Artifacts {
					if artifact.Binding != "" {
						return errors.New("unregistered reset yard acquired runtime artifacts; register the target before teardown")
					}
				}
				if snapshot.Agent.State != "locked" {
					return errors.New("unregistered reset yard acquired an SSH signing grant")
				}
				execution.physicalChanged = false
				execution.changed = false
			}
		}
		if execution.configSnapshot != nil {
			if err := checkTeardownConfig(execution.configSnapshot, observed); err != nil {
				return err
			}
		} else {
			execution.configSnapshot = observed
		}
		execution.changed = execution.changed || !observed.Reset
		for _, artifact := range observed.Artifacts {
			execution.changed = execution.changed || artifact.Binding != ""
		}
	}
	if execution.revokeAgent && snapshot.Agent.State != "locked" {
		execution.changed = true
	}
	network := service.Network([]domain.Context{loaded.Context})
	if network == nil {
		return errors.New("Incus network policy adapter is required for teardown")
	}
	removal, err := network.PrepareRemoval(ctx, yardnetwork.ContextYard(loaded.Context))
	if err != nil {
		return err
	}
	if checkNetwork && execution.networkRemoval() != nil && (execution.networkRemoval().Stored.Content != removal.Stored.Content || execution.networkRemoval().Stored.ETag != removal.Stored.ETag) {
		return domain.ErrPlanStale
	}
	if execution.activeYard.Network == nil {
		execution.activeYard.Network = &removal
	}
	if execution.completedReset && removal.Cleanup {
		return errors.New("unregistered reset yard acquired network policy; register the target before teardown")
	}
	execution.changed = execution.changed || removal.Cleanup
	return nil
}

func (service *teardownService) prepareTeardownPrivileges(ctx context.Context, execution *teardownExecution, diagnostics io.Writer) error {
	needsRoot := execution.physicalChanged
	if execution.full {
		needsRoot = len(execution.Services) > 0 || len(execution.Shared) > 0 || len(execution.Yards) > 0
		for _, tree := range execution.Trees {
			needsRoot = needsRoot || tree.Opaque
			for _, entry := range tree.Entries {
				needsRoot = needsRoot || entry.UID != execution.Installation.OperatorUID
			}
		}
	}
	if needsRoot && service.NativeAdapters {
		if err := service.PrepareSudo(ctx, diagnostics); err != nil {
			return err
		}
	}
	return nil
}

// teardownNetworkContexts are the yards whose network policy a teardown
// changes. Full removal runs from its retained runtime copy, so their
// contracts load from there.
func (service *teardownService) teardownNetworkContexts(execution *teardownExecution) []domain.Context {
	if !execution.full {
		return execution.snapshot().Registered
	}
	contexts := make([]domain.Context, 0, len(execution.Yards))
	for _, yard := range execution.Yards {
		contexts = append(contexts, service.teardownLoaded(yard).Context)
	}
	sort.Slice(contexts, func(i, j int) bool { return contexts[i].YardName < contexts[j].YardName })
	return contexts
}

func (execution *teardownExecution) contexts() []domain.Context {
	contexts := make([]domain.Context, 0, len(execution.Yards))
	for _, yard := range execution.Yards {
		contexts = append(contexts, yard.Context)
	}
	sort.Slice(contexts, func(i, j int) bool { return contexts[i].YardName < contexts[j].YardName })
	return contexts
}

func (service *teardownService) executeTeardown(ctx context.Context, orchestrator *application.Orchestrator, loaded config.Loaded, plan domain.OperationPlan, execution *teardownExecution, diagnostics io.Writer) (domain.AdapterResult, error) {
	if execution == nil {
		return domain.AdapterResult{}, errors.New("teardown execution is required")
	}
	if execution.full {
		return service.executeFullTeardown(ctx, orchestrator, loaded, plan, execution, diagnostics)
	}
	if err := service.observeTeardownExecution(ctx, loaded, execution); err != nil {
		return domain.AdapterResult{}, err
	}
	if err := service.prepareTeardownPrivileges(ctx, execution, diagnostics); err != nil {
		return domain.AdapterResult{}, err
	}
	result, err := service.executeTeardownYards(ctx, orchestrator, loaded, plan, execution, diagnostics, nil, nil, nil)
	if err == nil && result.Status == "ok" && execution.resetConfig {
		err = service.resetTeardownConfiguration(ctx, loaded, execution)
	}
	if err == nil && result.Status == "ok" && !execution.keepData {
		err = retireLegacyRecord(loaded.Context)
	}
	return result, err
}

// One driver owns all operation-wide preparation. The physical leaf never
// re-enters public execution or acquires a second network/owner lock.
func (service *teardownService) executeTeardownYards(ctx context.Context, orchestrator *application.Orchestrator, current config.Loaded, plan domain.OperationPlan, execution *teardownExecution, diagnostics io.Writer, before, after func() error, leaf func(string, map[string]string) error) (domain.AdapterResult, error) {
	result := domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Status: "ok"}
	if execution.full && (len(execution.Yards) > 0 || len(execution.Shared) > 0) && service.NativeAdapters {
		values := service.CommandContext(current)
		values["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
		if err := leaf("prepare-lock", values); err != nil {
			return result, err
		}
	}
	apply := func() error {
		for _, yard := range execution.Yards {
			if execution.revokeAgent {
				if yard.Snapshot.Agent == nil {
					return domain.ErrPlanStale
				}
				if err := yard.Snapshot.Agent.Revoke(ctx); err != nil {
					return err
				}
			}
			if execution.full {
				loaded := service.teardownLoaded(yard)
				if err := service.observeTeardownYard(ctx, loaded, execution, false); err != nil {
					return err
				}
				values := service.CommandContext(loaded)
				applyTeardownOwner(values, execution)
				values["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
				payload, _ := json.Marshal(execution.liveSnapshot.Resources)
				values["SUBYARD_TEARDOWN_INVENTORY"] = string(payload)
				payload, _ = json.Marshal(ports.ArtifactBindings(yard.Snapshot.Artifacts))
				values["SUBYARD_TEARDOWN_ARTIFACTS"] = string(payload)
				if err := leaf("check-sessions", values); err != nil {
					return err
				}
			}
		}
		if before != nil {
			if err := before(); err != nil {
				return err
			}
		}
		for _, yard := range execution.Yards {
			loaded := service.teardownLoaded(yard)
			if err := service.observeTeardownYard(ctx, loaded, execution, false); err != nil {
				return err
			}
			applied, err := service.applyTeardownYard(ctx, orchestrator, loaded, plan, execution, diagnostics)
			if !execution.keepData && !errors.Is(err, domain.ErrPlanStale) {
				err = service.checkProjectRemoved(ctx, loaded.Context.IncusProject, err)
			}
			if err != nil {
				return err
			}
			result = applied
		}
		return nil
	}
	var err error
	if len(execution.Yards) == 0 && len(execution.Shared) == 0 {
		err = apply()
		if err == nil && after != nil {
			err = after()
		}
	} else {
		network := service.Network(service.teardownNetworkContexts(execution))
		if network == nil {
			return result, errors.New("prepared network cleanup is required for teardown")
		}
		removals := make([]yardnetwork.RemovalPlan, 0, len(execution.Yards))
		for _, yard := range execution.Yards {
			if yard.Network == nil {
				return result, errors.New("approved network removal is missing")
			}
			removals = append(removals, *yard.Network)
		}
		if service.NativeAdapters && network.ApplyEgressAsRoot == nil {
			network.ApplyEgressAsRoot = warnOnEgressFailure(diagnostics, service.ApplyEgress)
		}
		err = network.WithRemovals(ctx, removals, apply, after)
	}
	if err == nil {
		for _, yard := range execution.Yards {
			loaded := service.teardownLoaded(yard)
			service.selectYard(execution, loaded)
			if err = service.verifyTeardown(ctx, loaded, execution); err != nil {
				break
			}
		}
	}
	return result, err
}

func (service *teardownService) applyTeardownYard(
	ctx context.Context,
	orchestrator *application.Orchestrator,
	loaded config.Loaded,
	plan domain.OperationPlan,
	execution *teardownExecution,
	diagnostics io.Writer,
) (domain.AdapterResult, error) {
	if execution == nil {
		return domain.AdapterResult{}, errors.New("teardown execution is required")
	}
	if err := service.bindTeardownOwner(ctx, loaded, execution); err != nil {
		return domain.AdapterResult{}, err
	}
	contextValues := service.CommandContext(loaded)
	applyTeardownOwner(contextValues, execution)
	contextValues["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
	inventory, err := json.Marshal(execution.liveSnapshot.Resources)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if len(inventory) > 64<<10 {
		return domain.AdapterResult{}, errors.New("teardown inventory exceeds physical guard limit")
	}
	contextValues["SUBYARD_TEARDOWN_INVENTORY"] = string(inventory)
	artifacts, err := json.Marshal(ports.ArtifactBindings(execution.snapshot().Artifacts))
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if len(artifacts) > 64<<10 {
		return domain.AdapterResult{}, errors.New("teardown artifacts exceed physical guard limit")
	}
	contextValues["SUBYARD_TEARDOWN_ARTIFACTS"] = string(artifacts)
	if !execution.full {
		services, err := json.Marshal(execution.snapshot().Services)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if len(services) > 64<<10 {
			return domain.AdapterResult{}, errors.New("teardown producers exceed physical guard limit")
		}
		contextValues["SUBYARD_TEARDOWN_SERVICES"] = string(services)
	}
	if execution.full {
		if err := service.bindFullPlanContext(execution, contextValues); err != nil {
			return domain.AdapterResult{}, err
		}
	}
	if execution.physicalChanged && service.SudoPreauthorized() {
		contextValues["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	}
	if execution.keepData {
		contextValues["SUBYARD_TEARDOWN_KEEP_DATA"] = "1"
	} else {
		contextValues["SUBYARD_TEARDOWN_KEEP_DATA"] = "0"
	}
	contextValues["SUBYARD_TEARDOWN_RESET_CONFIG"] = "0"
	if execution.resetConfig {
		contextValues["SUBYARD_TEARDOWN_RESET_CONFIG"] = "1"
	}
	yards := execution.snapshot().Registered
	contextValues["SUBYARD_TEARDOWN_KEEP_SHARED"] = "0"
	if !execution.full && ports.HasOtherRegisteredLocalYard(loaded.Context.YardName, yards) {
		contextValues["SUBYARD_TEARDOWN_KEEP_SHARED"] = "1"
	}
	contextValues["SUBYARD_TEARDOWN_FULL"] = "0"
	if execution.full {
		contextValues["SUBYARD_TEARDOWN_KEEP_SHARED"] = "1"
		contextValues["SUBYARD_TEARDOWN_FULL"] = "1"
	}
	request := domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID,
		Adapter: "teardown", Action: "apply", Arguments: []string{"--yes"}, Context: contextValues,
	}
	var result domain.AdapterResult
	var stderr string
	if !execution.physicalChanged {
		return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Status: "ok"}, service.RetirePending(loaded)
	}
	result, stderr, err = orchestrator.RunAdapter(ctx, plan, request, nil)
	if err == nil && result.Status != "ok" {
		err = errors.New("physical teardown did not succeed")
	}
	service.Diagnostics(diagnostics, stderr)
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) && exit.ExitCode() == ports.TeardownPlanStaleExitCode {
		err = fmt.Errorf("%w: teardown artifact changed before deletion", domain.ErrPlanStale)
	}
	if err == nil {
		err = service.RetirePending(loaded)
	}
	return result, err
}

// warnOnEgressFailure applies the host egress rules after a removal. The
// yards are already removed: a failed apply leaves rules that status reports
// as drift and reconcile repairs, so it warns instead of failing the teardown.
func warnOnEgressFailure(diagnostics io.Writer, apply func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := apply(ctx); err != nil {
			fmt.Fprintf(diagnostics, "Warning: %v; yard network status reports the host egress rules as drift until yard network reconcile applies them\n", err)
		}
		return nil
	}
}
