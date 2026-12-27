package teardown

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

// Execution is one teardown: what its command asked for, what its plan captured
// and what is left to do.
type Execution struct {
	uninstall.RecoveryPlan
	// Full removes the installation with all its local yards.
	Full, KeepData, ResetConfig bool
	AssumeYes                   bool
	RevokeAgent                 bool
	// Changed says that anything is left to remove and PhysicalChanged that the
	// physical adapter has to do it. CompletedReset is a yard whose reset
	// already ended.
	Changed, PhysicalChanged, CompletedReset bool
	// Assessed keeps a plan from being captured again; Resumed is a plan that a
	// full uninstall saved, with RecoveryBinding as its file.
	Assessed, Resumed bool
	RecoveryBinding   *uninstall.Tree
	// Bound is whether the saved network policy bound a reset yard before
	// its teardown, which then keeps the shared bridge.
	Bound                                      bool
	ManagedRoots, PreservedRoots, MutableRoots []string

	settings     *settingsSnapshot
	liveSnapshot *uninstall.TeardownSnapshot
	activeYard   *uninstall.RecoveryYard
}

func (execution *Execution) Snapshot() *uninstall.TeardownSnapshot {
	if execution.activeYard == nil {
		return nil
	}
	return execution.activeYard.Snapshot
}
func (execution *Execution) NetworkRemoval() *yardnetwork.RemovalPlan {
	if execution.activeYard == nil {
		return nil
	}
	return execution.activeYard.Network
}
func (service *Service) SelectYard(execution *Execution, loaded config.Loaded) {
	for index := range execution.Yards {
		if execution.Yards[index].Context.YardName == loaded.Context.YardName && execution.Yards[index].Context.IncusProject == loaded.Context.IncusProject && execution.Yards[index].Context.YardInstanceName == loaded.Context.YardInstanceName {
			execution.activeYard = &execution.Yards[index]
			return
		}
	}
	execution.Yards = append(execution.Yards, uninstall.RecoveryYard{Context: loaded.Context, Environment: service.CommandContext(loaded)})
	execution.activeYard = &execution.Yards[len(execution.Yards)-1]
}
func (service *Service) loaded(yard uninstall.RecoveryYard) config.Loaded {
	loaded := config.Loaded{Catalog: service.Catalog, Context: yard.Context, Environment: yard.Environment}
	loaded.Context.Paths.RepositoryRoot = service.RepositoryRoot
	loaded.Context.Paths.ConfigDir = filepath.Join(service.RepositoryRoot, "config")
	return loaded
}

// ResetBaseline retains the same approved physical and artifact scope
// as teardown. Init must check it before its native reset leaf and verify it
// immediately afterwards, before recreating any installation state.
type ResetBaseline struct {
	Loaded    config.Loaded
	Execution *Execution
}

func (service *Service) PrepareReset(ctx context.Context, loaded config.Loaded) (*ResetBaseline, error) {
	execution := &Execution{}
	if err := service.Observe(ctx, loaded, execution); err != nil {
		return nil, err
	}
	return &ResetBaseline{Loaded: loaded, Execution: execution}, nil
}

func (baseline *ResetBaseline) Binding() string {
	return appoperation.StateDigest(struct {
		Snapshot *uninstall.TeardownSnapshot
		Network  *yardnetwork.RemovalPlan
	}{baseline.Execution.Snapshot(), baseline.Execution.NetworkRemoval()})
}

func (baseline *ResetBaseline) Steps() []domain.OperationStep {
	return baseline.Execution.Steps(baseline.Loaded.Context)
}

func (baseline *ResetBaseline) Resources() []ports.TeardownResource {
	return append([]ports.TeardownResource{}, baseline.Execution.Snapshot().Resources...)
}

func (baseline *ResetBaseline) Artifacts() []ports.TeardownArtifact {
	return append([]ports.TeardownArtifact{}, baseline.Execution.Snapshot().Artifacts...)
}

func (baseline *ResetBaseline) Approval() ports.ResetApproval {
	return ports.ResetApproval{Resources: baseline.Resources(), Artifacts: baseline.Artifacts(), Services: baseline.Execution.Snapshot().Services}
}

// Check reads the network policy anew: a reset keeps the yard's part of it, so a change
// since the approval, such as yard network reconcile between two attempts, is no refusal.
func (baseline *ResetBaseline) Check(ctx context.Context, service *Service) (err error) {
	loaded := baseline.Loaded
	// Read before the reset, as the reset reads it: the yard's ID record the
	// policy keys on need not survive it.
	if network := service.Network([]domain.Context{loaded.Context}); network != nil {
		if baseline.Execution.Bound, err = network.BindsYard(ctx, loaded.Context.YardName); err != nil {
			return err
		}
	}
	return service.observeYard(ctx, loaded, baseline.Execution, false)
}

func (baseline *ResetBaseline) Verify(ctx context.Context, service *Service) error {
	return service.verify(ctx, baseline.Loaded, baseline.Execution)
}

func (execution *Execution) Policy(definition command.Definition, yard domain.Context) domain.CommandPolicy {
	consequences := []string{
		"delete yard instance " + yard.YardInstanceName,
		"refuse deletion while a reachable yard has an active SSH session",
		"remove this yard's SSH config and project state",
	}
	if execution.KeepData {
		consequences = append(consequences, "keep the project, bridge, storage pool and /srv data")
	} else {
		consequences = append(consequences,
			"delete the yard project and /srv volume",
			"delete the shared bridge, storage pool and disk data only when no other instance or registered local yard uses them",
			"remove the NetworkManager guard only after the bridge disappears",
		)
	}
	if execution.NetworkRemoval() != nil {
		consequences = append(consequences, execution.NetworkRemoval().Consequences...)
	}
	if execution.ResetConfig {
		consequences = append(consequences, "remove all captured local settings and overrides for this yard after physical cleanup verifies", "keep a local ownership marker that suppresses previous Git and repository yard fallback; preserve shared and host settings")
	}
	return domain.CommandPolicy{
		Name: definition.Name, Effect: domain.CommandEffect(definition.Effect),
		RemotePolicy: domain.RemotePolicy(definition.Remote), Consequences: consequences,
	}
}

func (execution *Execution) ActionPlan(
	definition command.Definition,
	yard domain.Context,
) (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil {
		return "", domain.ActionDelta{}, errors.New("teardown execution is required")
	}
	action := domain.ActionID("yard.teardown.purge")
	if execution.KeepData {
		action = "yard.teardown.keep-data"
	}
	if !execution.ResetConfig && !execution.PhysicalChanged && execution.Snapshot() != nil && execution.Snapshot().Agent != nil && execution.Snapshot().Agent.State == "locked" && execution.NetworkRemoval() != nil && execution.NetworkRemoval().Cleanup {
		action = "yard.network.save"
		if execution.NetworkRemoval().Stored.Policy.Isolation {
			action = "yard.network.apply"
		}
		return action, domain.ActionDelta{Changed: true, Consequences: execution.NetworkRemoval().Consequences}, nil
	}
	delta := domain.ActionDelta{Changed: execution.Changed}
	if delta.Changed {
		delta.Consequences = execution.Policy(definition, yard).Consequences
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

func (service *Service) Observe(ctx context.Context, loaded config.Loaded, execution *Execution) error {
	return service.observeYard(ctx, loaded, execution, true)
}
func (service *Service) observeYard(ctx context.Context, loaded config.Loaded, execution *Execution, checkNetwork bool) error {
	if execution == nil {
		return errors.New("teardown execution is required")
	}
	if err := service.CheckTarget(ctx, loaded, !execution.Full); err != nil {
		return err
	}
	service.SelectYard(execution, loaded)
	if err := service.bindOwner(ctx, loaded, execution); err != nil {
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
	if execution.Full && !incusState.ProjectFound && !incusState.InstanceFound {
		incusState.HostPoolFound = false
		incusState.HostNetworkFound = false
	}
	execution.Changed = incusState.InstanceFound
	if !execution.KeepData {
		execution.Changed = execution.Changed || incusState.ProjectFound || incusState.ProfileFound ||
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
	if execution.Full && (execution.Assessed || execution.Resumed) {
		registered = execution.contexts()
	}
	snapshot, err := service.captureSnapshot(ctx, loaded, incusState, paths, registered)
	if err != nil {
		return err
	}
	if !execution.Full {
		owners := []string{"relay"}
		others, err := service.Incus.ListInstances(ctx)
		if err != nil {
			return err
		}
		if !execution.KeepData {
			mask, err := unusedDockerMask(loaded.Context.Paths.DataHome, others, func(project string) bool {
				return project == loaded.Context.IncusProject
			})
			if err != nil {
				return err
			}
			if mask != nil {
				snapshot.Artifacts = append(snapshot.Artifacts, *mask)
				execution.Changed = true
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
		snapshot.Services, err = service.captureServices(loaded, uninstall.RecoveryPlan{Installation: installation, Yards: []uninstall.RecoveryYard{{Context: loaded.Context, Snapshot: snapshot}}}, owners, loaded.Context.SSHPort, uninstall.ProducerEvidence{})
		if err != nil {
			return err
		}
		for _, service := range snapshot.Services {
			snapshot.Artifacts = append(snapshot.Artifacts, service.Artifacts...)
		}
	}
	if execution.Full && !incusState.ProjectFound && !incusState.InstanceFound {
		filtered := snapshot.Resources[:0]
		for _, resource := range snapshot.Resources {
			if resource.Kind != "pool" && resource.Kind != "network" {
				filtered = append(filtered, resource)
			}
		}
		snapshot.Resources = filtered
	}
	if execution.Snapshot() != nil {
		if err := checkSnapshot(execution.resumeSnapshot(snapshot), snapshot); err != nil {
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
			execution.Changed = true
		case errors.Is(statErr, os.ErrNotExist):
		default:
			return fmt.Errorf("inspect teardown artifact %s: %w", path, statErr)
		}
	}
	execution.PhysicalChanged = execution.Changed
	if execution.ResetConfig {
		observed, err := captureSettings(loaded.Context)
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
			execution.CompletedReset = errors.Is(registrationErr, config.ErrUnknownYard)
			if execution.CompletedReset {
				for _, artifact := range snapshot.Artifacts {
					if artifact.Binding != "" {
						return errors.New("unregistered reset yard acquired runtime artifacts; register the target before teardown")
					}
				}
				if snapshot.Agent.State != "locked" {
					return errors.New("unregistered reset yard acquired an SSH signing grant")
				}
				execution.PhysicalChanged = false
				execution.Changed = false
			}
		}
		if execution.settings != nil {
			if err := checkSettings(execution.settings, observed); err != nil {
				return err
			}
		} else {
			execution.settings = observed
		}
		execution.Changed = execution.Changed || !observed.Reset
		for _, artifact := range observed.Artifacts {
			execution.Changed = execution.Changed || artifact.Binding != ""
		}
	}
	if execution.RevokeAgent && snapshot.Agent.State != "locked" {
		execution.Changed = true
	}
	network := service.Network([]domain.Context{loaded.Context})
	if network == nil {
		return errors.New("Incus network policy adapter is required for teardown")
	}
	removal, err := network.PrepareRemoval(ctx, yardnetwork.ContextYard(loaded.Context))
	if err != nil {
		return err
	}
	if checkNetwork && execution.NetworkRemoval() != nil && (execution.NetworkRemoval().Stored.Content != removal.Stored.Content || execution.NetworkRemoval().Stored.ETag != removal.Stored.ETag) {
		return domain.ErrPlanStale
	}
	if execution.activeYard.Network == nil {
		execution.activeYard.Network = &removal
	}
	if execution.CompletedReset && removal.Cleanup {
		return errors.New("unregistered reset yard acquired network policy; register the target before teardown")
	}
	execution.Changed = execution.Changed || removal.Cleanup
	return nil
}

func (service *Service) preparePrivileges(ctx context.Context, execution *Execution, diagnostics io.Writer) error {
	needsRoot := execution.PhysicalChanged
	if execution.Full {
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

// networkContexts are the yards whose network policy a teardown
// changes. Full removal runs from its retained runtime copy, so their
// contracts load from there.
func (service *Service) networkContexts(execution *Execution) []domain.Context {
	if !execution.Full {
		return execution.Snapshot().Registered
	}
	contexts := make([]domain.Context, 0, len(execution.Yards))
	for _, yard := range execution.Yards {
		contexts = append(contexts, service.loaded(yard).Context)
	}
	sort.Slice(contexts, func(i, j int) bool { return contexts[i].YardName < contexts[j].YardName })
	return contexts
}

func (execution *Execution) contexts() []domain.Context {
	contexts := make([]domain.Context, 0, len(execution.Yards))
	for _, yard := range execution.Yards {
		contexts = append(contexts, yard.Context)
	}
	sort.Slice(contexts, func(i, j int) bool { return contexts[i].YardName < contexts[j].YardName })
	return contexts
}

func (service *Service) Execute(ctx context.Context, orchestrator *application.Orchestrator, loaded config.Loaded, plan domain.OperationPlan, execution *Execution, diagnostics io.Writer) (domain.AdapterResult, error) {
	if execution == nil {
		return domain.AdapterResult{}, errors.New("teardown execution is required")
	}
	if execution.Full {
		return service.executeFull(ctx, orchestrator, loaded, plan, execution, diagnostics)
	}
	if err := service.Observe(ctx, loaded, execution); err != nil {
		return domain.AdapterResult{}, err
	}
	if err := service.preparePrivileges(ctx, execution, diagnostics); err != nil {
		return domain.AdapterResult{}, err
	}
	result, err := service.executeYards(ctx, orchestrator, loaded, plan, execution, diagnostics, nil, nil, nil)
	if err == nil && result.Status == "ok" && execution.ResetConfig {
		err = execution.resetSettings(ctx, loaded.Context)
	}
	if err == nil && result.Status == "ok" && !execution.KeepData {
		err = RetireLegacyRecord(loaded.Context)
	}
	return result, err
}

// One driver owns all operation-wide preparation. The physical leaf never
// re-enters public execution or acquires a second network/owner lock.
func (service *Service) executeYards(ctx context.Context, orchestrator *application.Orchestrator, current config.Loaded, plan domain.OperationPlan, execution *Execution, diagnostics io.Writer, before, after func() error, leaf func(string, map[string]string) error) (domain.AdapterResult, error) {
	result := domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Status: "ok"}
	if execution.Full && (len(execution.Yards) > 0 || len(execution.Shared) > 0) && service.NativeAdapters {
		values := service.CommandContext(current)
		values["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
		if err := leaf("prepare-lock", values); err != nil {
			return result, err
		}
	}
	apply := func() error {
		for _, yard := range execution.Yards {
			if execution.RevokeAgent {
				if yard.Snapshot.Agent == nil {
					return domain.ErrPlanStale
				}
				if err := yard.Snapshot.Agent.Revoke(ctx); err != nil {
					return err
				}
			}
			if execution.Full {
				loaded := service.loaded(yard)
				if err := service.observeYard(ctx, loaded, execution, false); err != nil {
					return err
				}
				values := service.CommandContext(loaded)
				applyOwner(values, execution)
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
			loaded := service.loaded(yard)
			if err := service.observeYard(ctx, loaded, execution, false); err != nil {
				return err
			}
			applied, err := service.applyYard(ctx, orchestrator, loaded, plan, execution, diagnostics)
			if !execution.KeepData && !errors.Is(err, domain.ErrPlanStale) {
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
		network := service.Network(service.networkContexts(execution))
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
			loaded := service.loaded(yard)
			service.SelectYard(execution, loaded)
			if err = service.verify(ctx, loaded, execution); err != nil {
				break
			}
		}
	}
	return result, err
}

func (service *Service) applyYard(
	ctx context.Context,
	orchestrator *application.Orchestrator,
	loaded config.Loaded,
	plan domain.OperationPlan,
	execution *Execution,
	diagnostics io.Writer,
) (domain.AdapterResult, error) {
	if execution == nil {
		return domain.AdapterResult{}, errors.New("teardown execution is required")
	}
	if err := service.bindOwner(ctx, loaded, execution); err != nil {
		return domain.AdapterResult{}, err
	}
	contextValues := service.CommandContext(loaded)
	applyOwner(contextValues, execution)
	contextValues["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
	inventory, err := json.Marshal(execution.liveSnapshot.Resources)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if len(inventory) > 64<<10 {
		return domain.AdapterResult{}, errors.New("teardown inventory exceeds physical guard limit")
	}
	contextValues["SUBYARD_TEARDOWN_INVENTORY"] = string(inventory)
	artifacts, err := json.Marshal(ports.ArtifactBindings(execution.Snapshot().Artifacts))
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if len(artifacts) > 64<<10 {
		return domain.AdapterResult{}, errors.New("teardown artifacts exceed physical guard limit")
	}
	contextValues["SUBYARD_TEARDOWN_ARTIFACTS"] = string(artifacts)
	if !execution.Full {
		services, err := json.Marshal(execution.Snapshot().Services)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if len(services) > 64<<10 {
			return domain.AdapterResult{}, errors.New("teardown producers exceed physical guard limit")
		}
		contextValues["SUBYARD_TEARDOWN_SERVICES"] = string(services)
	}
	if execution.Full {
		if err := service.bindPlan(execution, contextValues); err != nil {
			return domain.AdapterResult{}, err
		}
	}
	if execution.PhysicalChanged && service.SudoPreauthorized() {
		contextValues["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	}
	if execution.KeepData {
		contextValues["SUBYARD_TEARDOWN_KEEP_DATA"] = "1"
	} else {
		contextValues["SUBYARD_TEARDOWN_KEEP_DATA"] = "0"
	}
	contextValues["SUBYARD_TEARDOWN_RESET_CONFIG"] = "0"
	if execution.ResetConfig {
		contextValues["SUBYARD_TEARDOWN_RESET_CONFIG"] = "1"
	}
	yards := execution.Snapshot().Registered
	contextValues["SUBYARD_TEARDOWN_KEEP_SHARED"] = "0"
	if !execution.Full && ports.HasOtherRegisteredLocalYard(loaded.Context.YardName, yards) {
		contextValues["SUBYARD_TEARDOWN_KEEP_SHARED"] = "1"
	}
	contextValues["SUBYARD_TEARDOWN_FULL"] = "0"
	if execution.Full {
		contextValues["SUBYARD_TEARDOWN_KEEP_SHARED"] = "1"
		contextValues["SUBYARD_TEARDOWN_FULL"] = "1"
	}
	request := domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID,
		Adapter: "teardown", Action: "apply", Arguments: []string{"--yes"}, Context: contextValues,
	}
	var result domain.AdapterResult
	var stderr string
	if !execution.PhysicalChanged {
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
