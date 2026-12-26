package cli

import (
	"context"
	"errors"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"io"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

func (cli *CLI) runSelectionSourceRepair(ctx context.Context, yard string, arguments []string, yes bool) int {
	request, err := parseConfigAliasRepair(arguments)
	if err != nil || len(request.Choices) != 1 || !settings.SelectionSetting(request.Choices[0].Name) {
		cli.errorf("config reduce-selection requires one optional selection, explicit --scope and --local [--check]")
		return 2
	}
	request.Selection = true
	if err := cli.settingsService().CheckPersistentSelection(); err != nil {
		cli.errorf("%v", err)
		return 2
	}
	return cli.runConfigSourceRepair(ctx, yard, request, yes)
}

// A failed optional hook must not lock its selection in forever. This edits only
// desired selection; the original sealed owner separately authorizes recovery.
func (cli *CLI) runActivationSelectionRepair(ctx context.Context, yard string, family command.Family, arguments []string, yes bool, outcome releasetransition.Outcome, inspection *releasetransition.Inspection) (bool, int) {
	request := configSourceRepairRequest{RepairRequest: settings.RepairRequest{Scope: config.ScopeYard, Selection: true},
		local: true, yes: yes || grammar.ConsentToken(arguments)}
	switch family {
	case command.FamilyConfig:
		arguments = grammar.ConfigVerbs(arguments)
		if len(arguments) == 0 || arguments[0] != "set" {
			return false, 0
		}
		write, err := parseConfigAuthoringRequest("set", arguments[1:], yes)
		if err != nil || write.Git || !settings.SelectionSetting(write.Name) {
			return false, 0
		}
		request.Scope, request.yes = write.Scope, write.AssumeYes
		request.Choices = []settings.Choice{{Name: write.Name, Value: write.Value}}
	case command.FamilyIntegration, command.FamilyProfile:
		verb, id := "", ""
		if family == command.FamilyIntegration {
			parsed, err := grammar.ParseIntegration(arguments)
			if err != nil {
				return false, 0
			}
			verb, id = parsed.Verb, parsed.ID
		} else {
			parsed, err := grammar.ParseProfile(arguments)
			if err != nil {
				return false, 0
			}
			if parsed.Scope != "yard" || parsed.Git {
				return false, 0
			}
			verb, id = parsed.Verb, parsed.ID
		}
		if verb != "disable" {
			return false, 0
		}
		loaded, err := cli.settingsService().LoadSources(yard)
		if err != nil {
			cli.errorf("selection source repair: configuration is unavailable or invalid")
			return true, 1
		}
		name, selected := "CODING_TOOL_INTEGRATIONS", slices.DeleteFunc(slices.Clone(loaded.Integrations.Requested), func(value string) bool { return value == id })
		if family == command.FamilyProfile {
			var removal config.PersistentAssignment
			definitions, loadErr := profile.Load(cli.options.RepositoryRoot)
			if loadErr == nil {
				removal = loaded.ProfileRemovalAssignment(id)
				name, selected = removal.Name, strings.Fields(removal.Value)
			}
			if loadErr == nil && !loaded.Catalog.RetiredProfile(id) && !slices.ContainsFunc(definitions, func(d profile.Definition) bool { return d.Name == id }) {
				loadErr = errors.New("unknown environment profile")
			}
			if loadErr != nil {
				cli.errorf("selection source repair: profile selection is unavailable")
				return true, 1
			}
		} else if !loaded.Catalog.RetiredIntegration(id) {
			if _, err := config.ResolveIntegrationSelection(loaded.Environment, []string{id}); err != nil {
				cli.errorf("selection source repair: %v", err)
				return true, 2
			}
		}
		if family == command.FamilyIntegration {
			selection, err := config.ResolveIntegrationSelection(loaded.Environment, selected)
			if err != nil || len(selection.DependencyReasons[id]) != 0 {
				cli.errorf("cannot disable %s: disable its dependents explicitly first", id)
				return true, 2
			}
		}
		request.Choices = []settings.Choice{{Name: name, Value: strings.Join(selected, " ")}}
	default:
		return false, 0
	}
	if err := cli.settingsService().CheckPersistentSelection(); err != nil {
		cli.errorf("%v", err)
		return true, 2
	}
	if handled, code := cli.runCompletedSelectionAuthoring(ctx, yard, request, outcome, inspection); handled {
		return true, code
	}

	return true, cli.runConfigSourceRepair(ctx, yard, request, yes)
}

// A completed transition may leave desired source drift. Admit only explicit
// local scalar authoring; this never grants activation or historical recovery.
func (cli *CLI) runCompletedConfigScalarAuthoring(ctx context.Context, yard string, arguments []string, yes bool, outcome releasetransition.Outcome, inspection *releasetransition.Inspection) (bool, int) {
	arguments = grammar.ConfigVerbs(arguments)
	if len(arguments) == 0 || !slices.Contains([]string{"set", "unset"}, arguments[0]) {
		return false, 0
	}
	request, err := parseConfigAuthoringRequest(arguments[0], arguments[1:], yes)
	if err != nil || request.Storage != "--local" || settings.SelectionSetting(request.Name) {
		return false, 0
	}
	definition, err := cli.catalog.ValidateSettingName(request.Scope, request.Name, false)
	if err != nil || definition.Kind != config.SettingScalar || definition.Sensitive {
		return false, 0
	}
	if request.Action == "set" {
		if err := cli.catalog.ValidateSetting(request.Scope, request.Name, request.Value, false); err != nil {
			return false, 0
		}
	}
	return cli.runCompletedScalarAuthoring(ctx, yard, request, nil, outcome, inspection)
}

// Completed selection authoring additionally requires an effective reduction.
func (cli *CLI) runCompletedSelectionAuthoring(ctx context.Context, yard string, selection configSourceRepairRequest, outcome releasetransition.Outcome, inspection *releasetransition.Inspection) (bool, int) {
	choice := selection.Choices[0]
	request := settings.Request{Action: "set", Name: choice.Name, Value: choice.Value, Scope: selection.Scope, AssumeYes: selection.yes}
	return cli.runCompletedScalarAuthoring(ctx, yard, request, &selection, outcome, inspection)
}

func (cli *CLI) runCompletedScalarAuthoring(ctx context.Context, yard string, request settings.Request, selection *configSourceRepairRequest, outcome releasetransition.Outcome, inspection *releasetransition.Inspection) (bool, int) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return false, 0
	}
	// Integration provisioning or services can drift while config files remain
	// current. A source-only reduction does not apply either kind of drift.
	pendingSelection := selection != nil && inspection != nil && cli.pendingIntegrationConfigurationGate(inspection.Outcome, inspection) && appoperation.StateDigest(inspection.Outcome) == appoperation.StateDigest(outcome)
	var permit *configApplyRepairPermit
	facts := ""
	if pendingSelection {
		facts = appoperation.StateDigest(inspection)
	} else {
		permit, err = cli.prepareActivationRepair(ctx, yard, true, outcome, activationRepairMode{})
	}
	if !pendingSelection && (err != nil || permit == nil) {
		// The source-only fallback independently requires an interrupted journal.
		return false, 0
	}
	if permit != nil {
		facts = permit.factsFingerprint
	}
	fail := func(err error) (bool, int) { cli.errorf("config %s: %v", request.Action, err); return true, 1 }
	runtime := cli.native().SourceInspector(cli.options.RepositoryRoot, cli.options.Stderr)
	defer runtime.Close()
	configDir, tooling, err := runtime.InspectSourceTooling(ctx, options.RuntimeRoot, cli.options.RepositoryRoot)
	if err != nil {
		return fail(err)
	}
	proof, err := cli.inspectConfigSourceAdmission(ctx, runtime)
	if err != nil {
		return fail(err)
	}
	if pendingSelection && (proof.Metadata.Journal == nil || !configApplyRepairJournalMatches(*proof.Metadata.Journal, outcome)) {
		return fail(errors.New("selection reduction requires matching completed release history"))
	}
	guard := func() error {
		if pendingSelection {
			freshOutcome, fresh, err := cli.inspectMutationGateInspection(ctx, yard)
			if err != nil || !cli.pendingIntegrationConfigurationGate(freshOutcome, fresh) || appoperation.StateDigest(fresh) != facts {
				return domain.ErrPlanStale
			}
		}
		dir, binding, err := runtime.InspectSourceTooling(ctx, options.RuntimeRoot, cli.options.RepositoryRoot)
		if err != nil || dir != configDir || binding != tooling {
			return domain.ErrPlanStale
		}
		after, err := cli.inspectConfigSourceAdmission(ctx, runtime)
		if err != nil || after.Binding != proof.Binding {
			return domain.ErrPlanStale
		}
		return nil
	}
	loaded, err := cli.settingsService().LoadSources(yard)
	if err != nil {
		return fail(err)
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return fail(errors.New("source authoring requires the local source owner"))
	}
	request.SourceBinding, request.SourceGuard = appoperation.StateDigest([]string{proof.Binding, tooling, facts}), guard
	arguments := []string{request.Action, request.Name}
	if request.Action == "set" {
		arguments = append(arguments, request.Value)
	}
	arguments = append(arguments, "--scope", string(request.Scope), "--local")
	code := cli.runPreparedConfigMutation(ctx, loaded, arguments, request.AssumeYes, func(prepared *preparedCommand) error {
		if selection != nil {
			path, err := settings.ScalarPath(loaded, request.Scope)
			if err != nil {
				return err
			}
			baseline, err := settings.ReadTarget(path)
			if err != nil {
				return err
			}
			if _, err := cli.settingsService().SelectionContent(yard, path, baseline.Content, selection.RepairRequest); err != nil {
				return err
			}
		}
		if err := prepared.prepareConfigScalarRequest(ctx, request.Action, request); err != nil {
			return err
		}
		execute := prepared.execute
		prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
			var unlock func()
			var err error
			if pendingSelection {
				store, storeErr := releasetransition.NewPOSIXV2Store(options.ConfigHome)
				if storeErr != nil {
					return domain.AdapterResult{}, storeErr
				}
				unlock, err = store.Lock()
				if err == nil {
					err = guard()
				}
				if err != nil && unlock != nil {
					unlock()
					unlock = nil
				}
			} else {
				unlock, err = cli.lockConfigApplyRepair(ctx, permit)
			}
			if err != nil {
				return domain.AdapterResult{}, domain.ErrPlanStale
			}
			defer unlock()
			return execute(ctx, orchestrator, output)
		}
		return nil
	})
	return true, code
}
