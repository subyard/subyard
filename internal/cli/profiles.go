package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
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

// ProfileServiceRuntime applies only the named profile's declared owner hook.
type ProfileServiceRuntime interface {
	ProfileServiceConverged(context.Context, string) (bool, error)
	ApplyProfileService(context.Context, string, []ports.TeardownArtifact) error
}

// profileSelectionRecorder records one converged profile in the guest's applied
// selection, so completed-release inspection observes what this operation applied.
type profileSelectionRecorder interface {
	RecordAppliedProfile(context.Context, string, bool) error
}

type profileServiceBinder interface {
	ProfileServiceBinding(context.Context, string) (string, error)
}

// profileServicePostApplyChecker verifies a scoped apply as the init post-apply check does.
type profileServicePostApplyChecker interface {
	ProfileServicePostApplyConverged(context.Context, string) (bool, error)
}

type profileServiceObserver interface {
	ProfileServiceObservation(context.Context, string) (ports.ReconcileStageObservation, error)
}

func (cli *CLI) profileRuntime(loaded config.Loaded) ProfileServiceRuntime {
	if cli.options.ProfileRuntime != nil {
		return cli.options.ProfileRuntime(loaded)
	}
	return cli.initPlatform(loaded, nil).(ProfileServiceRuntime)
}

func (cli *CLI) requireRunningProfileYard(ctx context.Context, loaded config.Loaded) error {
	_, err := cli.observeProfileYard(ctx, loaded)
	return err
}

func (cli *CLI) observeProfileYard(ctx context.Context, loaded config.Loaded) (ports.InstanceInfo, error) {
	incus, _ := cli.statusPorts()
	instance, err := incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil {
		return instance, fmt.Errorf("profile changes require an existing running yard: %w", err)
	}
	if !strings.EqualFold(instance.Status, "running") {
		return instance, fmt.Errorf("yard %q is %s; profile changes require a running yard (start it explicitly)", loaded.Context.YardName, instance.Status)
	}
	metadata := instance.LocalConfig
	if metadata == nil {
		metadata = instance.Config
	}
	if metadata["user.subyard.managed"] != "true" || metadata["user.subyard.initialized"] != "true" || !domain.YardMarkerOwned(metadata, "user.subyard.name", loaded.Context.YardName, yards.LocalID(loaded.Context)) {
		return instance, errors.New("profile changes require an initialized managed instance belonging to the selected yard")
	}
	return instance, nil
}

func profileYardBinding(instance ports.InstanceInfo) string {
	return appoperation.StateDigest(struct {
		Name, Project string
		Type          domain.YardKind
		UUID          string
	}{instance.Name, instance.Project, instance.Type, instance.Config["volatile.uuid"]})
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
	before, err := readInitSelectionSnapshot(loaded.Context.Paths.ConfigHome, path)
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

type profileStatus struct {
	Yard       string `json:"yard"`
	ID         string `json:"id"`
	Enabled    bool   `json:"enabled"`
	Configured bool   `json:"configured"`
	Runtime    string `json:"runtime"`
	Ready      bool   `json:"ready"`
	// Warnings are advisories of a converged profile, with its declared remediation.
	Warnings []string `json:"warnings,omitempty"`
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
	connection, connectionErr := cli.profileConnection(loaded, definition)
	if removed {
		connectionErr = errors.New("profile has been removed")
	}
	if request.Verb == "status" {
		status := profileStatus{Yard: loaded.Context.YardName, ID: request.ID, Enabled: definition.Selected(loaded.Context.YardName, loaded.Environment), Configured: connectionErr == nil, Runtime: "unavailable"}
		diagnostic := ""
		if !removed && cli.requireRunningProfileYard(ctx, loaded) == nil {
			runtime := cli.profileRuntime(loaded)
			var converged bool
			var err error
			if observer, ok := runtime.(profileServiceObserver); ok {
				var observation ports.ReconcileStageObservation
				observation, err = observer.ProfileServiceObservation(ctx, request.ID)
				converged = observation.Converged
				if !converged && profile.ValidServiceReadinessReason(observation.Reason) {
					diagnostic = observation.Reason
				}
				for _, advisory := range observation.Advisories {
					if hint, declared := definition.Advisories[advisory.Code]; converged && declared && advisory.Owner == request.ID {
						status.Warnings = append(status.Warnings, advisory.Code+": "+hint)
					}
				}
			} else {
				converged, err = runtime.ProfileServiceConverged(ctx, request.ID)
			}
			if err != nil {
				return err
			}
			status.Runtime = "pending"
			if converged {
				status.Runtime = "removed"
				if status.Enabled {
					status.Runtime = "ready"
				}
			}
			status.Ready = status.Enabled && status.Configured && converged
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
	for _, resolution := range loaded.Settings["ENVIRONMENT_PROFILES"].Resolutions {
		if resolution.Status == "effective" && resolution.Scope == "command" {
			return errors.New("remove the temporary ENVIRONMENT_PROFILES override before managing a profile")
		}
	}
	yardBinding := ""
	if request.Verb != "setup" && !removed {
		instance, err := cli.observeProfileYard(ctx, loaded)
		if err != nil {
			return err
		}
		yardBinding = profileYardBinding(instance)
	}
	if err := config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
		return err
	}
	inputs, err := cli.captureOwnerInputs(loaded, "", nil)
	if err != nil {
		return err
	}
	var artifacts []ports.TeardownArtifact
	if request.Verb == "disable" {
		artifacts = []ports.TeardownArtifact{}
		for _, managed := range definition.ManagedPaths {
			root := loaded.Context.Paths.DataHome
			if managed.Root == "operator" {
				root = loaded.Context.Paths.OperatorHome
			}
			path := filepath.Join(root, strings.ReplaceAll(managed.Path, "{yard}", loaded.Context.YardName))
			binding, err := teardownArtifactBinding(path)
			if err != nil {
				return err
			}
			artifacts = append(artifacts, ports.TeardownArtifact{Path: path, Binding: binding})
		}
	}
	scope := config.SettingScope(request.Scope)
	edit := config.ProfileEdit{Loaded: loaded}
	if request.Verb != "setup" {
		if edit, err = loaded.PlanProfileEdit(scope, request.Git, request.ID, request.Verb == "enable"); err != nil {
			return err
		}
	}
	selectionChanged, candidate := len(edit.Assignments) != 0, edit.Loaded
	if request.Verb == "enable" && !definition.Selected(candidate.Context.YardName, candidate.Environment) {
		return errors.New("profile is disabled by the yard's capability constraints")
	}
	path, err := configScalarAuthoringPath(loaded, scope)
	if err != nil {
		return err
	}
	before, err := readConfigAuthoringTarget(path)
	if err != nil {
		return err
	}
	var content []byte
	var push *preparedCommand
	pushState := ""
	if selectionChanged && request.Git {
		if push, err = prepared.prepareProfilePush(ctx, scope, edit); err != nil {
			return err
		}
		pushState = push.exactState
	} else if selectionChanged {
		if content, err = cli.catalog.EditPersistentAssignmentsContent(path, before.Content, edit.Assignments); err != nil {
			return err
		}
	}
	var setups *initProfileSet
	if prepared.input != nil {
		item, err := prepared.prepareProfileInput(ctx, definition, request.Fields, connectionErr == nil)
		if err != nil {
			return err
		}
		setups = &initProfileSet{root: cli.options.RepositoryRoot, definitions: definitions, items: []*initProfileSetup{item}}
		prepared.ownConsequences = true // They name every host that can read the credential.
	} else if request.Fields != nil {
		return domain.UsageError{Cause: fmt.Errorf("--field is for programs, over yard rpc --protected-input; run yard profile setup %s in a terminal", request.ID)}
	} else if request.Verb != "disable" && definition.Setup != nil && prepared.interactiveSetup {
		item, err := cli.prepareInitProfile(ctx, &initExecution{loaded: candidate}, prepared.Arguments, definition)
		if err != nil {
			return err
		}
		if item != nil {
			setups = &initProfileSet{root: cli.options.RepositoryRoot, definitions: definitions, items: []*initProfileSetup{item}}
		}
	}
	if request.Verb != "disable" && connectionErr != nil && setups == nil {
		return fmt.Errorf("profile connection is unavailable; run yard -Y %s profile setup %s interactively on the owner host", loaded.Context.YardName, request.ID)
	}
	stage := application.ReconcileStage{ID: ports.ReconcileStageKeys, Label: "Initialize the encrypted credential ledger and sync timer"}
	reconciler := application.Reconciler{Stages: []application.ReconcileStage{stage}, Runner: cli.initPlatform(candidate, nil), Reporter: initReporter{output: cli.options.Stderr}}
	var keysPlan application.ReconcilePlan
	if setups != nil && setups.items[0].key != nil && prepared.input == nil {
		keysPlan, err = reconciler.Plan(ctx)
		if err != nil {
			return err
		}
	}
	var runtime ProfileServiceRuntime
	converged := true
	if request.Verb != "setup" && !removed {
		runtime = cli.profileRuntime(candidate)
		converged, err = runtime.ProfileServiceConverged(ctx, request.ID)
		if err != nil {
			return err
		}
	}
	runtimeBinding := ""
	if binder, ok := runtime.(profileServiceBinder); ok {
		runtimeBinding, err = binder.ProfileServiceBinding(ctx, request.ID)
		if err != nil {
			return err
		}
	}
	consequences := setups.consequences()
	if keysPlan.Pending() != 0 {
		consequences = append(consequences, stage.Label)
	}
	if selectionChanged {
		consequences = append(consequences, "save "+describeProfileEdit(edit)+" at "+request.Scope+" scope for yard "+loaded.Context.YardName)
	}
	if !converged {
		consequences = append(consequences, request.Verb+" profile "+request.ID+" in yard "+loaded.Context.YardName)
	}
	changed := selectionChanged || !converged || setups != nil
	action := domain.ActionID("profile.reconcile")
	if request.Verb == "setup" {
		action = "profile.setup"
	}
	prepared.exactState = appoperation.StateDigest(struct {
		Inputs, Connection, Setup, Yard, Runtime, Push, Edits string
		Selection                                             config.PersistentFileSnapshot
		Keys                                                  application.ReconcilePlan
		Artifacts                                             []ports.TeardownArtifact
	}{inputs.binding(), connection, (&initExecution{profileSetup: setups}).stateBinding(), yardBinding, runtimeBinding, pushState, describeProfileEdit(edit), before, keysPlan, artifacts})
	prepared.stepsComplete, prepared.executeNoOp = true, true
	prepared.steps = func() []domain.OperationStep {
		var steps []domain.OperationStep
		add := func(id, target, desired, verify string, apply bool) {
			decision, observed := domain.StepSkip, desired
			if apply {
				decision, observed = domain.StepApply, "pending"
			}
			step := domain.OperationStep{ID: id, Target: target, Observed: observed, Desired: desired, Decision: decision, Preconditions: []string{"captured owner inputs and profile declaration are unchanged"}, Verify: verify, Consequence: desired}
			if len(steps) != 0 {
				step.DependsOn = []string{steps[len(steps)-1].ID}
			}
			steps = append(steps, step)
		}
		if len(keysPlan.Steps) != 0 {
			add("profile.keys", loaded.Context.Paths.ConfigHome, stage.Label, "verify credential owner initialization", keysPlan.Pending() != 0)
		}
		if setups != nil {
			add("profile.setup", loaded.Context.Paths.ConfigHome, "protected connection for "+request.ID, "validate protected consumer connection", true)
		}
		if request.Verb != "setup" {
			if push != nil {
				for _, step := range push.Plan.Steps {
					if len(step.DependsOn) == 0 && len(steps) != 0 {
						step.DependsOn = []string{steps[len(steps)-1].ID}
					}
					steps = append(steps, step)
				}
			} else {
				add("profile.selection", path, firstNonempty(describeProfileEdit(edit), "profile "+request.ID+" selection"), "read effective yard profile selection", selectionChanged)
			}
			if edit.List && selectionChanged && loaded.Context.YardName == "default" {
				steps[len(steps)-1].Desired += "; it stays a full list that hides the shared and host profile settings (profile list shows how to drop it)"
			}
			if !removed {
				add("profile.runtime", loaded.Context.IncusProject+"/"+loaded.Context.YardInstanceName+":"+request.ID, "profile "+request.Verb+" converged", "selected profile owner hook --check", !converged)
			}
		} else if setups == nil {
			add("profile.setup", loaded.Context.Paths.ConfigHome, "protected connection for "+request.ID, "validate protected consumer connection", false)
		}
		return steps
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return action, domain.ActionDelta{Changed: changed, Consequences: consequences}, nil
	}
	check := func(ctx context.Context) error {
		if err := inputs.check(ctx, cli); err != nil {
			return err
		}
		if err := setups.check(); err != nil {
			return err
		}
		for _, artifact := range artifacts {
			binding, err := teardownArtifactBinding(artifact.Path)
			if err != nil {
				return err
			}
			if binding != artifact.Binding {
				return fmt.Errorf("%w: profile artifact changed", domain.ErrPlanStale)
			}
		}
		if request.Verb != "setup" && !removed {
			instance, err := cli.observeProfileYard(ctx, loaded)
			if err != nil {
				return err
			}
			if profileYardBinding(instance) != yardBinding {
				return fmt.Errorf("%w: yard instance identity changed", domain.ErrPlanStale)
			}
		}
		if connectionErr == nil {
			fresh, err := cli.profileConnection(loaded, definition)
			if err != nil || fresh != connection {
				return fmt.Errorf("%w: profile connection changed", domain.ErrPlanStale)
			}
		}
		if len(keysPlan.Steps) != 0 {
			if err := reconciler.CheckApproved(ctx, keysPlan); err != nil {
				return err
			}
		}
		if binder, ok := runtime.(profileServiceBinder); ok {
			fresh, err := binder.ProfileServiceBinding(ctx, request.ID)
			if err != nil {
				return err
			}
			if fresh != runtimeBinding {
				return fmt.Errorf("%w: profile runtime assessment changed", domain.ErrPlanStale)
			}
		}
		if runtime != nil && converged {
			ready, err := runtime.ProfileServiceConverged(ctx, request.ID)
			if err != nil {
				return err
			}
			if !ready {
				return fmt.Errorf("%w: profile runtime now requires work", domain.ErrPlanStale)
			}
		}
		return nil
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		result := domain.AdapterResult{Schema: 1, OperationID: prepared.Plan.OperationID, Status: "ok"}
		unlock, err := lockIntegrationYard(ctx, loaded)
		if err != nil {
			return result, err
		}
		defer func() { unlock() }()
		if err := check(ctx); err != nil {
			return result, err
		}
		var whys []string
		if platform, ok := reconciler.Runner.(rootStager); ok && keysPlan.Pending() != 0 {
			whys = append(whys, platform.StageRoot(ctx, stage.ID))
		}
		if runtime != nil && !converged {
			whys = append(whys, profileServiceRoot(ctx, runtime, request.ID, request.Verb == "disable"))
		}
		if err := cli.askBeforeHostWork(ctx, output, "profile "+request.Verb+" "+request.ID, whys...); err != nil {
			return result, err
		}
		initialize := func(ctx context.Context) error { return reconciler.Apply(ctx, keysPlan) }
		if prepared.input != nil {
			initialize = func(context.Context) error { return nil } // The plan required the ledger.
		}
		if err := setups.applyWith(ctx, output, initialize); err != nil {
			if errors.Is(err, credentialruntime.ErrValueRejected) {
				err = &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
			}
			return result, err
		}
		if request.Verb != "disable" {
			if _, err := cli.profileConnection(candidate, definition); err != nil {
				return result, fmt.Errorf("verify profile connection: %w", err)
			}
		}
		if push != nil {
			// The configuration push takes this lock itself.
			unlock()
			unlock = func() {}
			push.Plan.OperationID = prepared.Plan.OperationID
			if _, err := push.execute(ctx, nil, io.Discard); err != nil {
				return result, err
			}
			relock, err := lockIntegrationYard(ctx, loaded)
			if err != nil {
				return result, fmt.Errorf("profile selection saved in Git; runtime remains pending, retry profile %s %s: %w", request.Verb, request.ID, err)
			}
			unlock = relock
			if err := cli.checkProfileCandidate(candidate); err != nil {
				return result, err
			}
		} else if selectionChanged {
			if err := config.WritePersistentFileIfUnchanged(loaded.Context.Paths.ConfigHome, path, before, content); err != nil {
				return result, err
			}
		}
		if runtime != nil && !converged {
			if err := runtime.ApplyProfileService(ctx, request.ID, artifacts); err != nil {
				return result, fmt.Errorf("profile selection saved; runtime remains pending, retry profile %s %s: %w", request.Verb, request.ID, err)
			}
		}
		if runtime != nil {
			verify := runtime.ProfileServiceConverged
			if checker, ok := runtime.(profileServicePostApplyChecker); ok {
				verify = checker.ProfileServicePostApplyConverged
			}
			ready, err := verify(ctx, request.ID)
			if err != nil {
				return result, err
			}
			if !ready {
				return result, errors.New("profile runtime did not converge; desired selection retained for retry")
			}
			if recorder, ok := runtime.(profileSelectionRecorder); ok {
				if err := recorder.RecordAppliedProfile(ctx, request.ID, request.Verb == "enable"); err != nil {
					return result, fmt.Errorf("profile runtime converged; record applied selection, retry profile %s %s: %w", request.Verb, request.ID, err)
				}
			}
		}
		return result, cli.checkProfileCandidate(candidate)
	}
	return nil
}

// checkProfileCandidate verifies that the saved settings load as planned.
func (cli *CLI) checkProfileCandidate(candidate config.Loaded) error {
	fresh, err := config.Load(config.LoadOptions{Catalog: &cli.catalog, RepositoryRoot: cli.options.RepositoryRoot,
		OperatorHome: candidate.Context.Paths.OperatorHome, YardName: candidate.Context.YardName, Environment: cli.baseEnv})
	if err != nil {
		return err
	}
	if integrationConfigurationFingerprint(fresh) != integrationConfigurationFingerprint(candidate) {
		return fmt.Errorf("%w: profile configuration changed during apply; inspect status and retry", domain.ErrPlanStale)
	}
	return nil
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
func (prepared *preparedCommand) prepareProfilePush(ctx context.Context, scope config.SettingScope, edit config.ProfileEdit) (*preparedCommand, error) {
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
	return push, nil
}

func describeProfileEdit(edit config.ProfileEdit) string {
	var changes []string
	for _, assignment := range edit.Assignments {
		changes = append(changes, assignment.Name+"=["+assignment.Value+"]")
	}
	return strings.Join(changes, ", ")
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
