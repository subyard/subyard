package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

var errConfigUsage = errors.New("invalid config invocation")

// configPublicRefusal is a fixed CLI config refusal naming only validated settings.
type configPublicRefusal string

func (refusal configPublicRefusal) Error() string                  { return string(refusal) }
func (refusal configPublicRefusal) PublicConfigDiagnostic() string { return string(refusal) }

// configUsageError marks an invalid invocation and keeps its cause typed for rendering.
type configUsageError struct{ cause error }

func (err configUsageError) Error() string    { return errConfigUsage.Error() + ": " + err.cause.Error() }
func (err configUsageError) Unwrap() error    { return err.cause }
func (configUsageError) Is(target error) bool { return target == errConfigUsage }
func configUsage(cause error) error           { return configUsageError{cause} }
func configUsageText(text string) error       { return configUsageError{configPublicRefusal(text)} }

// configAuthoringFailure routes a configuration validation refusal through
// config.Diagnose. Other preparation failures keep their own fixed diagnostics.
type configAuthoringFailure struct {
	home  string
	cause error
}

func (err configAuthoringFailure) Error() string { return err.cause.Error() }
func (err configAuthoringFailure) Unwrap() error { return err.cause }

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
			definition, err := configAuthoringDefinition(loaded.Catalog, arguments[0], request.Scope, request.Name, false)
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

func (prepared *preparedCommand) prepareConfig(ctx context.Context, _ *initBootstrap) error {
	arguments := grammar.ConfigVerbs(prepared.Arguments)
	if len(arguments) != 0 && arguments[0] == "reduce-selection" {
		return fmt.Errorf("%w: activation source reduction is owner-local CLI only; preview config reduce-selection with --check, then inspect a fresh sealed-owner migrate plan", errConfigUsage)
	}
	if !configExactInvocation(prepared.Loaded, arguments) {
		return fmt.Errorf("%w: configuration invocation requires its dedicated transport", errConfigUsage)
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
		return configUsage(err)
	}
	defer prepared.setGateSubject(configAuthoringSubject(prepared.Loaded.Context.YardName, requests))
	if len(requests) > 1 {
		if !requests[0].Git {
			return prepared.prepareLocalConfigBatch(ctx, requests)
		}
		if err := prepared.CLI.configGitScalarsRefusal(prepared.Loaded, requests); err != nil {
			return configUsage(err)
		}
		return prepared.prepareConfigPush(ctx, settings.PushRequest{Message: settings.GitAuthoringMessage(requests), Authoring: requests})
	}
	return prepared.prepareConfigScalarRequest(ctx, action, requests[0], protected...)
}

func (prepared *preparedCommand) prepareConfigScalarRequest(ctx context.Context, action string, request settings.Request, protected ...bool) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	definition, err := configAuthoringDefinition(loaded.Catalog, action, request.Scope, request.Name, false)
	if err != nil || definition.Kind != config.SettingScalar || (definition.Sensitive && (len(protected) == 0 || !protected[0])) {
		return configUsageText("only non-sensitive scalar settings support exact authoring")
	}
	if !request.Git {
		if err := config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
			return configAuthoringFailure{loaded.Context.Paths.ConfigHome, err}
		}
	}
	// The same collector as the plain authoring path reports every refusal.
	if err := configScalarAuthoringRefusal(loaded, definition, request); err != nil {
		return configUsage(err)
	}
	if request.Git {
		return prepared.prepareConfigPush(ctx, settings.PushRequest{Message: settings.GitAuthoringMessage([]settings.Request{request}), Authoring: []settings.Request{request}})
	}
	path, err := configScalarAuthoringPath(loaded, request.Scope)
	if err != nil {
		return configUsage(err)
	}
	baseline, err := settings.ReadTarget(path)
	if err != nil {
		return err
	}
	var value *string
	if action == "set" {
		value = &request.Value
	}
	candidate, err := cli.catalog.EditPersistentAssignmentContent(path, baseline.Content, request.Name, value)
	if err != nil {
		return err
	}
	desired := config.PersistentFileSnapshot{Exists: baseline.Exists || action == "set", Content: candidate}
	prospectiveRequest := request
	if request.SourceGuard != nil && selectionSetting(request.Name) {
		prospectiveRequest.Action = "selection-repair"
	}
	prospective, err := cli.prepareConfigProspective(loaded, prospectiveRequest, path, desired)
	if err != nil {
		return err
	}
	prepared.closeResource = func() error { prospective.close(); return nil }
	changed := !sameConfigAuthoringSnapshot(baseline, desired)
	if changed {
		protected, err := readConfigPersistentSnapshot(loaded.Context.Paths.ConfigHome, path)
		if err != nil {
			return err
		}
		if protected.Identity != baseline.Identity || !sameConfigAuthoringSnapshot(protected, baseline) {
			return domain.ErrPlanStale
		}
	}
	if changed {
		if err := cli.settingsService().CheckResourceChange(ctx, loaded, request); err != nil {
			return err
		}
	}
	return prepared.attachLocalConfigScalars(ctx, []settings.Request{request}, prospective, baseline, desired, func(guard func() error) error {
		return config.WriteLocalScalarFileIfUnchanged(loaded.Context.Paths.ConfigHome, path, baseline, candidate, guard)
	})
}

func (prepared *preparedCommand) attachLocalConfigScalars(ctx context.Context, requests []settings.Request, prospective *configProspective, baseline, desired config.PersistentFileSnapshot, write func(func() error) error) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	request := requests[0]
	action, path := request.Action, prospective.path
	storageRoot := loaded.Context.Paths.ConfigHome
	changed := !sameConfigAuthoringSnapshot(baseline, desired)
	names := make([]string, 0, len(requests))
	for _, request := range requests {
		names = append(names, request.Name)
	}
	settingNames := strings.Join(names, ", ")
	var err error
	var captures []integrationSettingsCapture
	if changed && slices.ContainsFunc(requests, func(assignment settings.Request) bool {
		return loaded.Catalog.IntegrationInitSetting(assignment.Name)
	}) {
		// Config-only and cold installations have no installed release contract.
		// Preserve their offline authoring without contacting a guest daemon.
		options, available, readErr := cli.mutationGateReleaseOptions()
		if readErr != nil {
			return readErr
		}
		if available {
			store, readErr := releasetransition.NewPOSIXV2Store(options.ConfigHome)
			if readErr != nil {
				return readErr
			}
			snapshot, readErr := store.ReadCurrentJournal()
			if readErr != nil {
				return readErr
			}
			if snapshot.Exists {
				journal, readErr := releasetransition.ParseJournal(snapshot.Payload)
				if readErr != nil {
					return readErr
				}
				if journal.Checkpoint == releasetransition.JournalComplete {
					captures, err = cli.prepareIntegrationSettingsCaptures(ctx, loaded, prospective, requests...)
					if err != nil {
						return err
					}
				}
			}
		}
	}
	var captureBindings []string
	for _, capture := range captures {
		if capture.prepared != nil {
			captureBindings = append(captureBindings, capture.loaded.Context.YardName+":"+capture.prepared.Binding())
		}
	}
	target := string(request.Scope) + " setting " + settingNames
	if len(requests) > 1 {
		target = string(request.Scope) + " settings " + settingNames
	}
	step := domain.OperationStep{ID: "config." + action, Target: target,
		Observed: "fingerprint:" + appoperation.StateDigest(baseline), Desired: "fingerprint:" + appoperation.StateDigest(desired),
		Decision: domain.StepSkip, Preconditions: []string{"persistent setting scope, permissions and ownership are valid", "the authored target matches the captured baseline or desired content"},
		Verify: "read the persistent target and compare the approved content fingerprint", Consequence: action + " " + settingNames + " in persistent " + string(request.Scope) + " settings"}
	if changed {
		step.Decision = domain.StepApply
		step.Consequence = cli.settingsService().WithEffect(step.Consequence, loaded, requests)
	}
	if len(requests) == 1 {
		prepared.exactState = appoperation.StateDigest(struct {
			Action, Name, Value, Scope, Path string
			Before, Desired                  config.PersistentFileSnapshot
			Dependencies, Semantics, Source  string
			Captures                         []string
		}{action, request.Name, request.Value, string(request.Scope), path, baseline, desired, prospective.binding, prospective.semantics, request.SourceBinding, captureBindings})
	} else {
		prepared.exactState = appoperation.StateDigest(struct {
			Action, Scope, Path             string
			Names                           []string
			Before, Desired                 config.PersistentFileSnapshot
			Dependencies, Semantics, Source string
			Captures                        []string
		}{action, string(request.Scope), path, names, baseline, desired, prospective.binding, prospective.semantics, request.SourceBinding, captureBindings})
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return domain.ActionID("config." + action), domain.ActionDelta{Changed: changed, Consequences: []string{step.Consequence}}, nil
	}
	prepared.stepsComplete = true
	prepared.steps = func() []domain.OperationStep {
		var steps []domain.OperationStep
		configStep := step
		for _, capture := range captures {
			if capture.prepared == nil {
				continue
			}
			id := "config.applied-settings." + capture.loaded.Context.YardName
			steps = append(steps, domain.OperationStep{ID: id, Target: capture.loaded.Context.YardName, Observed: "verified legacy integration configuration", Desired: "protected applied settings baseline", Decision: domain.StepApply, Preconditions: []string{"native installation and source fingerprints match the approved observation"}, Verify: "compare-and-swap the protected inventory baseline", Consequence: "preserve verified applied integration settings before authoring desired configuration"})
			configStep.DependsOn = append(configStep.DependsOn, id)
		}
		return append(steps, configStep)
	}
	prepared.executeNoOp = true
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		unlock := func() {}
		if request.Scope == config.ScopeYard {
			var err error
			unlock, err = lockIntegrationYard(ctx, loaded)
			if err != nil {
				return domain.AdapterResult{}, err
			}
		}
		defer unlock()
		unlockCaptures, err := lockIntegrationSettingsCaptures(ctx, loaded, request.Scope == config.ScopeYard, captures)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		defer unlockCaptures()
		if err := config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
			return domain.AdapterResult{}, err
		}
		current, err := settings.ReadTarget(path)
		if changed {
			current, err = readConfigPersistentSnapshot(storageRoot, path)
		}
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if err := prospective.check(); err != nil {
			return domain.AdapterResult{}, err
		}
		if request.SourceGuard != nil {
			if err := request.SourceGuard(); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		if sameConfigAuthoringSnapshot(current, desired) {
			if !changed && current.Identity != baseline.Identity {
				return domain.AdapterResult{}, domain.ErrPlanStale
			}
			if err := prospective.verify(); err != nil {
				return domain.AdapterResult{}, err
			}
			fmt.Fprintf(output, "config %s: already current\n", action)
			return configPreparedResult(prepared), nil
		}
		if !changed || !sameConfigAuthoringSnapshot(current, baseline) {
			return domain.AdapterResult{}, fmt.Errorf("%w: persistent configuration changed after confirmation", domain.ErrPlanStale)
		}
		if err := cli.settingsService().CheckResourceChanges(ctx, loaded, requests); err != nil {
			return domain.AdapterResult{}, err
		}
		if len(requests) == 1 && request.Scope == config.ScopeYard && request.Name == "YARD_TEMPLATE" {
			if err := config.ValidateYardTemplateIntegrations(loaded, request.Value); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		guard := func() error {
			if err := prospective.checkLocked(true); err != nil {
				return err
			}
			// The source guard runs native inspections that read this configuration
			// root, so it ran above; its caller holds the release update lock until
			// this write returns.
			for _, capture := range captures {
				if capture.prepared != nil {
					if err := capture.prepared.Apply(ctx); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := write(guard); err != nil {
			if errors.Is(err, config.ErrPersistentTargetStale) {
				return domain.AdapterResult{}, fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
			}
			return domain.AdapterResult{}, err
		}
		for _, capture := range captures {
			if capture.identityChanged {
				if err := cli.publishAppliedIdentityHint(ctx, capture.loaded); err != nil {
					return domain.AdapterResult{}, err
				}
			}
		}

		current, err = readConfigPersistentSnapshot(storageRoot, path)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if !sameConfigAuthoringSnapshot(current, desired) {
			return domain.AdapterResult{}, errors.New("persistent configuration verification failed")
		}
		if err := prospective.verify(); err != nil {
			return domain.AdapterResult{}, err
		}
		fmt.Fprintf(output, "config %s: updated %s\n", action, path)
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

func (prepared *preparedCommand) attachConfigFileDraft(request settings.Request, path string, baseline config.PersistentFileSnapshot, content []byte) error {
	loaded := prepared.Loaded
	prepared.setGateSubject(configAuthoringSubject(loaded.Context.YardName, []settings.Request{request}))
	desired := config.PersistentFileSnapshot{Exists: true, Content: slices.Clone(content)}
	prospective, err := prepared.CLI.prepareConfigProspective(loaded, request, path, desired)
	if err != nil {
		return err
	}
	prepared.closeResource = func() error { prospective.close(); return nil }
	changed := !sameConfigAuthoringSnapshot(baseline, desired)
	if changed {
		protected, err := readConfigPersistentSnapshot(loaded.Context.Paths.ConfigHome, path)
		if err != nil {
			return err
		}
		if protected.Identity != baseline.Identity || !sameConfigAuthoringSnapshot(protected, baseline) {
			return domain.ErrPlanStale
		}
	}
	step := domain.OperationStep{ID: "config." + request.Action, Target: string(request.Scope) + " file setting " + request.Name,
		Observed: "fingerprint:" + appoperation.StateDigest(baseline), Desired: "fingerprint:" + appoperation.StateDigest(desired), Decision: domain.StepSkip,
		Preconditions: []string{"the retained owner-local draft is validated", "persistent setting scope, permissions, ownership and captured target remain valid"},
		Verify:        "read persistent file and compare its approved draft fingerprint", Consequence: fmt.Sprintf("replace persistent %s file setting %s", request.Scope, request.Name)}
	if changed {
		step.Decision = domain.StepApply
	}
	prepared.exactState = appoperation.StateDigest(struct {
		Path, Action, Name, Scope string
		Before, Desired           config.PersistentFileSnapshot
		Dependencies, Semantics   string
	}{path, request.Action, request.Name, string(request.Scope), baseline, desired, prospective.binding, prospective.semantics})
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return domain.ActionID("config." + request.Action), domain.ActionDelta{Changed: changed, Consequences: []string{step.Consequence}}, nil
	}
	prepared.stepsComplete = true
	prepared.steps = func() []domain.OperationStep { return []domain.OperationStep{step} }
	prepared.executeNoOp = true
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		unlock := func() {}
		if request.Scope == config.ScopeYard {
			var err error
			unlock, err = lockIntegrationYard(ctx, loaded)
			if err != nil {
				return domain.AdapterResult{}, err
			}
		}
		defer unlock()
		if err := config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
			return domain.AdapterResult{}, err
		}
		current, err := settings.ReadTarget(path)
		if changed {
			current, err = readConfigPersistentSnapshot(loaded.Context.Paths.ConfigHome, path)
		}
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if err := prospective.check(); err != nil {
			return domain.AdapterResult{}, err
		}
		if sameConfigAuthoringSnapshot(current, desired) {
			if !changed && current.Identity != baseline.Identity {
				return domain.AdapterResult{}, domain.ErrPlanStale
			}
			if err := prospective.verify(); err != nil {
				return domain.AdapterResult{}, err
			}
			fmt.Fprintf(output, "config %s: already current\n", request.Action)
			return configPreparedResult(prepared), nil
		}
		if !changed || !sameConfigAuthoringSnapshot(current, baseline) {
			return domain.AdapterResult{}, fmt.Errorf("%w: persistent configuration changed after confirmation", domain.ErrPlanStale)
		}
		if err := config.WritePersistentFileIfUnchanged(loaded.Context.Paths.ConfigHome, path, baseline, desired.Content, func() error { return prospective.checkLocked(true) }); err != nil {
			if errors.Is(err, config.ErrPersistentTargetStale) {
				return domain.AdapterResult{}, fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
			}
			return domain.AdapterResult{}, err
		}
		current, err = readConfigPersistentSnapshot(loaded.Context.Paths.ConfigHome, path)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if !sameConfigAuthoringSnapshot(current, desired) {
			return domain.AdapterResult{}, errors.New("persistent file configuration verification failed")
		}
		if err := prospective.verify(); err != nil {
			return domain.AdapterResult{}, err
		}
		fmt.Fprintf(output, "config %s: updated %s\n", request.Action, path)
		return configPreparedResult(prepared), nil
	}
	return nil
}
