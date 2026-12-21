package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func stepState(converged, conditional bool) (domain.StepDecision, string) {
	if converged {
		return domain.StepSkip, "converged"
	}
	if conditional {
		return domain.StepConditional, "unknown"
	}
	return domain.StepApply, "not converged"
}

func (execution *initExecution) operationSteps() []domain.OperationStep {
	yard := execution.loaded.Context
	target := yard.IncusProject + "/" + yard.YardInstanceName
	steps := []domain.OperationStep{}
	appendStep := func(id, scope, desired, verify, consequence string, converged, conditional bool) {
		decision, observed := stepState(converged, conditional)
		step := domain.OperationStep{ID: id, Target: scope, Observed: observed, Desired: desired, Decision: decision,
			Preconditions: []string{"owner configuration and captured source identities are unchanged", "native ownership and permission guards pass"}, Verify: verify, Consequence: consequence}
		if len(steps) != 0 {
			step.DependsOn = []string{steps[len(steps)-1].ID}
		}
		steps = append(steps, step)
	}
	if execution.adopting() {
		appendStep("init.adopt", target+" UUID "+execution.legacyContinuation.grant.InstanceUUID, "complete adopted project registration", "atomic metadata publication and native identity verified before exact continuation retirement", "register the existing yard without changing workloads or creating deletion ownership", false, false)
	}
	if execution.legacyContinuation != nil && !execution.adopting() && !execution.legacyContinuation.before.Exists {
		grant := execution.legacyContinuation.grant
		owner := fmt.Sprintf("normal reconciliation only; owner %s UID %d", grant.HostID, grant.OperatorUID)
		desired := fmt.Sprintf("%s; data %s; config %s; runtime %s; retain workloads and unproven destructive ownership", owner, grant.Context.Paths.DataHome, grant.Context.Paths.ConfigHome, grant.RuntimeRoot)
		desired = boundedStepFact(desired, owner+"; data, config and runtime paths; retain workloads and unproven destructive ownership", grant)
		appendStep("init.legacy-continuation", target+" UUID "+grant.InstanceUUID, desired, "protected CAS grant matches assessed owner and native identity", "grant limited legacy continuation; no reset or full uninstall authority", false, false)
		steps[len(steps)-1].Observed = "existing resources [" + strings.Join(grant.Resources, ", ") + "]; canonical restricted policy and profile already converged"
	}
	if execution.mode == initReconcile {
		for _, native := range execution.plan.Steps {
			if native.Stage.ID == ports.ReconcileStageIncus {
				pool := execution.loaded.Environment["SRV_POOL"]
				if pool == "" {
					pool = "default"
				}
				desired := fmt.Sprintf("%s; storage pool %s; operator UID %d", native.Stage.Label, pool, os.Getuid())
				if disclosure := execution.bridgeConversionConsequence(); disclosure != "" {
					desired += "; " + disclosure
				}
				if os.Getuid() != 0 {
					desired += "; install ACL tools if missing for native socket and policy lock access"
				}
				appendStep("init.stage.incus", "owner default Incus server", desired,
					"native VerifyStage incus confirms operator access, server API, storage and bridge", desired, native.Converged, native.Conditional)
				break
			}
		}
	}
	if execution.orphanIngressDeferred {
		appendStep("init.ingress.inspect", target, "no previously unapproved deselected public ingress",
			"inspect declared resource routes after owner Incus access is restored; refuse discovered cleanup", "restore owner Incus access and inspect deselected public ingress", false, true)
	}
	if execution.orphanIngress != nil {
		for _, entry := range execution.orphanIngress.entries {
			appendStep("init.ingress."+entry.definition.Name, target+":"+entry.contract.Device, "owned public ingress absent; preserve guest state",
				"inspect local device, ownership marker and native shutdown postcondition", "close owned public ingress for "+entry.definition.Command, false, false)
		}
	}
	if execution.integrationSelection != nil {
		appendStep("init.selection", execution.integrationSelection.path, "requested integrations ["+strings.Join(execution.loaded.Integrations.Requested, ", ")+"]",
			"read exact canonical integration settings", "record the selected yard's requested integration set", false, false)
	}
	if execution.powerPaths != nil {
		write := execution.powerPaths
		const prefix = "persist effective command power paths as desired host settings: "
		const suffix = "; retain them if later initialization fails"
		desired := prefix + strings.Join(write.Assignments, "; ") + suffix
		if len(desired) > operationStepTextLimit {
			names := make([]string, 0, len(write.Assignments))
			for _, assignment := range write.Assignments {
				name, _, _ := strings.Cut(assignment, "=")
				names = append(names, name)
			}
			desired = boundedStepFact(desired, prefix+strings.Join(names, "; ")+suffix, write.Assignments)
		}
		appendStep("init.power-paths", write.Path, desired, "protected compare-and-swap preserves unrelated assignments", "persist effective command power paths; retain them if later initialization fails", false, false)
	}
	if execution.bootstrap != nil {
		appendStep("init.registration", execution.bootstrap.targetPath, execution.bootstrap.description()+fmt.Sprintf("; owner-local SSH port %d", yard.SSHPort),
			"read exact published registration bytes and validate protected mode", execution.bootstrap.description(), false, false)
	}
	appendStep("init.host-id", yard.Paths.ConfigHome+"/host-id", "owner HostID "+execution.hostID,
		"read protected HostID and compare to the approved identity", "record owner HostID "+execution.hostID, !execution.hostIDPending, false)
	earlyKeys := false
	if execution.profileSetup != nil {
		for _, setup := range execution.profileSetup.items {
			if setup.key != nil && !earlyKeys {
				for _, native := range execution.plan.Steps {
					if native.Stage.ID == ports.ReconcileStageKeys {
						appendStep("init.stage.keys", target, native.Stage.Label,
							"native VerifyStage keys returns converged", native.Stage.Label, native.Converged, native.Conditional)
						earlyKeys = true
						break
					}
				}
			}
			consequences := (&initProfileSet{items: []*initProfileSetup{setup}}).consequences()
			consequence := strings.Join(consequences, "; ")
			if len(consequence) > operationStepTextLimit {
				var labels []string
				for _, field := range setup.definition.Setup.Fields {
					if _, exists := setup.values[field.Name]; exists {
						labels = append(labels, field.Label)
					}
				}
				consequence = consequences[0] + "; fingerprint:" + appoperation.StateDigest(consequences)
				if len(labels) != 0 {
					consequence = boundedStepList(consequence+"; settings: ", labels, ", ", "settings")
				}
			}
			appendStep("init.profile."+setup.definition.Name, setup.path, "protected profile settings and native consumer credential for "+setup.definition.Name,
				"read protected profile settings and validate native consumer mapping", consequence, false, false)
		}
	}
	if execution.mode == initReset {
		if execution.resetBaseline != nil {
			for _, step := range execution.resetBaseline.steps() {
				step.ID = "init.reset." + step.ID
				for index := range step.DependsOn {
					step.DependsOn[index] = "init.reset." + step.DependsOn[index]
				}
				steps = append(steps, step)
			}
		} else {
			for index, resource := range execution.teardownResources {
				appendStep(fmt.Sprintf("init.reset.resource.%d", index), target+":"+resource.Kind+"/"+resource.Pool+"/"+resource.Name,
					"absent before reconstruction", "native identity guard and absence check", "delete approved "+resource.Kind+" "+resource.Name, false, false)
			}
		}
		appendStep("init.reset", target, "approved instance and disk data absent before reconstruction", "inspect approved teardown absence", "delete the yard instance and its disk data", false, false)
	}
	if execution.mode == initConfigs {
		appendStep("init.configs", target, "current agent instructions and default configs", "native ConfigsConverged returns true", "refresh in-yard agent instructions and default configs", !execution.configsChanged, false)
		return steps
	}
	for _, native := range execution.plan.Steps {
		if execution.mode == initReconcile && native.Stage.ID == ports.ReconcileStageIncus || earlyKeys && native.Stage.ID == ports.ReconcileStageKeys {
			continue
		}
		scope := target
		if native.Stage.ID == ports.ReconcileStageNetworkPolicy || native.Stage.ID == ports.ReconcileStagePowerImport {
			names := make([]string, 0, len(execution.powerYards))
			for _, peer := range execution.powerYards {
				names = append(names, peer.IncusProject+"/"+peer.YardInstanceName)
			}
			scope = "registered owner yards [" + strings.Join(names, ", ") + "]"
		}
		desired := native.Stage.Label
		if native.Stage.ID == ports.ReconcileStageNetwork {
			scope = "owner host networking for " + target + " bridge " + yard.IncusBridge
			desired = fmt.Sprintf("host NetworkManager and route safety; bridge DHCP/DNS and forwarding rules if UFW is active; native policy lock access for operator UID %d; with NetworkManager active, the first init or a migration without evidence needs one host reboot; a soft reboot does not count (the host boot ID must change)", os.Getuid())
		}
		if native.Stage.ID == ports.ReconcileStageProvision {
			if disclosure := execution.bubblewrapProvisionConsequence(); disclosure != "" {
				desired += ". " + disclosure
			}
		}
		consequence := desired
		if native.Stage.ID == ports.ReconcileStageNetworkPolicy {
			if execution.networkDefault {
				consequence = "enable yard network isolation on this new host, as yard network isolation on does; yard network isolation off disables it"
			} else if execution.networkMayDefault {
				consequence += "; " + defaultIsolationConsequence
			}
			consequence = networkPolicyConsequence(consequence, execution.networkPairs, execution.networkServices)
		}
		if detach := execution.extrasDetach; native.Stage.ID == ports.ReconcileStageExtras && detach.Unverified {
			consequence = fmt.Sprintf("yard %s: detaches any attached yx-* device that no selected profile requests (the instance is not readable now)", yard.YardName)
		} else if native.Stage.ID == ports.ReconcileStageExtras && len(detach.Devices) != 0 {
			consequence = boundedStepList(fmt.Sprintf("yard %s: detaches devices no selected profile requests: ", yard.YardName), detach.Devices, " ", "devices")
		}
		if native.Stage.ID == ports.ReconcileStageInstance && len(execution.routeRemoval) != 0 {
			removal := boundedStepList(fmt.Sprintf("yard %s: removes route mounts no selected profile declares: ", yard.YardName), execution.routeRemoval, " ", "devices")
			if yard.YardKind == domain.YardVM {
				removal += "; a running VM yard restarts to remove them"
			}
			consequence += ". " + removal
		}
		if native.Stage.ID == ports.ReconcileStageInstance && execution.kvmDetach {
			consequence += fmt.Sprintf(". yard %s: detaches the core /dev/kvm device kvm (only NESTED_E2E_VMS uses it); a profile's YARD_DEVICES=kvm keeps its own yx-dev-kvm; processes that opened it keep it until they exit", yard.YardName)
		}
		appendStep("init.stage."+string(native.Stage.ID), scope, desired,
			"native VerifyStage "+string(native.Stage.ID)+" returns converged", consequence, native.Converged, native.Conditional)
		if native.Converged && native.Diagnostic != "" {
			// Stage diagnostics are joined with "; "; bound them like any step text.
			steps[len(steps)-1].Observed = boundedStepList(steps[len(steps)-1].Observed+"; ", strings.Split(native.Diagnostic, "; "), "; ", "diagnostics")
		}
		if execution.mode == initReconcile && native.Stage.ID == ports.ReconcileStageProvision {
			for index, path := range execution.integrationAdoption.Adoption {
				appendStep(fmt.Sprintf("init.integration-adoption.%d", index), path, "matching legacy artifact enrolled during approved provisioning",
					"native integration inventory and structured ownership receipts confirm enrollment performed within provisioning",
					fmt.Sprintf("yard %s: take matching legacy path under integration management during provisioning: %s", yard.YardName, path), false, false)
				step := &steps[len(steps)-1]
				step.Observed = "captured matching legacy artifact awaiting enrollment within provisioning"
				step.Preconditions = append(step.Preconditions, "captured legacy adoption fingerprint remains unchanged before any write")
			}
		}
	}
	steps = append(steps, execution.runtimePlan.OperationSteps(target)...)
	// Retirement runs after the runtimes converge and before the hook retry. A
	// record of a runtime this init refreshes goes only if that runtime then
	// converges, which retirement checks afresh.
	if len(execution.pendingRecords) != 0 {
		appendStep("init.pending-records", target, "no recorded yard-scoped runtime failure remains for this yard",
			"the yard's pending activation records are absent after its converged runtimes",
			"retire the yard's resolved local pending activation records: "+strings.Join(execution.pendingRecords, " "), false, false)
	}
	if len(execution.refreshingRecords) != 0 {
		appendStep("init.pending-records.refreshed", target, "no recorded yard-scoped runtime failure remains for this yard",
			"the runtime is observed converged afresh before its record is retired",
			"retire each local pending activation record whose runtime is then observed converged: "+strings.Join(execution.refreshingRecords, " "), false, true)
	}
	// Hooks and final power may become observable only after approved stages.
	// They stay in the original step set even if those stages converge meanwhile.
	if execution.hookPlan != nil {
		if metadata := execution.hookPlan.MetadataOperationStep(target); metadata != nil {
			steps = append(steps, *metadata)
		}
		steps = append(steps, execution.hookPlan.OperationStep(target))
	} else {
		appendStep("init.project-hooks", target, "retry installed project hooks for the captured project set",
			"native hook runner reports each installed hook outcome", "retry installed project hooks once for active resources", execution.hooksOnly() && !execution.hooksApplicable, !execution.hooksOnly())
	}
	appendStep("init.finalize", target, "configured desired power and host boot reconciliation", "native VerifyStage finalize returns converged",
		"restore and commit the configured desired yard power state", execution.hooksOnly(), !execution.hooksOnly())
	steps = append(steps, execution.profileProvision.operationSteps(execution.loaded)...)
	return steps
}

func (execution *initExecution) bubblewrapProvisionConsequence() string {
	if execution.loaded.Environment["BWRAP_APPARMOR"] == "off" {
		return "If Subyard owns Bubblewrap AppArmor policy in this yard, disable its boot loader and unload the two verified profiles"
	}
	if execution.loaded.Context.YardKind == domain.YardContainer {
		return "If the developer sandbox needs AppArmor policy or the yard's managed policy needs repair, load the two distribution Bubblewrap AppArmor profiles and enable their boot loader as needed"
	}
	return ""
}

func (execution *initExecution) stateBinding() string {
	type registration struct {
		Profile, Source, Target string
		Content                 []byte
	}
	var bootstrap *registration
	if execution.bootstrap != nil {
		bootstrap = &registration{execution.bootstrap.profile, execution.bootstrap.sourcePath, execution.bootstrap.targetPath, execution.bootstrap.content}
	}
	type selection struct {
		Path    string
		Before  config.PersistentFileSnapshot
		Desired []byte
	}
	var integration *selection
	if execution.integrationSelection != nil {
		integration = &selection{Path: execution.integrationSelection.path, Before: execution.integrationSelection.before}
		if execution.integrationSelection.write != nil {
			integration.Desired = execution.integrationSelection.write.Content
		}
	}
	type profileSetup struct {
		Name, Path, KeyPath string
		Before              config.PersistentFileSnapshot
		Values              map[string]any
		KeyBinding          string
	}
	setups := []profileSetup{}
	if execution.profileSetup != nil {
		for _, setup := range execution.profileSetup.items {
			captured := profileSetup{Name: setup.definition.Name, Path: setup.path, KeyPath: setup.keyPath, Before: setup.before, Values: setup.values}
			if setup.key != nil {
				captured.KeyBinding = setup.key.Binding
			}
			setups = append(setups, captured)
		}
	}
	return appoperation.StateDigest(struct {
		Legacy    string
		Bootstrap *registration
		Selection *selection
		Profiles  []profileSetup
		Power     *config.PowerPathsWrite
		HostID    string
		Peers     []domain.Context
		Stages    any
		Teardown  any
		Reset     string
		Provision string
		Runtimes  string
		Hooks     string
		Pairs     [2][]yardnetwork.Pair
		Services  [2][]yardnetwork.HostService
		Default   [2]bool
	}{
		execution.legacyContinuation.binding(), bootstrap, integration, setups, execution.powerPaths, execution.hostID, slices.Clone(execution.powerYards), execution.approvedPlan, execution.teardownResources, execution.resetBinding(), execution.profileProvision.stateBinding(), execution.runtimePlan.Binding(), execution.hookPlan.Binding(), execution.networkPairs, execution.networkServices, [2]bool{execution.networkDefault, execution.networkMayDefault}})
}

func (execution *initExecution) resetBinding() string {
	if execution.resetBaseline == nil {
		return ""
	}
	return execution.resetBaseline.binding()
}

func (execution *provisionExecution) operationSteps(loaded config.Loaded) []domain.OperationStep {
	if execution == nil {
		return nil
	}
	target := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
	steps := []domain.OperationStep{}
	if execution.endpoint != nil {
		steps = append(steps, domain.OperationStep{ID: "provision.endpoint", Target: execution.endpoint.path, Observed: "captured protected registration",
			Desired: fmt.Sprint(execution.endpoint.values), Decision: domain.StepApply,
			Preconditions: []string{"captured source, owner interface and address remain valid"}, Verify: "read exact published endpoint settings and validate mode",
			Consequence: strings.Join(execution.endpoint.consequences(), "; ")})
	}
	decision, observed := stepState(!execution.requiresPowerCycle, false)
	steps = append(steps, domain.OperationStep{ID: "provision.power", Target: target, Observed: observed, Desired: "temporarily running; restore captured desired power",
		Decision: decision, Preconditions: []string{"native power and start safety guards pass"}, Verify: "native power restoration verified", Consequence: "temporarily start the yard if required and restore its desired power"})
	for _, profile := range execution.profiles {
		conditional := execution.requiresPowerCycle
		decision, observed := stepState(!slices.Contains(execution.changedProfiles, profile), conditional)
		steps = append(steps, domain.OperationStep{ID: "provision.profile." + profile, Target: target + ":profile " + profile,
			Observed: observed, Desired: "converged profile " + profile, Decision: decision,
			Preconditions: []string{"captured profile selection and native profile-check contract are unchanged"}, DependsOn: []string{"provision.power"},
			Verify: "native profile check returns converged", Consequence: "provision profile " + profile})
	}
	for _, definition := range execution.startupSlots {
		eligible := slices.ContainsFunc(execution.startupSeeds, func(seed resource.Definition) bool { return seed.Command == definition.Command })
		decision, observed := stepState(!eligible, execution.startupSeedDeferred)
		steps = append(steps, domain.OperationStep{ID: "provision.startup." + definition.Name, Target: target + ":" + startupIntentKey(definition),
			Observed: observed, Desired: "pending first-start resource activation", Decision: decision,
			Preconditions: []string{"native startup seed ownership is clean; no public ingress is opened"}, DependsOn: []string{"provision.profile." + definition.Profile},
			Verify: "read native startup intent pending or already enabled", Consequence: "arm first-start activation of " + definition.Command})
	}
	return steps
}

func (execution *provisionExecution) stateBinding() string {
	if execution == nil {
		return ""
	}
	type endpoint struct {
		Path      string
		Before    config.PersistentFileSnapshot
		Content   []byte
		Values    map[string]string
		Contracts any
	}
	var saved *endpoint
	if execution.endpoint != nil {
		saved = &endpoint{execution.endpoint.path, execution.endpoint.before, execution.endpoint.content, execution.endpoint.values, execution.endpoint.contracts}
	}
	return appoperation.StateDigest(struct {
		Profiles any
		Power    bool
		Endpoint *endpoint
		Seeds    any
	}{execution.approvedProfiles, execution.approvedPowerCycle, saved, execution.startupSeeds})
}

// assessExtrasDetach records the owned extras devices that the pending extras
// stage detaches, so the plan names each device loss before confirmation. A
// conditional extras stage counts too. A profile declaration refusal refuses
// planning. A yard without an instance detaches nothing; when the instance
// cannot be read, the plan says that any attached yx-* device no selected
// profile requests is detached.
func (execution *initExecution) assessExtrasDetach(ctx context.Context, runtime reconcileruntime.Runtime) error {
	execution.extrasDetach = reconcileruntime.ExtrasDetach{}
	if execution.mode == initReset || !slices.ContainsFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
		return step.Stage.ID == ports.ReconcileStageExtras && !step.Converged
	}) {
		return nil
	}
	detach, err := runtime.ExtrasDetachPlanned(ctx)
	if err != nil {
		return fmt.Errorf("check init stage %q: %w", ports.ReconcileStageExtras, err)
	}
	execution.extrasDetach = detach
	return nil
}

// assessRouteRemoval records the route mounts and the core kvm device that the
// pending instance stage removes, so the plan names them and a VM yard's
// restart for route mounts.
func (execution *initExecution) assessRouteRemoval(ctx context.Context, runtime reconcileruntime.Runtime) error {
	execution.routeRemoval = nil
	execution.kvmDetach = false
	if execution.mode == initReset || !slices.ContainsFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
		return step.Stage.ID == ports.ReconcileStageInstance && !step.Converged
	}) {
		return nil
	}
	removal, err := runtime.RouteMountsRemoved(ctx)
	if err != nil {
		return fmt.Errorf("check init stage %q: %w", ports.ReconcileStageInstance, err)
	}
	execution.routeRemoval = removal
	execution.kvmDetach = runtime.CoreKVMDetached(ctx)
	return nil
}

// assessBridgeConversion records whether the pending Incus stage changes the
// host bridge's IPv4 filter. Reset runs that stage as well.
func (execution *initExecution) assessBridgeConversion(ctx context.Context, runtime reconcileruntime.Runtime) error {
	execution.bridgeConversion = reconcileruntime.BridgeConversionNone
	if execution.mode != initReconcile && execution.mode != initReset || !slices.ContainsFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
		return step.Stage.ID == ports.ReconcileStageIncus && !step.Converged
	}) {
		return nil
	}
	conversion, err := runtime.BridgeFirewallConversion(ctx)
	if err != nil {
		return fmt.Errorf("check init stage %q: %w", ports.ReconcileStageIncus, err)
	}
	execution.bridgeConversion = conversion
	return nil
}

func (execution *initExecution) bridgeConversionConsequence() string {
	bridge := execution.loaded.Context.IncusBridge
	const interruption = "briefly interrupting networking of running yards on that bridge"
	switch execution.bridgeConversion {
	case reconcileruntime.BridgeConversionNeeded:
		return fmt.Sprintf("turn off the %s IPv4 bridge filter inside a user namespace, %s", bridge, interruption)
	case reconcileruntime.BridgeConversionPossible:
		return fmt.Sprintf("if the owned %s bridge has its IPv4 filter on, turn it off inside a user namespace, %s", bridge, interruption)
	}
	return ""
}

// defaultIsolationConsequence is the network-policy stage on a host that
// init cannot read before the stage runs.
const defaultIsolationConsequence = "if the host is then without a saved network policy or any Incus instance, " +
	"enable yard network isolation, as yard init does on a new host"

// recordNetworkStage records what the pending network-policy stage saves
// and whether it turns isolation on, from its plan. On reset, or without a
// plan, it records the yard's declarations: the stage may save them and,
// with DefaultOn, enable isolation. A conditional stage under isolation, or
// one that enables it, reports the declarations it cannot resolve, as the
// plan does not refuse them.
func (execution *initExecution) recordNetworkStage(runtime reconcileruntime.Runtime) error {
	execution.networkPairs = [2][]yardnetwork.Pair{}
	execution.networkServices = [2][]yardnetwork.HostService{}
	execution.networkDefault, execution.networkMayDefault = false, false
	service, _ := runtime.NetworkPolicy.(*yardnetwork.Service)
	index := slices.IndexFunc(execution.plan.Steps, func(step application.ReconcileStep) bool {
		return step.Stage.ID == ports.ReconcileStageNetworkPolicy && !step.Converged
	})
	if service == nil || index < 0 {
		return nil
	}
	planned := execution.mode != initReset && execution.networkStageErr == nil
	if planned {
		stage := execution.networkStage
		execution.networkPairs, execution.networkServices, execution.networkDefault = stage.Pairs, stage.Services, stage.Default
		// Without isolation, now or by default, the stage saves nothing a
		// declaration could refuse.
		saved := stage.Plan.Before.Policy
		if !execution.plan.Steps[index].Conditional || !stage.Default && !saved.Isolation && !saved.AppliedIsolation {
			return nil
		}
	}
	pairs, services, err := service.Declarations(networkYard(execution.loaded.Context))
	if err != nil {
		return fmt.Errorf("check init stage %q: %w", ports.ReconcileStageNetworkPolicy, err)
	}
	if !planned {
		execution.networkMayDefault = service.DefaultOn
		execution.networkPairs[0], execution.networkServices[0] = pairs, services
	}
	return nil
}

const networkServiceSuffix = "; applies the host egress rules as root without restarting yards"

// networkPolicyConsequence appends the pairs and the services to prefix
// within the step text limit; the pairs leave room for the service count.
func networkPolicyConsequence(prefix string, pairs [2][]yardnetwork.Pair, services [2][]yardnetwork.HostService) string {
	reserve := 0
	if count := len(services[0]) + len(services[1]); count != 0 {
		reserve = len(fmt.Sprintf(". %d services", count)) + len(networkServiceSuffix)
	}
	return networkServiceConsequence(networkPairConsequence(prefix, pairs, reserve), services)
}

// networkServiceConsequence appends the services to prefix within the step
// text limit.
func networkServiceConsequence(prefix string, services [2][]yardnetwork.HostService) string {
	var text []string
	for index, verb := range []string{"save", "remove"} {
		for _, service := range services[index] {
			text = append(text, fmt.Sprintf("%s network service %s declared by profile %s", verb, service, service.Profile))
		}
	}
	if len(text) == 0 {
		return prefix
	}
	return boundedStepListBefore(prefix+". ", text, "; ", "services", networkServiceSuffix, 0)
}

// networkPairConsequence appends the pairs to prefix within the step text
// limit less reserve.
func networkPairConsequence(prefix string, pairs [2][]yardnetwork.Pair, reserve int) string {
	var text []string
	targets := []string{}
	for index, verb := range []string{"save", "remove"} {
		for _, pair := range pairs[index] {
			text = append(text, fmt.Sprintf("%s network pair %s declared by profile %s", verb, pair, pair.Profile))
			if !slices.Contains(targets, pair.To) {
				targets = append(targets, pair.To)
			}
		}
	}
	if len(text) == 0 {
		return prefix
	}
	restarts := func(targets string) string {
		return fmt.Sprintf("; restarts %s, which closes their active connections, including sessions other yards hold through them", targets)
	}
	result := boundedStepListBefore(prefix+". ", text, "; ", "pairs", restarts("target yards "+strings.Join(targets, ", ")), reserve)
	if len(result)+reserve > operationStepTextLimit {
		// Too many targets to name: count them, as the pairs.
		result = boundedStepListBefore(prefix+". ", text, "; ", "pairs", restarts(fmt.Sprintf("%d target yards", len(targets))), reserve)
	}
	return result
}

// operationStepTextLimit is the byte bound of one operation step text.
const operationStepTextLimit = domain.MaxOperationStepTextBytes

func boundedStepFact(text, summary string, binding any) string {
	if len(text) <= operationStepTextLimit {
		return text
	}
	return summary + "; fingerprint:" + appoperation.StateDigest(binding)
}

// boundedStepList appends items joined by separator to prefix within the step
// text bound, ending with "and N more" when they do not all fit, or naming
// only their count when none fits.
func boundedStepList(prefix string, items []string, separator, noun string) string {
	return boundedStepListBefore(prefix, items, separator, noun, "", 0)
}

// boundedStepListBefore is boundedStepList with suffix after the items, also
// within the limit, less reserve bytes for text that follows.
func boundedStepListBefore(prefix string, items []string, separator, noun, suffix string, reserve int) string {
	for shown := len(items); shown > 0; shown-- {
		text := prefix + strings.Join(items[:shown], separator)
		if rest := len(items) - shown; rest != 0 {
			text += fmt.Sprintf(" and %d more", rest)
		}
		if len(text)+len(suffix)+reserve <= operationStepTextLimit {
			return text + suffix
		}
	}
	return fmt.Sprintf("%s%d %s", prefix, len(items), noun) + suffix
}
