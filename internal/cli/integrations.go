package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/resource"
)

// IntegrationRuntime is shared by prepared mutations and the read-only query.
type IntegrationRuntime interface {
	IntegrationPlan(context.Context) (reconcileruntime.IntegrationPlan, error)
	ApplyIntegrations(context.Context, reconcileruntime.IntegrationPlan) error
}

func (cli *CLI) integrationRuntime(loaded config.Loaded) IntegrationRuntime {
	if cli.options.IntegrationRuntime != nil {
		return cli.options.IntegrationRuntime(loaded)
	}
	runtime := cli.initPlatform(loaded, nil)
	return runtime.(IntegrationRuntime)
}

func (cli *CLI) planIntegrations(ctx context.Context, loaded config.Loaded) (profiles.IntegrationPlan, error) {
	runtime := cli.integrationRuntime(loaded)
	plan, err := runtime.IntegrationPlan(ctx)
	if err != nil {
		return profiles.IntegrationPlan{}, err
	}
	return profiles.IntegrationPlan{Changed: plan.Changed, Scope: plan.Scope, Consequences: plan.Steps, Warnings: plan.Warnings,
		StateBinding: plan.StateBinding, OperationSteps: plan.OperationSteps,
		Check: func(ctx context.Context) error {
			observed, err := runtime.IntegrationPlan(ctx)
			if err != nil {
				return err
			}
			return reconcileruntime.CheckIntegrationPlan(plan, observed)
		},
		Apply: func(ctx context.Context) error { return runtime.ApplyIntegrations(ctx, plan) },
	}, nil
}

func (prepared *preparedCommand) prepareIntegration(ctx context.Context, _ *setup.Draft) error {
	cli := prepared.CLI
	request, err := grammar.ParseIntegration(prepared.Arguments)
	if err != nil {
		return domain.UsageError{Cause: err}
	}
	prepared.setGateSubject(releasegate.VerbSubject(request.Verb, releasegate.MemberIntegrationDisable))
	if prepared.Loaded.Context.AccessKind == domain.AccessRemote {
		return errors.New("remote integration requires an owner-built operation plan")
	}
	if request.Verb == "status" {
		status, err := cli.queryIntegrationStatus(ctx, prepared.Loaded, request.ID)
		if err != nil {
			return err
		}
		prepared.displayOnly = func() { cli.printIntegrationStatus(status, request.JSON) }
		return nil
	}
	execution, err := cli.profileService().PrepareIntegration(ctx, prepared.Loaded, request.ID, request.Verb == "enable")
	if err != nil {
		return err
	}
	prepared.exactState = execution.StateBinding()
	prepared.stepsComplete = execution.Plan.Scope != ""
	prepared.steps = execution.OperationSteps
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return "integration.reconcile", domain.ActionDelta{Changed: execution.Changed(), Consequences: execution.Consequences}, nil
	}
	prepared.executeNoOp = true // Running/stale checks also apply to already-converged commands.
	prepared.preview = func() {
		for _, step := range execution.Consequences {
			fmt.Fprintln(cli.options.Stdout, "  "+step)
		}
		for _, warning := range execution.Plan.Warnings {
			fmt.Fprintln(cli.options.Stdout, "Warning: "+warning)
		}
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		return domain.AdapterResult{Schema: 1, OperationID: prepared.Plan.OperationID, Status: "ok"}, cli.profileService().ApplyIntegration(ctx, execution)
	}
	return nil
}

// integrationObservedStates are the values of integrationStatus.Observed that an owner may return.
var integrationObservedStates = []string{"ready", "pending", "conflict", "stopped", "missing", "unknown", "unmanaged"}

type integrationStatus struct {
	Yard          string                      `json:"yard"`
	ID            string                      `json:"id,omitempty"`
	Selection     config.IntegrationSelection `json:"selection"`
	Observed      string                      `json:"observed"`
	ObservedScope string                      `json:"observed_scope"`
	Inventory     []integrationInventoryEntry `json:"inventory"`
	Detail        string                      `json:"detail,omitempty"`
	Health        map[string]string           `json:"health,omitempty"`
	Unmanaged     map[string]string           `json:"unmanaged,omitempty"`
	// Retained persist backups and stages are state, never a readiness warning.
	PersistRetained []reconcileruntime.PersistRetained `json:"persist_retained,omitempty"`
	// PersistRetainedLines are the rendered retained items with their next step.
	PersistRetainedLines []string `json:"persist_retained_lines,omitempty"`
	// PersistRetainedUnavailable states why retained persist data could not be listed.
	PersistRetainedUnavailable string `json:"persist_retained_unavailable,omitempty"`
}

type integrationInventoryEntry struct {
	config.ComponentSelection
	Observed string `json:"observed"`
}

func (cli *CLI) queryIntegrationStatus(ctx context.Context, loaded config.Loaded, id string) (integrationStatus, error) {
	if loaded.Context.AccessKind == domain.AccessRemote {
		session, err := cli.openOwnerRPC(ctx, loaded.Context)
		if err != nil {
			return integrationStatus{}, err
		}
		defer session.Close()
		if err := session.Negotiate(ctx); err != nil {
			return integrationStatus{}, err
		}
		return ownerIntegrationStatus(ctx, session, loaded.Context, cli.ensureOperationID(), id)
	}
	status := integrationStatus{Yard: loaded.Context.YardName, ID: id, Selection: loaded.Integrations, Observed: "unknown", ObservedScope: "yard"}
	for _, component := range loaded.IntegrationInventory() {
		status.Inventory = append(status.Inventory, integrationInventoryEntry{ComponentSelection: component, Observed: "not-inspected"})
	}
	if id != "" && !loaded.Catalog.RetiredIntegration(id) {
		if _, err := config.ResolveIntegrationSelection(loaded.Environment, []string{id}); err != nil {
			return status, err
		}
	}
	incus, _ := cli.statusPorts()
	instance, err := incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		status.Observed = "missing"
		return status, nil
	}
	if err != nil {
		status.Detail = err.Error()
		return status, nil
	}
	if !strings.EqualFold(instance.Status, "running") {
		status.Observed = "stopped"
		return status, nil
	}
	runtime := cli.integrationRuntime(loaded)
	if native, ok := runtime.(reconcileruntime.Runtime); ok {
		// Status must assess the same initial ownership adoption as activation.
		// Preparation only observes; publishing inventory still requires apply.
		prepared, _, err := prepareLegacyIntegrationAdoption(ctx, loaded.Integrations, native)
		if err != nil {
			status.Observed = "conflict"
			status.Detail = err.Error()
			cli.listPersistRetained(ctx, loaded, &status)
			return status, nil
		}
		runtime = prepared.(reconcileruntime.Runtime)
	}
	plan, err := runtime.IntegrationPlan(ctx)
	if err != nil {
		status.Observed = "conflict"
		status.Detail = err.Error()
		// Retained backups are assessed independently of the plan.
		cli.listPersistRetained(ctx, loaded, &status)
		return status, nil
	}
	status.Observed = "ready"
	if plan.Changed {
		status.Observed = "pending"
		status.Detail = strings.Join(plan.Steps, "; ")
	}
	if len(plan.Warnings) != 0 {
		if status.Detail != "" {
			status.Detail += "; "
		}
		status.Detail += strings.Join(plan.Warnings, "; ")
	}
	_, executor := cli.statusPorts()
	healthEnvironment := loaded.Environment
	if id != "" {
		healthEnvironment = maps.Clone(loaded.Environment)
		healthEnvironment["CODING_TOOL_INTEGRATIONS"] = ""
		if slices.Contains(status.Selection.Effective, id) {
			healthEnvironment["CODING_TOOL_INTEGRATIONS"] = id
		}
	}
	status.Health = cli.native().StatusFacts(resource.StatusContract{Environment: healthEnvironment, Executor: executor}).ReadIntegrationHealth(ctx, loaded.Context, true)
	status.Unmanaged = cli.native().StatusFacts(resource.StatusContract{Environment: loaded.Environment, Executor: executor, Profiles: loaded.Catalog.Profiles()}).ReadUnmanagedIntegrations(ctx, loaded.Context, true)
	if detail, exists := status.Unmanaged[id]; exists {
		status.Observed, status.Detail = "unmanaged", detail
	}
	cli.listPersistRetained(ctx, loaded, &status)
	for index := range status.Inventory {
		entry := &status.Inventory[index]
		if state, exists := status.Health[entry.ID]; exists {
			entry.Observed = state
		}
		if _, exists := status.Unmanaged[entry.ID]; exists {
			entry.Observed = "unmanaged"
		}
	}
	return status, nil
}

// listPersistRetained records retained backups and stages beside any other
// status, independent of the plan and of the current selection.
func (cli *CLI) listPersistRetained(ctx context.Context, loaded config.Loaded, status *integrationStatus) {
	runtime, ok := cli.initPlatform(loaded, nil).(reconcileruntime.Runtime)
	if !ok {
		return
	}
	retained, err := runtime.ReadPersistRetained(ctx)
	if err != nil {
		status.PersistRetainedUnavailable = err.Error()
		return
	}
	status.PersistRetained, status.PersistRetainedLines = retained, runtime.PersistRetainedLines(retained)
}

func (cli *CLI) printIntegrationStatus(status integrationStatus, jsonOutput bool) {
	if jsonOutput {
		_ = json.NewEncoder(cli.options.Stdout).Encode(status)
		return
	}
	requested := strings.Join(status.Selection.Requested, " ")
	if !status.Selection.Present {
		requested = "<unset>"
	} else if requested == "" {
		requested = "<empty>"
	}
	fmt.Fprintf(cli.options.Stdout, "Yard: %s\nRequested: %s\nEffective: %s\nSource: %s (%s)\nObserved (yard): %s\n", status.Yard, requested, strings.Join(status.Selection.Effective, " "), status.Selection.Provenance.Path, status.Selection.Provenance.Scope, status.Observed)
	for _, id := range slices.Sorted(maps.Keys(status.Unmanaged)) {
		fmt.Fprintf(cli.options.Stdout, "%s: unmanaged — %s\n", id, status.Unmanaged[id])
	}
	for _, line := range status.PersistRetainedLines {
		fmt.Fprintln(cli.options.Stdout, line)
	}
	if status.PersistRetainedUnavailable != "" {
		fmt.Fprintln(cli.options.Stdout, "persist retained data not listed: "+status.PersistRetainedUnavailable)
	}
	for _, entry := range status.Inventory {
		fmt.Fprintf(cli.options.Stdout, "  %s: requested=%t effective=%t eligible=%t reason=%s; %s (%s, %s:%d); runtime=%s\n", entry.ID, entry.Requested, entry.Effective, entry.Eligible, entry.Reason, entry.SourceGroup, entry.Source.Scope, entry.Source.Path, entry.Source.Line, entry.Observed)
	}
	if len(status.Inventory) != 0 {
		for _, source := range status.Inventory[0].Overridden {
			fmt.Fprintf(cli.options.Stdout, "  overridden: %s (%s scope, %s:%d)\n", source.Status, source.Scope, source.Path, source.Line)
		}
	}
	if status.ID != "" {
		fmt.Fprintf(cli.options.Stdout, "%s: requested=%t effective=%t required-by=%s\n", status.ID, slices.Contains(status.Selection.Requested, status.ID), slices.Contains(status.Selection.Effective, status.ID), strings.Join(status.Selection.DependencyReasons[status.ID], ", "))
	}
	if len(status.Selection.Retired) != 0 {
		fmt.Fprintf(cli.options.Stdout, "Retired and ignored: %s\n", strings.Join(status.Selection.Retired, " "))
	}
	if !status.Selection.AllowsCodingTools {
		fmt.Fprintln(cli.options.Stdout, "Coding tools: forbidden by yard role")
	}
	if status.ID == "" {
		ids := make([]string, 0, len(status.Selection.DependencyReasons))
		for id := range status.Selection.DependencyReasons {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			fmt.Fprintf(cli.options.Stdout, "%s required by: %s\n", id, strings.Join(status.Selection.DependencyReasons[id], ", "))
		}
	}
	if status.Detail != "" {
		fmt.Fprintln(cli.options.Stdout, status.Detail)
	}
	for _, name := range status.Selection.Effective {
		if state, present := status.Health[name]; present {
			fmt.Fprintf(cli.options.Stdout, "%s health: %s\n", name, state)
		}
	}
}

// Init applies integrations inside its provision stage. A pending persist
// transfer moves data, so its exact steps are disclosed and bound in the init plan.
func (prepared *preparedCommand) capturePersistSteps(plan reconcileruntime.IntegrationPlan) {
	transfers := plan.PersistOperationSteps(prepared.Loaded.Context.IncusProject + "/" + prepared.Loaded.Context.YardInstanceName)
	if len(transfers) == 0 {
		return
	}
	prepared.exactState = appoperation.StateDigest([]string{prepared.exactState, plan.StateBinding()})
	steps := prepared.steps
	prepared.steps = func() []domain.OperationStep {
		result := steps()
		for _, transfer := range transfers {
			if !slices.ContainsFunc(result, func(step domain.OperationStep) bool { return step.ID == transfer.ID }) {
				result = append(result, transfer)
			}
		}
		return result
	}
}
