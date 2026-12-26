package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
)

type teardownArtifact = ports.TeardownArtifact
type teardownSnapshot = uninstall.TeardownSnapshot

func teardownArtifactBinding(root string) (string, error) {
	artifact, err := uninstall.CaptureArtifact(root)
	return artifact.Binding, err
}

func (cli *CLI) captureTeardownSnapshot(ctx context.Context, loaded config.Loaded, state ports.ReconcileState, paths []string, registered []domain.Context) (*teardownSnapshot, error) {
	incusPort, _ := cli.statusPorts()
	resources, err := incusPort.TeardownInventory(ctx, loaded.Context.IncusProject)
	if err != nil {
		return nil, err
	}
	if resources == nil {
		resources = []ports.TeardownResource{}
	}
	shared, err := incusPort.TeardownSharedInventory(ctx, firstNonempty(loaded.Environment["STORAGE_POOL"], loaded.Environment["SRV_POOL"]), loaded.Context.IncusBridge)
	if err != nil {
		return nil, err
	}
	resources = append(resources, shared...)
	statePayload, _ := json.Marshal(state)
	var capturedState ports.ReconcileState
	_ = json.Unmarshal(statePayload, &capturedState)
	snapshot := &teardownSnapshot{Resources: resources, State: capturedState}
	agent, err := (sshagentruntime.Manager{Config: sshagentruntime.Config{Directory: sshagentruntime.Directory(loaded.Context.Paths.DataHome, loaded.Context.YardName)}}).PrepareLock(ctx)
	if err != nil {
		return nil, err
	}
	snapshot.Agent, snapshot.AgentBinding, snapshot.AgentState = agent, agent.Binding(), agent.State()
	for _, path := range paths {
		artifact, err := uninstall.CaptureArtifact(path)
		if err != nil {
			return nil, err
		}
		snapshot.Artifacts = append(snapshot.Artifacts, artifact)
	}
	if registered != nil {
		snapshot.Registered = append([]domain.Context{}, registered...)
	} else {
		snapshot.Registered, err = cli.powerYardContexts(loaded)
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(snapshot.Registered, func(i, j int) bool { return snapshot.Registered[i].YardName < snapshot.Registered[j].YardName })
	return snapshot, nil
}

func checkTeardownSnapshot(before, after *teardownSnapshot) error {
	if before == nil || after == nil {
		return errors.New("exact teardown snapshot is required")
	}
	if before.Agent != nil {
		if err := before.Agent.Check(after.Agent); err != nil {
			return err
		}
	}
	if appoperation.StateDigest(before.Registered) != appoperation.StateDigest(after.Registered) {
		return fmt.Errorf("%w: registered teardown peers changed", domain.ErrPlanStale)
	}
	approved := make(map[string]string)
	for _, resource := range before.Resources {
		approved[resource.Kind+"/"+resource.Pool+"/"+resource.Name] = resource.Binding
	}
	for _, resource := range after.Resources {
		if approved[resource.Kind+"/"+resource.Pool+"/"+resource.Name] != resource.Binding {
			return fmt.Errorf("%w: teardown resource set or binding changed", domain.ErrPlanStale)
		}
	}
	live := map[string]ports.TeardownArtifact{}
	for _, artifact := range after.Artifacts {
		if !slices.ContainsFunc(before.Artifacts, func(approved ports.TeardownArtifact) bool { return approved.Path == artifact.Path }) {
			return fmt.Errorf("%w: unapproved teardown artifact %s appeared", domain.ErrPlanStale, artifact.Path)
		}
		live[artifact.Path] = artifact
	}
	for _, artifact := range before.Artifacts {
		fresh, reported := live[artifact.Path]
		if !reported {
			// Producers and the Docker mask are reported only while they exist and no
			// other yard needs them. Accept only those that are gone.
			var err error
			if fresh, err = uninstall.CaptureArtifact(artifact.Path); err != nil {
				return fmt.Errorf("inspect approved teardown artifact %s: %w", artifact.Path, err)
			}
			if fresh.Binding != "" {
				return fmt.Errorf("%w: %s remains, but this yard may no longer remove it", domain.ErrPlanStale, artifact.Path)
			}
		}
		if len(artifact.Entries) == 0 && fresh.Binding != "" && fresh.Binding != artifact.Binding {
			return fmt.Errorf("%w: teardown artifact changed", domain.ErrPlanStale)
		}
		if len(artifact.Entries) > 0 {
			if err := (uninstall.Tree{Path: artifact.Path, Entries: artifact.Entries}).Check(); err != nil {
				return err
			}
		}
	}
	old, new := before.State, after.State
	if (!old.ProjectFound && new.ProjectFound) || (!old.HostNetworkFound && new.HostNetworkFound) || (!old.HostPoolFound && new.HostPoolFound) || (!old.VolumeFound && new.VolumeFound) || (!old.InstanceFound && new.InstanceFound) || (!old.ProfileFound && new.ProfileFound) {
		return fmt.Errorf("%w: teardown scope expanded", domain.ErrPlanStale)
	}
	if old.ProjectFound && new.ProjectFound && appoperation.StateDigest(old.ProjectConfig) != appoperation.StateDigest(new.ProjectConfig) {
		return fmt.Errorf("%w: teardown project ownership changed", domain.ErrPlanStale)
	}
	return nil
}

// resumeSnapshot is the approved snapshot a resumed full uninstall compares
// with live. An earlier attempt may have left the yard's project behind after it
// deleted the instance, removed the default profile's eth0 and root devices and
// restored what the network policy had changed. Exactly those changes are
// accepted in the project and its default profile; the saved plan stays as is.
func (execution *teardownExecution) resumeSnapshot(live *teardownSnapshot) *teardownSnapshot {
	approved, removal := execution.snapshot(), execution.networkRemoval()
	if !execution.full || !execution.resumed || removal == nil ||
		slices.ContainsFunc(live.Resources, func(resource ports.TeardownResource) bool { return resource.Kind == "instance" }) {
		return approved
	}
	accepted := *approved
	accepted.Resources = slices.Clone(approved.Resources)
	for index, original := range approved.Resources {
		found := slices.IndexFunc(live.Resources, func(resource ports.TeardownResource) bool {
			return resource.Kind == original.Kind && resource.Pool == original.Pool && resource.Name == original.Name
		})
		if found < 0 || live.Resources[found].Binding == original.Binding {
			continue
		}
		current := live.Resources[found]
		// The plan saves no observation. The approved binding proves the one
		// rebuilt from the saved state and the live description.
		original.Observed = map[string]any{"name": original.Name, "description": current.Observed["description"]}
		devices := maps.Clone(approved.State.ProfileDevices)
		switch {
		case original.Kind == "project":
			original.Observed["config"] = approved.State.ProjectConfig
		case original.Kind == "profile" && original.Name == "default":
			original.Observed["config"], original.Observed["devices"] = approved.State.ProfileConfig, devices
		default:
			continue
		}
		if binding, err := ports.TeardownBinding(original.Kind, original.Observed); err != nil || binding != original.Binding {
			continue
		}
		if original.Kind == "profile" {
			remaining, _ := current.Observed["devices"].(map[string]map[string]string)
			for _, name := range []string{"eth0", "root"} {
				if _, kept := remaining[name]; !kept {
					delete(devices, name)
				}
			}
		}
		if stripped, err := ports.TeardownBinding(original.Kind, original.Observed); err != nil || stripped != current.Binding {
			if restored, err := removal.RetainedBinding(original); err != nil || restored != current.Binding {
				continue
			}
		}
		accepted.Resources[index].Binding = current.Binding
		if original.Kind == "project" {
			accepted.State.ProjectConfig, _ = current.Observed["config"].(map[string]string)
		}
	}
	return &accepted
}

// checkProjectRemoved stops a removal that left the yard's project behind before
// it goes on to the network policy, which would open the project's network
// access and change the project the saved plan names. To a failed removal it
// adds what the project still holds once its instance is gone.
func (cli *CLI) checkProjectRemoved(ctx context.Context, project string, failure error) error {
	incusPort, _ := cli.statusPorts()
	resources, err := incusPort.TeardownInventory(ctx, project)
	if failure != nil && err != nil {
		return failure
	}
	if err != nil {
		return err
	}
	found, holds := false, []string{}
	for _, resource := range resources {
		if failure != nil && resource.Kind == "instance" {
			return failure
		}
		if resource.Kind == "project" {
			found = true
		} else if resource.Kind != "profile" || resource.Name != "default" {
			holds = append(holds, resource.Kind+" "+resource.Name)
		}
	}
	if !found || failure != nil && len(holds) == 0 {
		return failure
	}
	if failure != nil {
		return fmt.Errorf("%w; project %s still holds %s", failure, project, strings.Join(holds, ", "))
	}
	reason := "Incus did not delete it"
	if len(holds) > 0 {
		reason = "it still holds " + strings.Join(holds, ", ")
	}
	return fmt.Errorf("teardown did not remove project %s: %s; inspect it with sudo incus project show %s, then run the same command again", project, reason, project)
}

// staleUntilReboot reports that a stale yard differs from the approved one only
// by what a resume accepts after a host reboot.
func (execution *teardownExecution) staleUntilReboot(live *teardownSnapshot) bool {
	if !execution.full || !execution.RecoveryPlan.ExpiresWithBoot() {
		return false
	}
	restarted, approved := *execution.activeYard, *execution.snapshot()
	approved.Resources = slices.Clone(approved.Resources)
	restarted.Snapshot = &approved
	return restarted.RebindInstances(live.Resources) == nil && checkTeardownSnapshot(&approved, live) == nil
}

func (execution *teardownExecution) binding() string {
	return appoperation.StateDigest(struct {
		Physical      *teardownSnapshot
		Configuration *teardownConfigSnapshot
		Owner         domain.YardOwner
	}{execution.snapshot(), execution.configSnapshot, execution.teardownOwnerBinding()})
}
func (execution *teardownExecution) steps(yard domain.Context) []domain.OperationStep {
	if execution == nil || execution.snapshot() == nil {
		return nil
	}
	var steps []domain.OperationStep
	if execution.revokeAgent && execution.snapshot().AgentState != "" {
		decision := domain.StepApply
		if execution.snapshot().AgentState == "locked" {
			decision = domain.StepSkip
		}
		steps = append(steps, domain.OperationStep{ID: "ssh-signing-grant", Target: "yard/" + yard.YardName + "/ssh-signing-grant", Observed: execution.snapshot().AgentState, Desired: "locked", Decision: decision, Preconditions: []string{"captured worker identity and grant deadline unchanged"}, Verify: "native signing grant is locked", Consequence: "revoke the captured yard SSH signing grant"})
	}

	for index, resource := range execution.snapshot().Resources {
		decision := domain.StepApply
		desired := "absent"
		if resource.Kind == "network" || resource.Kind == "pool" || resource.Kind == "host-profile" {
			decision = domain.StepConditional
			desired = "remove exact unused yard infrastructure; preserve surviving shared consumers"
		}
		if execution.completedReset || execution.keepData && resource.Kind != "instance" {
			decision = domain.StepSkip
			desired = "preserved"
		}
		steps = append(steps, domain.OperationStep{ID: fmt.Sprintf("incus-%d", index), Target: "incus/" + yard.IncusProject + "/" + resource.Kind + "/" + resource.Pool + "/" + resource.Name, Observed: "present", Desired: desired, Decision: decision, Preconditions: []string{"captured resource identity and metadata remain unchanged"}, Verify: desired + " exact Incus resource", Consequence: desired + " " + resource.Kind + " " + resource.Name})
	}
	for index, artifact := range execution.snapshot().Artifacts {
		decision := domain.StepApply
		if artifact.Binding == "" {
			decision = domain.StepSkip
		}
		steps = append(steps, domain.OperationStep{ID: fmt.Sprintf("artifact-%d", index), Target: "yard-artifact/" + artifact.Path, Observed: map[bool]string{true: "present", false: "absent"}[artifact.Binding != ""], Desired: "absent", Decision: decision, Preconditions: []string{"captured artifact metadata remains unchanged"}, Verify: "selected-yard artifact absent", Consequence: "remove the captured selected-yard artifact"})
	}
	if execution.resetConfig && execution.configSnapshot != nil {
		for index, artifact := range execution.configSnapshot.Artifacts {
			decision := domain.StepApply
			if artifact.Binding == "" {
				decision = domain.StepSkip
			}
			steps = append(steps, domain.OperationStep{ID: fmt.Sprintf("local-settings-%d", index), Target: "yard-local-settings/" + artifact.Path, Observed: map[bool]string{true: "present", false: "absent"}[artifact.Binding != ""], Desired: "absent", Decision: decision, Preconditions: []string{"captured local settings metadata and namespace unchanged", "physical teardown verified"}, Verify: "selected local settings absent", Consequence: "remove captured selected-yard local settings and overrides"})
		}
		decision := domain.StepApply
		if execution.configSnapshot.Reset {
			decision = domain.StepSkip
		}
		steps = append(steps, domain.OperationStep{ID: "yard-fallback-ownership", Target: "yard/" + yard.YardName + "/fallback-ownership", Observed: map[bool]string{true: "local", false: "inherited"}[execution.configSnapshot.Reset], Desired: "local", Decision: decision, Preconditions: []string{"captured ownership marker unchanged", "physical teardown verified"}, Verify: "previous nonlocal yard fallback suppressed", Consequence: "preserve shared sources and prevent old yard settings reactivation"})
	}
	return steps
}

// networkSteps is the removal of the yard from the saved network policy, the
// only work left when an earlier teardown failed after the physical removal.
// yard init --reset keeps that policy and so does not list it.
func (execution *teardownExecution) networkSteps(yard domain.Context) []domain.OperationStep {
	removal := execution.networkRemoval()
	if removal == nil || !removal.Cleanup {
		return nil
	}
	// The policy names every affected yard, which can exceed the limit of a step's text.
	consequence := removal.Consequences[0]
	if len(removal.Consequences) > 1 {
		consequence += "; briefly restart other running yards of the network policy"
	}
	return []domain.OperationStep{{ID: "network-policy", Target: "yard/" + yard.YardName + "/network-policy", Observed: "present", Desired: "absent", Decision: domain.StepApply, Preconditions: []string{"saved network policy is unchanged"}, Verify: "yard absent from the saved network policy", Consequence: consequence}}
}

func (cli *CLI) verifyTeardown(ctx context.Context, loaded config.Loaded, execution *teardownExecution) error {
	if execution.completedReset {
		return nil
	}
	if execution.revokeAgent {
		status, err := (sshagentruntime.Manager{Config: sshagentruntime.Config{Directory: sshagentruntime.Directory(loaded.Context.Paths.DataHome, loaded.Context.YardName)}}).Status(ctx)
		if err != nil {
			return err
		}
		if status.State != "locked" {
			return errors.New("SSH signing grant remains after teardown")
		}
	}
	incusPort, _ := cli.statusPorts()
	resources, err := incusPort.TeardownInventory(ctx, loaded.Context.IncusProject)
	if err != nil {
		return err
	}
	shared, err := incusPort.TeardownSharedInventory(ctx, firstNonempty(loaded.Environment["STORAGE_POOL"], loaded.Environment["SRV_POOL"]), loaded.Context.IncusBridge)
	if err != nil {
		return err
	}
	resources = append(resources, shared...)
	remaining := make(map[string]ports.TeardownResource)
	for _, resource := range resources {
		remaining[resource.Kind+"/"+resource.Pool+"/"+resource.Name] = resource
	}
	survivors, err := incusPort.ListInstances(ctx)
	if err != nil {
		return err
	}
	retainShared := execution.full ||
		reconcileruntime.RetainsShared(loaded.Context.YardName, execution.snapshot().Registered, execution.bound, len(survivors), shared)
	for _, original := range execution.snapshot().Resources {
		current, exists := remaining[original.Kind+"/"+original.Pool+"/"+original.Name]
		preserve := execution.keepData && original.Kind != "instance"
		if original.Kind == "host-profile" && exists && current.Binding != original.Binding && !slices.Contains(original.Bindings, current.Binding) {
			return errors.New("shared host profile changed outside approved device removal")
		}
		if (original.Kind == "network" || original.Kind == "pool") && !execution.keepData && exists && !retainShared {
			return errors.New("unused shared teardown infrastructure remains after apply")
		}
		if preserve {
			expected := original.Binding
			if removal := execution.networkRemoval(); removal != nil {
				if expected, err = removal.RetainedBinding(original); err != nil {
					return err
				}
			}
			if !exists || current.Binding != expected {
				return fmt.Errorf("teardown did not preserve an approved retained resource: kind=%s name=%s pool=%s state=%s",
					original.Kind, original.Name, original.Pool, map[bool]string{true: "changed", false: "missing"}[exists])
			}
		} else if exists && original.Kind != "network" && original.Kind != "pool" && original.Kind != "host-profile" {
			return fmt.Errorf("teardown did not remove an approved resource: kind=%s name=%s pool=%s", original.Kind, original.Name, original.Pool)
		}
	}
	for _, artifact := range execution.snapshot().Artifacts {
		binding, err := teardownArtifactBinding(artifact.Path)
		if err != nil {
			return err
		}
		if binding != "" {
			return errors.New("teardown artifact remains after apply")
		}
	}
	state, err := incusPort.ReconcileState(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName, loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], loaded.Context.IncusBridge)
	if err != nil {
		return err
	}
	if state.InstanceFound || (!execution.keepData && state.ProjectFound) {
		return errors.New("teardown physical postcondition did not converge")
	}
	if execution.keepData && ((execution.snapshot().State.HostPoolFound && !state.HostPoolFound) || (execution.snapshot().State.HostNetworkFound && !state.HostNetworkFound) || (execution.snapshot().State.VolumeFound && !state.VolumeFound)) {
		return errors.New("teardown did not retain approved data infrastructure")
	}
	return nil
}

func (execution *teardownExecution) teardownOwnerBinding() domain.YardOwner {
	if execution.activeYard == nil {
		return domain.YardOwner{}
	}
	uid, _ := strconv.Atoi(execution.activeYard.Environment[teardownOwnerUID])
	return domain.YardOwner{User: execution.activeYard.Environment[teardownOwnerUser], UID: uid, Profiles: execution.activeYard.Environment[teardownOwnerProfiles]}
}
