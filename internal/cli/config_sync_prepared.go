package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasegate"
)

func (prepared *preparedCommand) attachConfigSync(execution *settings.SyncPlan) {
	cli, loaded := prepared.CLI, prepared.Loaded
	prepared.closeResource = execution.Close
	prepared.setGateSubject(configSyncPlanSubject(execution))
	prepared.exactState = appoperation.StateDigest(struct {
		Native string
		Steps  []domain.OperationStep
	}{execution.Approved.Digest, execution.Steps()})
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return execution.Action, domain.ActionDelta{Changed: execution.Changed(), Consequences: domain.OperationStepConsequences(execution.Steps())}, nil
	}
	prepared.stepsComplete = true
	prepared.steps = execution.Steps
	prepared.executeNoOp = true
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		applied, before, err := cli.settingsService().Sync(ctx, execution, loaded, prepared.Plan.Steps, output)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		cli.withOutput(output).writeConfigSyncFollowups(loaded, applied, len(execution.Yards()) != 0, before)
		return configPreparedResult(prepared), nil
	}
}

func (prepared *preparedCommand) prepareConfigSync(ctx context.Context, arguments []string) error {
	if len(arguments) > 0 {
		switch arguments[0] {
		case "pull":
			return prepared.prepareConfigPull(ctx, arguments[1:])
		case "push":
			request, err := parseConfigSyncPushOptions(arguments[1:])
			if err != nil {
				return fmt.Errorf("%w: %v", settings.ErrUsage, err)
			}
			return prepared.prepareConfigPush(ctx, request)
		case "connect":
			return prepared.prepareConfigConnect(ctx, arguments[1:])
		}
	}
	loaded := prepared.Loaded
	source, adopt, materialize := "", false, false
	for _, argument := range arguments {
		switch argument {
		case "--adopt":
			adopt = true
		case "--apply":
			materialize = true
		case "-y", "--yes":
		default:
			if strings.HasPrefix(argument, "-") || source != "" {
				return fmt.Errorf("%w: invalid config sync arguments", settings.ErrUsage)
			}
			source = argument
		}
	}
	if source == "" {
		record, exists, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: no configuration source is registered", settings.ErrUsage)
		}
		source = record.Checkout
	}
	execution, err := prepared.CLI.settingsService().PlanSync(ctx, loaded, source, adopt, materialize)
	if err != nil {
		return err
	}
	prepared.attachConfigSync(execution)
	return nil
}

func (prepared *preparedCommand) prepareConfigPull(ctx context.Context, arguments []string) error {
	materialize, setAside := false, false
	for _, argument := range arguments {
		if argument == "--apply" {
			materialize = true
			continue
		}
		if argument == "--set-aside" {
			setAside = true
			continue
		}
		if argument != "-y" && argument != "--yes" {
			return fmt.Errorf("%w: invalid config sync pull option", settings.ErrUsage)
		}
	}
	execution, err := prepared.CLI.settingsService().PlanPull(ctx, prepared.Loaded, setAside, materialize)
	if err != nil {
		return err
	}
	prepared.attachConfigSync(execution)
	return nil
}

func (prepared *preparedCommand) prepareConfigPush(ctx context.Context, request settings.PushRequest) error {
	execution, err := prepared.CLI.settingsService().PlanPush(ctx, prepared.Loaded, request)
	if err != nil {
		return err
	}
	prepared.attachConfigSync(execution)
	if len(request.Authoring) != 0 {
		prepared.setGateSubject(configAuthoringSubject(prepared.Loaded.Context.YardName, request.Authoring))
	}
	return nil
}

// configSyncPlanSubject is what a sync writes: the yards its plan changes, and every
// yard for a change it cannot place in one yard or a write to Git. Its
// consumer refreshes act on their yards.
func configSyncPlanSubject(execution *settings.SyncPlan) releasegate.Subject {
	paths := make([]string, 0, len(execution.Approved.Changes))
	for _, change := range execution.Approved.Changes {
		paths = append(paths, change.Path)
	}
	subject := configSyncSubject(paths, execution.Yards())
	if execution.Action == "config.sync.push" {
		subject.Scope, subject.Named = releasegate.ScopeEvery, nil
	}
	return subject
}

func (prepared *preparedCommand) prepareConfigConnect(ctx context.Context, arguments []string) error {
	request, err := prepared.CLI.parseConfigSourceConnect(arguments)
	if err != nil {
		return fmt.Errorf("%w: %v", settings.ErrUsage, err)
	}
	execution, err := prepared.CLI.settingsService().PlanConnect(ctx, prepared.Loaded, request)
	if err != nil {
		return err
	}
	prepared.attachConfigSync(execution)
	return nil
}
