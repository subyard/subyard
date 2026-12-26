package profiles

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// Runtime applies only the named profile's declared owner hook. It may also
// implement the optional interfaces below.
type Runtime interface {
	ProfileServiceConverged(context.Context, string) (bool, error)
	ApplyProfileService(context.Context, string, []ports.TeardownArtifact) error
}

// SelectionRecorder records one converged profile in the guest's applied
// selection, so completed-release inspection observes what this operation applied.
type SelectionRecorder interface {
	RecordAppliedProfile(context.Context, string, bool) error
}

type runtimeBinder interface {
	ProfileServiceBinding(context.Context, string) (string, error)
}

// postApplyChecker verifies a scoped apply as the init post-apply check does.
type postApplyChecker interface {
	ProfileServicePostApplyConverged(context.Context, string) (bool, error)
}

type runtimeObserver interface {
	ProfileServiceObservation(context.Context, string) (ports.ReconcileStageObservation, error)
}

// ServiceRoot is what applying, or removing, a profile service needs root for.
func ServiceRoot(ctx context.Context, runtime Runtime, name string, remove bool) string {
	if runtime, ok := runtime.(interface {
		ProfileServiceRoot(context.Context, string, bool) string
	}); ok {
		return runtime.ProfileServiceRoot(ctx, name, remove)
	}
	return ""
}

// Status is the state of one profile in a yard.
type Status struct {
	Yard       string `json:"yard"`
	ID         string `json:"id"`
	Enabled    bool   `json:"enabled"`
	Configured bool   `json:"configured"`
	Runtime    string `json:"runtime"`
	Ready      bool   `json:"ready"`
	// Warnings are advisories of a converged profile, with its declared remediation.
	Warnings []string `json:"warnings,omitempty"`
}

// ProfileStatus reads the state of a profile and why its runtime is not ready.
// removed says that its declaration is gone.
func (service *Service) ProfileStatus(ctx context.Context, loaded config.Loaded, definition profile.Definition, removed bool) (Status, string, error) {
	_, configured := service.connection(loaded, definition, removed)
	status := Status{Yard: loaded.Context.YardName, ID: definition.Name, Enabled: definition.Selected(loaded.Context.YardName, loaded.Environment), Configured: configured, Runtime: "unavailable"}
	diagnostic := ""
	if removed {
		return status, diagnostic, nil
	}
	if _, err := service.observeYard(ctx, loaded); err != nil {
		return status, diagnostic, nil
	}
	runtime := service.Runtime(loaded)
	var converged bool
	var err error
	if observer, ok := runtime.(runtimeObserver); ok {
		var observation ports.ReconcileStageObservation
		observation, err = observer.ProfileServiceObservation(ctx, definition.Name)
		converged = observation.Converged
		if !converged && profile.ValidServiceReadinessReason(observation.Reason) {
			diagnostic = observation.Reason
		}
		for _, advisory := range observation.Advisories {
			if hint, declared := definition.Advisories[advisory.Code]; converged && declared && advisory.Owner == definition.Name {
				status.Warnings = append(status.Warnings, advisory.Code+": "+hint)
			}
		}
	} else {
		converged, err = runtime.ProfileServiceConverged(ctx, definition.Name)
	}
	if err != nil {
		return status, diagnostic, err
	}
	status.Runtime = "pending"
	if converged {
		status.Runtime = "removed"
		if status.Enabled {
			status.Runtime = "ready"
		}
	}
	status.Ready = status.Enabled && status.Configured && converged
	return status, diagnostic, nil
}

// connection returns the binding of the present connection and whether it is valid.
func (service *Service) connection(loaded config.Loaded, definition profile.Definition, removed bool) (string, bool) {
	binding, err := service.Connection(loaded, definition)
	return binding, err == nil && !removed
}

func (service *Service) observeYard(ctx context.Context, loaded config.Loaded) (ports.InstanceInfo, error) {
	instance, err := service.Incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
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

func yardBinding(instance ports.InstanceInfo) string {
	return appoperation.StateDigest(struct {
		Name, Project string
		Type          domain.YardKind
		UUID          string
	}{instance.Name, instance.Project, instance.Type, instance.Config["volatile.uuid"]})
}

// ChangeRequest is what the operator asks of one profile.
type ChangeRequest struct {
	Verb  string // enable, disable or setup
	Scope config.SettingScope
	Git   bool
	// Removed says that the profile's declaration is gone.
	Removed bool
}

// Setup is a prepared protected connection.
type Setup interface {
	Consequences() []string
	Check() error
	// Apply saves the connection; initialize runs before its credential is stored.
	Apply(ctx context.Context, output io.Writer, initialize func(context.Context) error) error
}

// Push saves the selection through the settings repository in place of a local file.
type Push struct {
	StateBinding string
	Steps        []domain.OperationStep
	Save         func(ctx context.Context, operationID string) error
}

// Change is one planned change of a profile with a scoped owner service. The
// caller fills the exported fields between Prepare and Plan.
type Change struct {
	ChangeRequest
	Loaded     config.Loaded
	Definition profile.Definition
	Edit       config.ProfileEdit // its Loaded is the candidate configuration
	Connected  bool               // a valid connection exists
	// CheckInputs refuses owner inputs other than those InputsBinding names.
	InputsBinding string
	CheckInputs   func(context.Context) error
	Push          *Push // nil for a local edit
	// Setup is nil without one, but SetupBinding identifies that too.
	Setup        Setup
	SetupBinding string
	// Keys initializes the credential ledger; nil when the setup does not need it.
	Keys *application.Reconciler
	// AuthorizeRoot asks for root before the work that whys names; an empty text needs none.
	AuthorizeRoot func(ctx context.Context, output io.Writer, whys ...string) error
	// Runtime applies the owner hook; nil when the change does not reach it.
	Runtime Runtime

	service        *Service
	connection     string
	path           string // the file that holds the selection
	before         config.PersistentFileSnapshot
	content        []byte
	yard           string
	artifacts      []ports.TeardownArtifact
	keysPlan       application.ReconcilePlan
	converged      bool
	runtimeBinding string
}

// PrepareChange checks the yard and its settings before anything is captured.
func (service *Service) PrepareChange(ctx context.Context, loaded config.Loaded, definition profile.Definition, request ChangeRequest) (*Change, error) {
	change := &Change{ChangeRequest: request, Loaded: loaded, Definition: definition, service: service, converged: true}
	change.connection, change.Connected = service.connection(loaded, definition, request.Removed)
	for _, resolution := range loaded.Settings["ENVIRONMENT_PROFILES"].Resolutions {
		if resolution.Status == "effective" && resolution.Scope == "command" {
			return nil, errors.New("remove the temporary ENVIRONMENT_PROFILES override before managing a profile")
		}
	}
	if request.Verb != "setup" && !request.Removed {
		instance, err := service.observeYard(ctx, loaded)
		if err != nil {
			return nil, err
		}
		change.yard = yardBinding(instance)
	}
	return change, config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome)
}

// PlanSelection captures the artifacts of a disabled profile and plans the edit.
func (change *Change) PlanSelection() error {
	loaded := change.Loaded
	if change.Verb == "disable" {
		change.artifacts = []ports.TeardownArtifact{}
		for _, managed := range change.Definition.ManagedPaths {
			root := loaded.Context.Paths.DataHome
			if managed.Root == "operator" {
				root = loaded.Context.Paths.OperatorHome
			}
			path := filepath.Join(root, strings.ReplaceAll(managed.Path, "{yard}", loaded.Context.YardName))
			binding, err := change.service.ArtifactBinding(path)
			if err != nil {
				return err
			}
			change.artifacts = append(change.artifacts, ports.TeardownArtifact{Path: path, Binding: binding})
		}
	}
	change.Edit = config.ProfileEdit{Loaded: loaded}
	if change.Verb != "setup" {
		var err error
		if change.Edit, err = loaded.PlanProfileEdit(change.Scope, change.Git, change.Definition.Name, change.Verb == "enable"); err != nil {
			return err
		}
	}
	if candidate := change.Edit.Loaded; change.Verb == "enable" && !change.Definition.Selected(candidate.Context.YardName, candidate.Environment) {
		return errors.New("profile is disabled by the yard's capability constraints")
	}
	return nil
}

// Selects reports whether the saved selection changes.
func (change *Change) Selects() bool { return len(change.Edit.Assignments) != 0 }

// SaveIn plans a local edit of the file at path, whose captured content is before.
func (change *Change) SaveIn(path string, before config.PersistentFileSnapshot) (err error) {
	change.path, change.before = path, before
	if change.Selects() && !change.Git {
		change.content, err = change.service.Catalog.EditPersistentAssignmentsContent(path, before.Content, change.Edit.Assignments)
	}
	return err
}

// Plan completes the change with what its caller captured.
func (change *Change) Plan(ctx context.Context) (err error) {
	name, yard := change.Definition.Name, change.Loaded.Context.YardName
	if change.Verb != "disable" && !change.Connected && change.Setup == nil {
		return fmt.Errorf("profile connection is unavailable; run yard -Y %s profile setup %s interactively on the owner host", yard, name)
	}
	if change.Keys != nil {
		if change.keysPlan, err = change.Keys.Plan(ctx); err != nil {
			return err
		}
	}
	if change.Verb != "setup" && !change.Removed {
		change.Runtime = change.service.Runtime(change.Edit.Loaded)
		if change.converged, err = change.Runtime.ProfileServiceConverged(ctx, name); err != nil {
			return err
		}
	}
	if binder, ok := change.Runtime.(runtimeBinder); ok {
		change.runtimeBinding, err = binder.ProfileServiceBinding(ctx, name)
	}
	return err
}

// ActionPlan is what the change does now.
func (change *Change) ActionPlan() (domain.ActionID, domain.ActionDelta) {
	name, yard := change.Definition.Name, change.Loaded.Context.YardName
	var consequences []string
	if change.Setup != nil {
		consequences = change.Setup.Consequences()
	}
	if change.keysPlan.Pending() != 0 {
		consequences = append(consequences, change.Keys.Stages[0].Label)
	}
	if change.Selects() {
		consequences = append(consequences, "save "+change.Edit.Describe()+" at "+string(change.Scope)+" scope for yard "+yard)
	}
	if !change.converged {
		consequences = append(consequences, change.Verb+" profile "+name+" in yard "+yard)
	}
	action := domain.ActionID("profile.reconcile")
	if change.Verb == "setup" {
		action = "profile.setup"
	}
	return action, domain.ActionDelta{Changed: change.Selects() || !change.converged || change.Setup != nil, Consequences: consequences}
}

// StateBinding identifies the approved change.
func (change *Change) StateBinding() string {
	push := ""
	if change.Push != nil {
		push = change.Push.StateBinding
	}
	return appoperation.StateDigest(struct {
		Inputs, Connection, Setup, Yard, Runtime, Push, Edits string
		Selection                                             config.PersistentFileSnapshot
		Keys                                                  application.ReconcilePlan
		Artifacts                                             []ports.TeardownArtifact
	}{change.InputsBinding, change.connection, change.SetupBinding, change.yard, change.runtimeBinding, push, change.Edit.Describe(), change.before, change.keysPlan, change.artifacts})
}

// Steps are the steps of the change's plan.
func (change *Change) Steps() []domain.OperationStep {
	name, loaded := change.Definition.Name, change.Loaded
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
	if len(change.keysPlan.Steps) != 0 {
		add("profile.keys", loaded.Context.Paths.ConfigHome, change.Keys.Stages[0].Label, "verify credential owner initialization", change.keysPlan.Pending() != 0)
	}
	if change.Setup != nil || change.Verb == "setup" {
		add("profile.setup", loaded.Context.Paths.ConfigHome, "protected connection for "+name, "validate protected consumer connection", change.Setup != nil)
	}
	if change.Verb == "setup" {
		return steps
	}
	if change.Push != nil {
		for _, step := range change.Push.Steps {
			if len(step.DependsOn) == 0 && len(steps) != 0 {
				step.DependsOn = []string{steps[len(steps)-1].ID}
			}
			steps = append(steps, step)
		}
	} else {
		add("profile.selection", change.path, cmp.Or(change.Edit.Describe(), "profile "+name+" selection"), "read effective yard profile selection", change.Selects())
	}
	if change.Edit.List && change.Selects() && loaded.Context.YardName == "default" {
		steps[len(steps)-1].Desired += "; it stays a full list that hides the shared and host profile settings (profile list shows how to drop it)"
	}
	if !change.Removed {
		add("profile.runtime", loaded.Context.IncusProject+"/"+loaded.Context.YardInstanceName+":"+name, "profile "+change.Verb+" converged", "selected profile owner hook --check", !change.converged)
	}
	return steps
}

func (change *Change) check(ctx context.Context) error {
	name := change.Definition.Name
	if err := change.CheckInputs(ctx); err != nil {
		return err
	}
	if change.Setup != nil {
		if err := change.Setup.Check(); err != nil {
			return err
		}
	}
	for _, artifact := range change.artifacts {
		binding, err := change.service.ArtifactBinding(artifact.Path)
		if err != nil {
			return err
		}
		if binding != artifact.Binding {
			return fmt.Errorf("%w: profile artifact changed", domain.ErrPlanStale)
		}
	}
	if change.Verb != "setup" && !change.Removed {
		instance, err := change.service.observeYard(ctx, change.Loaded)
		if err != nil {
			return err
		}
		if yardBinding(instance) != change.yard {
			return fmt.Errorf("%w: yard instance identity changed", domain.ErrPlanStale)
		}
	}
	if change.Connected {
		fresh, err := change.service.Connection(change.Loaded, change.Definition)
		if err != nil || fresh != change.connection {
			return fmt.Errorf("%w: profile connection changed", domain.ErrPlanStale)
		}
	}
	if len(change.keysPlan.Steps) != 0 {
		if err := change.Keys.CheckApproved(ctx, change.keysPlan); err != nil {
			return err
		}
	}
	if binder, ok := change.Runtime.(runtimeBinder); ok {
		fresh, err := binder.ProfileServiceBinding(ctx, name)
		if err != nil {
			return err
		}
		if fresh != change.runtimeBinding {
			return fmt.Errorf("%w: profile runtime assessment changed", domain.ErrPlanStale)
		}
	}
	if change.Runtime != nil && change.converged {
		ready, err := change.Runtime.ProfileServiceConverged(ctx, name)
		if err != nil {
			return err
		}
		if !ready {
			return fmt.Errorf("%w: profile runtime now requires work", domain.ErrPlanStale)
		}
	}
	return nil
}

// Apply carries out the confirmed change.
func (change *Change) Apply(ctx context.Context, output io.Writer, operationID string) error {
	name, candidate := change.Definition.Name, change.Edit.Loaded
	unlock, err := change.service.Hold(ctx, change.Loaded)
	if err != nil {
		return err
	}
	defer func() { unlock() }()
	if err := change.check(ctx); err != nil {
		return err
	}
	if err := change.AuthorizeRoot(ctx, output, change.rootWork(ctx)...); err != nil {
		return err
	}
	if change.Setup != nil {
		if err := change.Setup.Apply(ctx, output, func(ctx context.Context) error {
			if change.Keys == nil {
				return nil // The plan required the ledger.
			}
			return change.Keys.Apply(ctx, change.keysPlan)
		}); err != nil {
			return err
		}
	}
	if change.Verb != "disable" {
		if _, err := change.service.Connection(candidate, change.Definition); err != nil {
			return fmt.Errorf("verify profile connection: %w", err)
		}
	}
	if change.Push != nil {
		// The configuration push takes this lock itself.
		unlock()
		unlock = func() {}
		if err := change.Push.Save(ctx, operationID); err != nil {
			return err
		}
		relock, err := change.service.Hold(ctx, change.Loaded)
		if err != nil {
			return fmt.Errorf("profile selection saved in Git; runtime remains pending, retry profile %s %s: %w", change.Verb, name, err)
		}
		unlock = relock
		if err := change.checkCandidate(); err != nil {
			return err
		}
	} else if change.Selects() {
		if err := config.WritePersistentFileIfUnchanged(change.Loaded.Context.Paths.ConfigHome, change.path, change.before, change.content); err != nil {
			return err
		}
	}
	if change.Runtime != nil {
		if err := change.applyRuntime(ctx); err != nil {
			return err
		}
	}
	return change.checkCandidate()
}

// rootWork is what the pending steps need root for.
func (change *Change) rootWork(ctx context.Context) []string {
	var whys []string
	if change.keysPlan.Pending() != 0 {
		if runner, ok := change.Keys.Runner.(interface {
			StageRoot(context.Context, ports.ReconcileStageID) string
		}); ok {
			whys = append(whys, runner.StageRoot(ctx, ports.ReconcileStageKeys))
		}
	}
	if !change.converged {
		whys = append(whys, ServiceRoot(ctx, change.Runtime, change.Definition.Name, change.Verb == "disable"))
	}
	return whys
}

func (change *Change) applyRuntime(ctx context.Context) error {
	name, runtime := change.Definition.Name, change.Runtime
	if !change.converged {
		if err := runtime.ApplyProfileService(ctx, name, change.artifacts); err != nil {
			return fmt.Errorf("profile selection saved; runtime remains pending, retry profile %s %s: %w", change.Verb, name, err)
		}
	}
	verify := runtime.ProfileServiceConverged
	if checker, ok := runtime.(postApplyChecker); ok {
		verify = checker.ProfileServicePostApplyConverged
	}
	ready, err := verify(ctx, name)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("profile runtime did not converge; desired selection retained for retry")
	}
	if recorder, ok := runtime.(SelectionRecorder); ok {
		if err := recorder.RecordAppliedProfile(ctx, name, change.Verb == "enable"); err != nil {
			return fmt.Errorf("profile runtime converged; record applied selection, retry profile %s %s: %w", change.Verb, name, err)
		}
	}
	return nil
}

// checkCandidate verifies that the saved settings load as planned.
func (change *Change) checkCandidate() error {
	candidate := change.Edit.Loaded
	fresh, err := config.Load(config.LoadOptions{Catalog: &change.service.Catalog, RepositoryRoot: change.service.RepositoryRoot,
		OperatorHome: candidate.Context.Paths.OperatorHome, YardName: candidate.Context.YardName, Environment: change.service.BaseEnvironment})
	if err != nil {
		return err
	}
	if IntegrationFingerprint(fresh) != IntegrationFingerprint(candidate) {
		return fmt.Errorf("%w: profile configuration changed during apply; inspect status and retry", domain.ErrPlanStale)
	}
	return nil
}
