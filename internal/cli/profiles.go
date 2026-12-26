package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/safefs"
)

func (cli *CLI) profileRuntime(loaded config.Loaded) profiles.Runtime {
	if cli.options.ProfileRuntime != nil {
		return cli.options.ProfileRuntime(loaded)
	}
	return cli.initPlatform(loaded, nil).(profiles.Runtime)
}

// Validate an existing connection without printing its contents. The binding
// detects rotation while an operation waits for confirmation.
func (cli *CLI) profileConnection(loaded config.Loaded, definition profile.Definition) (string, error) {
	schema := definition.Setup
	if schema == nil {
		return "not-required", nil
	}
	runtime, err := cli.credentialRuntime(loaded)
	if err != nil {
		return "", err
	}
	key, err := runtime.ConsumerPath(schema.Consumer, schema.Zone)
	if err != nil {
		return "", err
	}
	path := filepath.Join(loaded.Context.Paths.ConfigHome, schema.ConfigFile)
	_ = safefs.RepairPath(path, 0o077)
	before, err := config.ReadOptionalFileSnapshot(loaded.Context.Paths.ConfigHome, path)
	if err != nil {
		return "", err
	}
	var values map[string]any
	if before.Exists {
		if before.Identity.Mode&0o077 != 0 {
			return "", errors.New("profile settings are unprotected")
		}
		values, err = schema.Decode(before.Content)
		if err != nil {
			return "", errors.New("profile settings are invalid")
		}
		if override, _ := values[schema.KeyOverrideField].(string); override != "" {
			key = override
		}
	} else if !schema.SyncFields {
		return "", errors.New("profile settings are missing")
	}
	if err := runtime.ValidateConsumerFile(schema.Consumer, schema.Zone, key); err != nil {
		return "", err
	}
	if schema.SyncFields {
		fields, err := runtime.ConsumerSettings(schema.Consumer, schema.Zone, key)
		if err != nil || fields == nil && (values == nil || values["use_credential_settings"] == true) {
			return "", errors.New("complete synchronized profile connection is missing")
		}
		if fields != nil && values != nil && values["use_credential_settings"] != true {
			want, err := schema.SharedSettings(values)
			if err != nil || !reflect.DeepEqual(fields, want) {
				return "", errors.New("local profile settings conflict with the synchronized connection")
			}
		}
	}
	binding, err := runtime.ConsumerFileBinding(key)
	return appoperation.StateDigest(struct {
		Settings config.PersistentFileSnapshot
		Key      string
	}{before, binding}), err
}

func (prepared *preparedCommand) prepareProfile(ctx context.Context, _ *initBootstrap) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	request, err := grammar.ParseProfile(prepared.Arguments)
	if err != nil {
		return domain.UsageError{Cause: err}
	}
	prepared.setGateSubject(profileSubject(loaded.Context.YardName, request))
	if loaded.Context.AccessKind != domain.AccessLocal {
		return errors.New("profile commands require the owner host; setup uses a protected owner-local credential file")
	}
	if request.Verb == "list" {
		list, err := (&rpcHandler{cli: cli, loaded: loaded}).ownerQueries().ProfileList(ctx)
		if err != nil {
			return err
		}
		source, overridden, group := config.ComponentSelectionSource(loaded.Settings["ENVIRONMENT_PROFILES"])
		hiding, listRemoval := loaded.ProfileListRemoval()
		prepared.displayOnly = func() {
			if request.JSON {
				_ = json.NewEncoder(cli.options.Stdout).Encode(struct {
					ownerapi.ProfileList
					Source     config.SettingResolution   `json:"source"`
					Overridden []config.SettingResolution `json:"overridden"`
					// ListRemoval are the commands that drop a hiding list and keep its profiles.
					Levels      map[string][]config.ProfileStep `json:"levels"`
					ListRemoval []string                        `json:"list_removal,omitempty"`
				}{list, source, overridden, loaded.EnvironmentProfiles.Steps, listRemoval})
				return
			}
			fmt.Fprintf(cli.options.Stdout, "Yard: %s\nEnvironment profiles (%s, %s scope, %s:%d):\n", loaded.Context.YardName, group, source.Scope, source.Path, source.Line)
			for _, entry := range list.Profiles {
				fmt.Fprintf(cli.options.Stdout, "  %s: requested=%t effective=%t eligible=%t reason=%s; runtime=%s (%s)\n", entry.Name, entry.Requested, entry.Effective, entry.Eligible, entry.Reason, entry.Convergence, entry.Diagnostic)
				if steps := loaded.EnvironmentProfiles.Steps[entry.Name]; len(steps) != 0 {
					fmt.Fprintf(cli.options.Stdout, "    %s\n", describeProfileSteps(steps))
				}
				if entry.ProvisionPending() {
					fmt.Fprintf(cli.options.Stdout, "    provisioning required (run: %s provision %s)\n", cli.yardHint(loaded.Context), entry.Name)
				}
			}
			if len(listRemoval) != 0 {
				fmt.Fprintf(cli.options.Stdout, "  %s is a full list: it hides the default profiles and the lower settings levels, shared included.\n    A list of host scope also sets the other yards of this host.\n    to follow them again and keep every profile, run in this order:\n      %s\n", hiding.Source(), strings.Join(listRemoval, "\n      "))
			}
			for _, entry := range overridden {
				fmt.Fprintf(cli.options.Stdout, "  overridden: %s (%s scope, %s:%d)\n", entry.Status, entry.Scope, entry.Path, entry.Line)
			}
		}
		return nil
	}
	if request.Verb == "enable" && loaded.Catalog.RetiredProfile(request.ID) {
		return fmt.Errorf("profile %q was removed and cannot be enabled", request.ID)
	}
	definitions, err := profile.Load(cli.options.RepositoryRoot)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(definitions, func(d profile.Definition) bool { return d.Name == request.ID })
	removed := index < 0 && loaded.Catalog.RetiredProfile(request.ID)
	if index < 0 && !removed {
		return domain.UsageError{Cause: fmt.Errorf("profile %q does not declare a scoped owner service", request.ID)}
	}
	if (!removed && definitions[index].OwnerService == "") || (removed && request.Verb != "status" && request.Verb != "disable") {
		return fmt.Errorf("profile %q does not declare a scoped owner service; select it with provision %s, or add it to %s or %s with config set and run yard init",
			request.ID, request.ID, config.ProfileAddSetting, config.ProfileRemoveSetting)
	}
	definition := profile.Definition{Name: request.ID, Disabled: true}
	if !removed {
		definition = definitions[index]
	}
	if request.Verb == "status" {
		status, diagnostic, err := cli.profileService().ProfileStatus(ctx, loaded, definition, removed)
		if err != nil {
			return err
		}
		prepared.displayOnly = func() {
			if request.JSON {
				_ = json.NewEncoder(cli.options.Stdout).Encode(status)
				return
			}
			fmt.Fprintf(cli.options.Stdout, "yard: %s\nprofile: %s\nenabled: %t\nconfigured: %t\nruntime: %s\nready: %t\n", status.Yard, status.ID, status.Enabled, status.Configured, status.Runtime, status.Ready)
			if diagnostic != "" {
				fmt.Fprintf(cli.options.Stdout, "diagnostic: %s\n", diagnostic)
			}
			for _, warning := range status.Warnings {
				fmt.Fprintf(cli.options.Stdout, "warning: %s\n", warning)
			}
		}
		return nil
	}
	change, err := cli.profileService().PrepareChange(ctx, loaded, definition, profiles.ChangeRequest{Verb: request.Verb, Scope: config.SettingScope(request.Scope), Git: request.Git, Removed: removed})
	if err != nil {
		return err
	}
	inputs, err := cli.captureOwnerInputs(loaded, "", nil)
	if err != nil {
		return err
	}
	change.InputsBinding, change.CheckInputs = inputs.binding(), func(ctx context.Context) error { return inputs.check(ctx, cli) }
	if err := change.PlanSelection(); err != nil {
		return err
	}
	path, err := configScalarAuthoringPath(loaded, change.Scope)
	if err != nil {
		return err
	}
	before, err := readConfigAuthoringTarget(path)
	if err != nil {
		return err
	}
	if err := change.SaveIn(path, before); err != nil {
		return err
	}
	if change.Selects() && request.Git {
		if change.Push, err = prepared.prepareProfilePush(ctx, change.Scope, change.Edit); err != nil {
			return err
		}
	}
	setups, err := prepared.prepareProfileSetup(ctx, request, definitions, definition, change)
	if err != nil {
		return err
	}
	change.SetupBinding = (&initExecution{profileSetup: setups}).stateBinding()
	var keys ports.ReconcileStageRunner
	if setups != nil {
		change.Setup = scopedProfileSetup{setups}
		if setups.items[0].key != nil && prepared.input == nil {
			keys = cli.initPlatform(change.Edit.Loaded, nil)
			change.Keys = &application.Reconciler{Runner: keys, Reporter: initReporter{output: cli.options.Stderr},
				Stages: []application.ReconcileStage{{ID: ports.ReconcileStageKeys, Label: "Initialize the encrypted credential ledger and sync timer"}}}
		}
	}
	change.AuthorizeRoot = func(ctx context.Context, output io.Writer, keysPending, runtimePending bool) error {
		var whys []string
		if platform, ok := keys.(rootStager); ok && keysPending {
			whys = append(whys, platform.StageRoot(ctx, ports.ReconcileStageKeys))
		}
		if runtimePending {
			whys = append(whys, profileServiceRoot(ctx, change.Runtime, request.ID, request.Verb == "disable"))
		}
		return cli.askBeforeHostWork(ctx, output, "profile "+request.Verb+" "+request.ID, whys...)
	}
	if err := change.Plan(ctx); err != nil {
		return err
	}
	prepared.exactState = change.StateBinding()
	prepared.stepsComplete, prepared.executeNoOp = true, true
	prepared.steps = change.Steps
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		action, delta := change.ActionPlan()
		return action, delta, nil
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		return domain.AdapterResult{Schema: 1, OperationID: prepared.Plan.OperationID, Status: "ok"}, change.Apply(ctx, output, prepared.Plan.OperationID)
	}
	return nil
}

// prepareProfileSetup plans the connection that the command asks for; nil
// without one.
func (prepared *preparedCommand) prepareProfileSetup(ctx context.Context, request grammar.Profile, definitions []profile.Definition, definition profile.Definition, change *profiles.Change) (*initProfileSet, error) {
	var item *initProfileSetup
	var err error
	switch {
	case prepared.input != nil:
		item, err = prepared.prepareProfileInput(ctx, definition, request.Fields, change.Connected)
		prepared.ownConsequences = err == nil // They name every host that can read the credential.
	case request.Fields != nil:
		return nil, domain.UsageError{Cause: fmt.Errorf("--field is for programs, over yard rpc --protected-input; run yard profile setup %s in a terminal", request.ID)}
	case request.Verb != "disable" && definition.Setup != nil && prepared.interactiveSetup:
		item, err = prepared.CLI.prepareInitProfile(ctx, &initExecution{loaded: change.Edit.Loaded}, prepared.Arguments, definition)
	}
	if err != nil || item == nil {
		return nil, err
	}
	return &initProfileSet{root: prepared.CLI.options.RepositoryRoot, definitions: definitions, items: []*initProfileSetup{item}}, nil
}

// scopedProfileSetup is the init setup of one profile as its own change.
type scopedProfileSetup struct{ set *initProfileSet }

func (setup scopedProfileSetup) Consequences() []string { return setup.set.consequences() }
func (setup scopedProfileSetup) Check() error           { return setup.set.check() }
func (setup scopedProfileSetup) Apply(ctx context.Context, output io.Writer, initialize func(context.Context) error) error {
	err := setup.set.applyWith(ctx, output, initialize)
	if errors.Is(err, domain.ErrValueRejected) {
		err = &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
	}
	return err
}

// profileSubject keeps a local yard edit a repair by its verb. An edit of a
// wider level or of Git is configuration authoring, which reaches every yard.
func profileSubject(yard string, request grammar.Profile) releasegate.Subject {
	subject := releasegate.VerbSubject(request.Verb, releasegate.MemberProfileDisable)
	if request.Git || request.Scope != string(config.ScopeYard) {
		subject.Scope = configAuthoringSubject(yard, []configAuthoringRequest{{git: request.Git, scope: config.SettingScope(request.Scope)}}).Scope
		subject.Unfit = fmt.Errorf("profile %s outside the yard's local settings is not a repair", request.Verb)
	}
	return subject
}

// prepareProfilePush plans the edit as Git authoring that the profile command executes.
func (prepared *preparedCommand) prepareProfilePush(ctx context.Context, scope config.SettingScope, edit config.ProfileEdit) (*profiles.Push, error) {
	requests := make([]configAuthoringRequest, 0, len(edit.Assignments))
	for _, assignment := range edit.Assignments {
		action := "set"
		if assignment.Unset {
			action = "unset"
		}
		requests = append(requests, configAuthoringRequest{action: action, name: assignment.Name, value: assignment.Value, scope: scope, git: true, storage: "--git"})
	}
	push := &preparedCommand{CLI: prepared.CLI, Loaded: prepared.Loaded}
	if err := push.prepareConfigPush(ctx, configSyncPushOptions{message: configGitAuthoringMessage(requests), authoring: requests}); err != nil {
		if push.closeResource != nil {
			err = errors.Join(err, push.closeResource())
		}
		return nil, err
	}
	prepared.closeResource = push.closeResource
	push.Plan.Steps = domain.CloneOperationSteps(push.steps())
	return &profiles.Push{StateBinding: push.exactState, Steps: push.Plan.Steps, Save: func(ctx context.Context, operationID string) error {
		push.Plan.OperationID = operationID
		_, err := push.execute(ctx, nil, io.Discard)
		return err
	}}, nil
}

// describeProfileSteps names the deciding level first, then what it overrides.
func describeProfileSteps(steps []config.ProfileStep) string {
	describe := func(step config.ProfileStep) string {
		verb := map[config.ProfileAction]string{config.ProfileAdded: "added by ", config.ProfileRemoved: "removed by ",
			config.ProfileListed: "listed in ", config.ProfileExcluded: "not in "}[step.Action]
		return verb + step.Source()
	}
	text := describe(steps[len(steps)-1])
	for index := len(steps) - 2; index >= 0; index-- {
		text += "; overrides: " + describe(steps[index])
	}
	return text
}
