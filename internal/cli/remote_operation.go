package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"slices"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/state"
)

const ownerServicesCapability = rpc.CapabilityOwnerServicesV1

func ownerPreparedInvocation(definition command.Definition, arguments []string) bool {
	if definition.Family == command.FamilyConfig {
		arguments = grammar.ConfigVerbs(arguments)
		return len(arguments) > 0 && (arguments[0] == "sync" || arguments[0] == "set" || arguments[0] == "unset" || arguments[0] == "apply")
	}
	// These commands retain controller-facing registry metadata, but their
	// project mutations and authoritative record belong to the selected owner.
	if definition.Remote == command.RemoteLocal && definition.Family == command.FamilyProject && (definition.Name == "clone" || definition.Name == "remove") {
		return true
	}
	if definition.Remote != command.RemoteForward {
		return false
	}
	switch definition.Family {
	case command.FamilyAccess, command.FamilyIntegration, command.FamilyInit, command.FamilyLifecycle, command.FamilyTeardown, command.FamilyService:
		return true
	case command.FamilyProvision:
		return !grammar.ProvisionList(arguments)
	case command.FamilyTestVMs:
		return !grammar.TestVMStatus(arguments)
	case command.FamilyKeys:
		return grammar.KeysExact(definition, arguments)
	case command.FamilyResourceVerb:
		return true
	case command.FamilyProject, command.FamilyProjectEnv:
		return definition.Name == "clone" || definition.Name == "remove" || definition.Name == "up" || definition.Name == "down"
	default:
		return false
	}
}

func (cli *CLI) openOwnerRPC(ctx context.Context, yard domain.Context) (owners.Session, error) {
	ownerYard := yard.OwnerYardName
	if ownerYard == "" {
		ownerYard = "default"
	}
	return cli.native().OpenOwnerSession(ctx, yard.OwnerEndpoint, ownerYard, environmentList(cli.env, nil), cli.options.WorkingDir)
}

func ownerIntegrationStatus(ctx context.Context, session owners.Session, yard domain.Context, operationID, id string) (integrationStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var status integrationStatus
	if err := session.Call(ctx, rpc.MethodIntegrationStatus, operationID, struct {
		ID        string `json:"id"`
		OwnerOnly bool   `json:"ownerOnly"`
	}{id, true}, &status); err != nil {
		return status, err
	}
	ownerYard := yard.OwnerYardName
	if ownerYard == "" {
		ownerYard = "default"
	}
	if status.Yard != ownerYard || status.ID != id ||
		!slices.Contains(integrationObservedStates, status.Observed) {
		return integrationStatus{}, errors.New("owner returned an invalid integration status")
	}
	for name, state := range status.Health {
		if !slices.Contains(status.Selection.Effective, name) || (id != "" && name != id) ||
			!slices.Contains([]string{"ready", "starting", "failed", "unknown"}, state) {
			return integrationStatus{}, errors.New("owner returned an invalid integration health status")
		}
	}
	return status, nil
}

func (prepared *preparedCommand) prepareRemoteOperation(ctx context.Context) error {
	cli := prepared.CLI
	var request grammar.Integration
	if prepared.Definition.Family == command.FamilyIntegration {
		var err error
		request, err = grammar.ParseIntegration(prepared.Arguments)
		if err != nil {
			return err
		}
	}
	session, err := cli.openOwnerRPC(ctx, prepared.Loaded.Context)
	if err != nil {
		return err
	}
	prepared.closeResource = func() error {
		err := session.Close()
		// Join the SSH writer before reporting diagnostics through caller-owned
		// streams, which can share a non-concurrent writer with the preview.
		_, _ = cli.options.Stderr.Write(session.Diagnostics())
		return err
	}
	if err = session.Negotiate(ctx); err != nil {
		return err
	}
	if (prepared.Definition.Family == command.FamilyService || prepared.Definition.Family == command.FamilyTestVMs) && !slices.Contains(session.Capabilities(), ownerServicesCapability) {
		return errors.New("owner service routing unavailable; update Subyard on the owner host")
	}
	if prepared.Definition.Family == command.FamilyAccess {
		if done, err := prepared.prepareRemoteAccess(ctx, session); done || err != nil {
			return err
		}
	}
	if err = session.RequireOperationSteps(); err != nil {
		return err
	}
	planContext, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if request.Verb == "status" {
		status, err := ownerIntegrationStatus(planContext, session, prepared.Loaded.Context, cli.ensureOperationID(), request.ID)
		if err != nil {
			return err
		}
		prepared.displayOnly = func() { cli.printIntegrationStatus(status, request.JSON) }
		return nil
	}
	if prepared.Definition.Family == command.FamilyService || prepared.Definition.Family == command.FamilyTestVMs {
		if cli.serviceExpectedOwner == "" {
			return errors.New("selected service owner identity is unavailable")
		}
		prepared.Arguments = append(slices.Clone(prepared.Arguments), "--expect-owner", cli.serviceExpectedOwner)
	}
	params := struct {
		Command    string   `json:"command"`
		Arguments  []string `json:"arguments"`
		Exact      bool     `json:"exact"`
		StepSchema int      `json:"stepSchema"`
	}{prepared.Definition.Name, withoutCommandConsent(prepared.Arguments), true, 1}
	exact, err := session.Plan(planContext, cli.ensureOperationID(), params)
	if err != nil {
		return err
	}
	if err := appoperation.ValidateOwnerPlan(exact, cli.ensureOperationID(), prepared.Definition.Name); err != nil {
		return err
	}
	prepared.Plan = exact.Plan
	prepared.ownerPlan = true
	prepared.executeNoOp = true // Even no-op plans recheck owner live preconditions.
	prepared.preview = func() {
		for _, step := range exact.Plan.Consequences {
			fmt.Fprintln(cli.options.Stdout, "  "+step)
		}
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		response, err := session.Execute(ctx, exact)
		if family := prepared.Definition.Family; (family == command.FamilyInit || family == command.FamilyProvision) && (err != nil || response.Result.Status != "ok") {
			cli.errorf("the owner keeps the output of a failed run; to list the runs, run: %s -Y %s logs --runs", cli.options.Program, prepared.Loaded.Context.YardName)
		}
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if response.Result.Status == "ok" && prepared.Project != nil {
			if err := cli.owners().Invalidate(prepared.Loaded); err != nil {
				return response.Result, fmt.Errorf("owner operation completed, but inventory invalidation failed: %w", err)
			}
			if prepared.Definition.Name == "remove" {
				if err := prepared.Project.Store.Delete(ctx, prepared.Project.Record.ProjectID); err != nil && !errors.Is(err, state.ErrNotFound) {
					return response.Result, fmt.Errorf("owner removal completed, but controller index cleanup failed: %w", err)
				}
				if err := cli.owners().CleanupObsoleteProjectState(ctx, prepared.Loaded, prepared.Project.Record.ProjectID); err != nil {
					return response.Result, fmt.Errorf("owner removal completed, but controller cache cleanup failed: %w", err)
				}
			}
		}
		return response.Result, nil
	}
	return nil
}
