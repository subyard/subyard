package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/hosts"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/rpc"
)

func (cli *CLI) reportPreparationError(definition command.Definition, err error) int {
	var commandUsage domain.UsageError
	usageFailure := errors.As(err, &commandUsage)
	if !usageFailure && definition.Family == command.FamilyTestVMs && cli.serviceSelection != nil && cli.argvJSON {
		record := cli.serviceSelection.Record
		return cli.reportServiceError(true, &ownerservice.ResolutionError{Code: "service_unavailable", Owner: record.Owner, Service: record.Service, Pool: record.Pool, Candidates: []ownerservice.Public{record.Public}})
	}
	behavior := coreBehavior(definition.Family)
	code := 1
	prefix := "prepare " + definition.Name
	var failure *appoperation.PreparationError
	if errors.As(err, &failure) {
		switch failure.Phase {
		case "prepare":
			code = behavior.prepareExit
			if definition.Family == command.FamilyUpdate {
				prefix = "update"
			}
		case "assessment":
			prefix += " action"
		case "plan":
			prefix = "plan " + definition.Name
		}
	}
	if errors.Is(err, domain.ErrPlanStale) {
		code = 1
	}
	if usageFailure || errors.Is(err, errNetworkUsage) || errors.Is(err, hosts.ErrUsage) || errors.Is(err, settings.ErrUsage) {
		code = 2
	}
	// Only configuration validation and usage causes go through the renderer.
	var authoring settings.AuthoringFailure
	var usage settings.UsageError
	var prospective settings.ProspectiveError
	if !errors.As(err, &prospective) {
		if errors.As(err, &authoring) {
			cli.reportConfigRefusal(prefix, authoring.Home, authoring.Cause)
			return code
		}
		if errors.As(err, &usage) {
			home, _ := config.ResolveConfigHome(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), cli.env)
			cli.reportConfigRefusal(prefix, home, usage.Cause)
			return code
		}
	}
	cli.errorf("%s: %v", prefix, err)
	if definition.Family == command.FamilyConfig {
		cli.reportConfigNext(err)
	}
	return code
}

func preparationRPCError(definition command.Definition, err error) error {
	var usage domain.UsageError
	if errors.As(err, &usage) {
		return operationRPCError(rpc.CodeInvalidParams, err)
	}

	if errors.Is(err, errNetworkUsage) || errors.Is(err, hosts.ErrUsage) || errors.Is(err, settings.ErrUsage) {
		return operationRPCError(rpc.CodeInvalidParams, err)
	}
	code := rpc.CodePlanFailed
	var failure *appoperation.PreparationError
	if errors.As(err, &failure) {
		switch failure.Phase {
		case "prepare":
			code = coreBehavior(definition.Family).prepareRPCCode
		}
	}
	return operationRPCError(code, err)
}

func (cli *CLI) runPreparedCommand(ctx context.Context, prepared *preparedCommand, assumeYes bool) int {
	if prepared.displayOnly != nil {
		prepared.displayOnly()
		if prepared.displayErr != nil {
			cli.errorf("%s: %v", prepared.Definition.Name, prepared.displayErr)
			return 1
		}
		return 0
	}
	if len(prepared.Plan.Steps) != 0 {
		cli.printOperationSteps(prepared.Plan)
		// Steps replace the init preview, and --yes shows no consequences.
		if prepared.initExecution != nil {
			prepared.initExecution.PrintIntegrationWarnings(cli.options.Stdout)
		}
	} else if prepared.preview != nil {
		prepared.preview()
	}

	if prepared.readiness != nil {
		prepared.readiness()
	}
	if prepared.pendingInit != nil {
		cli.printPendingInit(*prepared.pendingInit)
	}
	assumeYes = assumeYes || grammar.AssumeYes(prepared.Arguments) || cli.env["ASSUME_YES"] == "1"
	if prepared.release != nil && (assumeYes || prepared.Plan.Confirmation == domain.ConfirmationNever || prepared.Plan.Confirmed) {
		cli.printUpdateAgentCleanup(prepared.release)
	}
	orchestrator := cli.operationOrchestrator(prepared.Plan.OperationID, prepared.Loaded, nil, &prepared.Definition)
	if prompt, ok := orchestrator.Prompt.(streamPrompt); ok && prepared.release != nil && prepared.release.prepared.Action == "update.activate" {
		prompt.omitConsequences = cli.redundantReleaseConsequences(prepared.Plan)
		orchestrator.Prompt = prompt
	}
	plan, err := prepared.Confirm(ctx, orchestrator, assumeYes)
	if err != nil && prepared.Definition.Family == command.FamilyInit && !cli.releaseTransitionChild {
		status, code := confirmationSetupOutcome(err)
		// Only a failed confirmation has causes; a declined or interrupted one is complete.
		var cause error
		if status == "failure" {
			cause = err
		}
		cli.recordSetupTerminal(prepared.Plan.OperationID, prepared.Loaded.Context.YardName, "confirmation", status, code, cause)
	}
	if err != nil {
		switch {
		case errors.Is(err, application.ErrDeclined):
			if prepared.Definition.Family == command.FamilyUpdate {
				if historyErr := cli.recordUpdateTerminal(
					ctx, prepared.Arguments, prepared.Plan.OperationID,
					"confirmation", "declined", "operator_declined", prepared.release,
				); historyErr != nil {
					cli.errorf("update history: %v", historyErr)
				}
			}
			cli.errorf("operation declined")
		case prepared.Definition.Family == command.FamilyUpdate &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
			cli.recordInterruptedUpdateConfirmation(ctx, prepared)
			cli.errorf("plan %s: %v", prepared.Definition.Name, err)
		case prepared.Definition.Family == command.FamilyUpdate && cli.releaseRepairTarget != "" && errors.Is(err, domain.ErrConfirmationRequired):
			if historyErr := cli.recordUpdateTerminal(
				ctx, prepared.Arguments, prepared.Plan.OperationID,
				"confirmation", "declined", "confirmation_required", prepared.release,
			); historyErr != nil {
				cli.errorf("update history: %v", historyErr)
			}
			cli.errorf("plan %s: %v", prepared.Definition.Name, err)
		default:
			cli.errorf("plan %s: %v", prepared.Definition.Name, err)
		}
		return 1
	}
	if plan.Target == domain.TargetRemoteOwner {
		finish, err := prepared.consume(ctx)
		if err != nil {
			cli.errorf("%s: %v", prepared.Definition.Name, err)
			return 1
		}
		defer finish()
		release, err := cli.projects().BeginMutation(ctx, prepared.Project)
		if err != nil {
			cli.errorf("prepare remote %s: %v", prepared.Definition.Name, err)
			return 1
		}
		defer release()
		arguments := slices.Clone(prepared.Arguments)
		if prepared.remoteArguments != nil {
			arguments, err = prepared.remoteArguments(arguments)
			if err != nil {
				cli.errorf("prepare remote %s: %v", prepared.Definition.Name, err)
				return 1
			}
		}
		if !grammar.AssumeYes(arguments) {
			arguments = append([]string{"--yes"}, arguments...)
		}
		return cli.forwardRemote(ctx, prepared.Loaded.Context, prepared.Definition.Name, arguments)
	}
	result, err := prepared.Execute(ctx, orchestrator, cli.options.Stdout)
	if _, ok := err.(*activationRepairRequiredError); ok && cli.releaseRepairTarget == "" {
		cli.printUpdateResult(prepared.release, false)
		if closeErr := prepared.Close(); closeErr != nil {
			cli.errorf("close completed update: %v", closeErr)
			return 1
		}
		code := cli.runActivationRepair(ctx, prepared.release, assumeYes)
		if prepared.release.updatePathHop() != nil {
			// A repair that exits successfully verified the hop's readiness.
			return cli.finishUpdatePathHop(ctx, prepared.release, prepared.Arguments, assumeYes, code == 0, code)
		}
		return code
	}
	if prepared.release != nil {
		// A separate history/admission failure is not the eligible repair-only
		// boundary and retains ordinary failure presentation.
		if _, pending := err.(*activationRepairRequiredError); !pending {
			prepared.release.repairPending = false
		}
		cli.printUpdateResult(prepared.release, err == nil && result.Status == "ok")
	}
	if err != nil {
		var commitErr *appoperation.CommitError
		var hookFailure *application.ProjectHookFailure
		if errors.As(err, &commitErr) {
			cli.errorf("commit %s: %v", prepared.Definition.Name, err)
		} else if prepared.Definition.Family == command.FamilyInit && errors.As(err, &hookFailure) {
			message, _ := hookFailure.ActivationDiagnostic()
			cli.errorf("%s: %v; %s", prepared.Definition.Name, err, message)
		} else {
			cli.errorf("%s: %v", prepared.Definition.Name, err)
		}
		if ctx.Err() != nil && prepared.release.updatePathHop() == nil {
			cli.errorf("%s was interrupted and its work has stopped; to continue, run: %s", prepared.Definition.Name,
				strings.Join(append([]string{cli.options.Program}, yardArguments(prepared.Loaded.Context.YardName,
					append([]string{prepared.Definition.Name}, prepared.Arguments...)...)...), " "))
		}
		cli.reportUpdatePathStop(prepared.release)
		return 1
	}
	if result.Status != "ok" {
		cli.errorf("%s adapter returned %s (%s)", prepared.Definition.Name, result.Status, result.ErrorCode)
		cli.reportUpdatePathStop(prepared.release)
		return 1
	}
	if prepared.printResult != nil {
		prepared.printResult(result)
	}
	if prepared.pendingInit != nil {
		if err := prepared.Close(); err != nil {
			cli.errorf("close completed %s: %v", prepared.Definition.Name, err)
			return 1
		}
		if code := cli.runPostRepairInit(ctx, *prepared.pendingInit, assumeYes); code != 0 {
			return code
		}
	}
	if prepared.release.updatePathHop() != nil {
		// The last hop's update offers pending profile provisioning.
		if closeErr := prepared.Close(); closeErr != nil {
			cli.errorf("close completed %s: %v", prepared.Definition.Name, closeErr)
			cli.reportUpdatePathStop(prepared.release)
			return 1
		}
		return cli.finishUpdatePathHop(ctx, prepared.release, prepared.Arguments, assumeYes, prepared.release.hopReady(), 0)
	}
	if followup := prepared.profileFollowup; followup != nil &&
		(followup.prepared.Action == "update.activate" || followup.prepared.Action == "migrate.apply") {
		// Release locks belong to the completed operation; a follow-up
		// provision is a separate operation with its own plan.
		if closeErr := prepared.Close(); closeErr != nil {
			cli.errorf("close completed %s: %v", prepared.Definition.Name, closeErr)
			return 1
		}
		cli.offerPendingProfileProvision(ctx, followup, assumeYes)
	}
	return 0
}

func (cli *CLI) recordInterruptedUpdateConfirmation(ctx context.Context, prepared *preparedCommand) {
	if historyErr := cli.recordUpdateTerminal(
		ctx, prepared.Arguments, prepared.Plan.OperationID,
		"confirmation", "interrupted", "context_cancelled", prepared.release,
	); historyErr != nil {
		cli.errorf("update history: %v", historyErr)
	}
}

func (cli *CLI) printOperationSteps(plan domain.OperationPlan) {
	fmt.Fprintf(cli.options.Stdout, "Operation plan: %s\n", plan.OperationID)
	for _, step := range plan.Steps {
		// A statement has nothing to do or to verify.
		if step.Decision == domain.StepSkip && step.Observed == step.Desired && step.Verify == "none" {
			fmt.Fprintf(cli.options.Stdout, "  [%s] %s: %s: %s\n", step.Decision, step.ID, step.Target, step.Observed)
			continue
		}
		fmt.Fprintf(cli.options.Stdout, "  [%s] %s: %s\n    observed: %s\n    desired: %s\n", step.Decision, step.ID, step.Target, step.Observed, step.Desired)
		for _, guard := range step.Preconditions {
			fmt.Fprintf(cli.options.Stdout, "    guard: %s\n", guard)
		}
		fmt.Fprintf(cli.options.Stdout, "    verify: %s\n", step.Verify)
	}
}
