package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasegate"
)

// Internal activation and protected authoring already own their native capture;
// they do not discover a new public command in the active child registry.
func nativeConfigCommandDefinition() command.Definition {
	return command.Definition{Name: "config", Family: command.FamilyConfig, Remote: command.RemoteLocal,
		Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Summary: "Manage configuration"}
}

// Protected drafts and sensitive scalar values stay on the dedicated local
// authoring path. Exact planning never ingests their payloads through RPC.
func configExactInvocation(loaded config.Loaded, arguments []string) bool {
	arguments = grammar.ConfigVerbs(arguments)
	if len(arguments) == 0 || grammar.HelpRequested(arguments) {
		return false
	}
	switch arguments[0] {
	case "apply":
		ok, _ := configApplyInvocation(arguments)
		return ok
	case "set", "unset":
		requests, err := parseConfigAuthoringRequests(arguments[0], arguments[1:], false)
		if err != nil {
			return false
		}
		for _, request := range requests {
			definition, err := settings.AuthoringDefinition(loaded.Catalog, arguments[0], request.Scope, request.Name, false)
			if err != nil || definition.Kind != config.SettingScalar || definition.Sensitive {
				return false
			}
		}
		return true
	case "sync":
		_, check, _ := grammar.ConfigSync(arguments)
		if check || (len(arguments) > 1 && (arguments[1] == "status" || arguments[1] == "path" || arguments[1] == "help")) {
			return false
		}
		return true
	default:
		return false
	}
}

func (prepared *preparedCommand) prepareConfig(ctx context.Context, _ *setup.Draft) error {
	arguments := grammar.ConfigVerbs(prepared.Arguments)
	if len(arguments) != 0 && arguments[0] == "reduce-selection" {
		return fmt.Errorf("%w: activation source reduction is owner-local CLI only; preview config reduce-selection with --check, then inspect a fresh sealed-owner migrate plan", settings.ErrUsage)
	}
	if !configExactInvocation(prepared.Loaded, arguments) {
		return fmt.Errorf("%w: configuration invocation requires its dedicated transport", settings.ErrUsage)
	}
	switch arguments[0] {
	case "set", "unset":
		return prepared.prepareConfigScalar(ctx, arguments[0], arguments[1:])
	case "apply":
		_, allLocal := configApplyInvocation(arguments)
		targets, err := prepared.CLI.settingsService().LocalTargets(prepared.Loaded, allLocal)
		if allLocal {
			targets, err = prepared.CLI.skipInvalidYards(targets, err, prepared.Loaded, true)
		}
		if err != nil {
			return err
		}
		// Apply materializes; it writes no desired configuration. The other
		// yards of --all-local are optional actions: one that needs repair or
		// has pending findings is skipped and reported.
		subject := releasegate.Subject{Declared: true, Member: releasegate.MemberConfig}
		for _, target := range targets {
			subject.Acts = append(subject.Acts, releasegate.YardAction{Yard: target.Name, Optional: true})
		}
		prepared.setGateSubject(subject)
		targets = prepared.gateSkipped(targets, true)
		execution, err := prepared.CLI.settingsService().PrepareApply(ctx, targets, func() ([]settings.Target, error) {
			refreshed, err := prepared.CLI.settingsService().RefreshTargets(prepared.Loaded, allLocal)
			if allLocal {
				refreshed, err = prepared.CLI.skipInvalidYards(refreshed, err, prepared.Loaded, false)
			}
			return prepared.gateSkipped(refreshed, false), err
		})
		if err != nil {
			return err
		}
		prepared.attachConfigApply(execution)
		return nil
	default:
		return prepared.prepareConfigSync(ctx, arguments[1:])
	}
}

func (prepared *preparedCommand) prepareConfigScalar(ctx context.Context, action string, arguments []string, protected ...bool) error {
	requests, err := parseConfigAuthoringRequests(action, arguments, false)
	if err != nil {
		return settings.Usage(err)
	}
	defer prepared.setGateSubject(configAuthoringSubject(prepared.Loaded.Context.YardName, requests))
	if len(requests) > 1 {
		if !requests[0].Git {
			return prepared.attachConfigEdit(prepared.CLI.settingsService().PlanBatch(ctx, prepared.Loaded, requests))
		}
		if err := prepared.CLI.settingsService().GitScalarsRefusal(prepared.Loaded, requests); err != nil {
			return settings.Usage(err)
		}
		return prepared.prepareConfigPush(ctx, settings.PushRequest{Message: settings.GitAuthoringMessage(requests), Authoring: requests})
	}
	return prepared.prepareConfigScalarRequest(ctx, action, requests[0], protected...)
}

// prepareConfigScalarRequest plans one scalar write; protected allows a sensitive value.
func (prepared *preparedCommand) prepareConfigScalarRequest(ctx context.Context, action string, request settings.Request, protected ...bool) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	if err := cli.settingsService().CheckScalar(loaded, action, request, len(protected) != 0 && protected[0]); err != nil {
		return err
	}
	if request.Git {
		return prepared.prepareConfigPush(ctx, settings.PushRequest{Message: settings.GitAuthoringMessage([]settings.Request{request}), Authoring: []settings.Request{request}})
	}
	return prepared.attachConfigEdit(cli.settingsService().PlanScalar(ctx, loaded, action, request))
}

func (prepared *preparedCommand) attachConfigEdit(plan *settings.EditPlan, err error) error {
	if err != nil {
		return err
	}
	prepared.closeResource = plan.Close
	prepared.exactState = plan.State
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return plan.Action, domain.ActionDelta{Changed: plan.Changed, Consequences: []string{plan.Step.Consequence}}, nil
	}
	prepared.stepsComplete = true
	prepared.steps = plan.Steps
	prepared.executeNoOp = true
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		if err := plan.Execute(ctx, output); err != nil {
			return domain.AdapterResult{}, err
		}
		return configPreparedResult(prepared), nil
	}
	return nil
}

func configPreparedResult(prepared *preparedCommand) domain.AdapterResult {
	return domain.AdapterResult{Schema: 1, OperationID: prepared.Plan.OperationID, Status: "ok"}
}

func (prepared *preparedCommand) attachConfigApply(execution *settings.ApplyPlan) {
	cli := prepared.CLI
	prepared.exactState = appoperation.StateDigest(execution.Approved)
	consequences := domain.OperationStepConsequences(execution.Steps())
	for _, assessment := range execution.Approved {
		if assessment.Refusal != nil {
			consequences = append(consequences, "leave local yard "+assessment.Target.Name+" unchanged: "+assessment.Refusal.Error())
		}
	}
	if len(consequences) == 0 {
		consequences = []string{"no running local yards have materialized configuration drift"}
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return "config.apply", domain.ActionDelta{Changed: execution.Changed(), Consequences: consequences}, nil
	}
	prepared.stepsComplete = true
	prepared.steps = execution.Steps
	prepared.executeNoOp = true

	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		execution.InProcess = prepared.repairing
		if err := cli.settingsService().Apply(ctx, execution, prepared.Plan.Steps, output); err != nil {
			return domain.AdapterResult{}, err
		}
		return configPreparedResult(prepared), nil
	}
}

// Protected drafts are captured on the dedicated owner-local authoring path.
// Only their public metadata joins the same consent and execution boundary.
func (cli *CLI) runPreparedConfigMutation(ctx context.Context, loaded config.Loaded, arguments []string, assumeYes bool, capture func(*preparedCommand) error) int {
	definition := nativeConfigCommandDefinition()
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: cli, Definition: definition, Loaded: loaded, Arguments: arguments}
	prepared.policy = commandPolicy(definition, loaded.Context, arguments, nil)
	defer prepared.Close()
	if err := capture(prepared); err != nil {
		return cli.reportPreparationError(definition, err)
	}
	if err := prepared.preparePlan(ctx); err != nil {
		return cli.reportPreparationError(definition, err)
	}
	return cli.runPreparedCommand(ctx, prepared, assumeYes || cli.env["ASSUME_YES"] == "1")
}
