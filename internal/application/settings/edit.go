package settings

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// EditPlan is one prepared write of local settings: scalar assignments of
// one scope, or one file setting.
type EditPlan struct {
	service           *Service
	loaded            config.Loaded
	request           Request
	prospective       *Prospective
	captures          []SettingsCapture
	Action            domain.ActionID
	Changed           bool
	baseline, desired config.PersistentFileSnapshot
	Step              domain.OperationStep
	State             string
	recheck           func(context.Context) error
	write             func(guard func() error) error
	unverified        string // the refusal when the written file differs
}

func (plan *EditPlan) Close() error { plan.prospective.Close(); return nil }

func (plan *EditPlan) Steps() []domain.OperationStep {
	var steps []domain.OperationStep
	configStep := plan.Step
	for _, capture := range plan.captures {
		if capture.prepared == nil {
			continue
		}
		id := "config.applied-settings." + capture.Loaded.Context.YardName
		steps = append(steps, domain.OperationStep{ID: id, Target: capture.Loaded.Context.YardName, Observed: "verified legacy integration configuration", Desired: "protected applied settings baseline", Decision: domain.StepApply, Preconditions: []string{"native installation and source fingerprints match the approved observation"}, Verify: "compare-and-swap the protected inventory baseline", Consequence: "preserve verified applied integration settings before authoring desired configuration"})
		configStep.DependsOn = append(configStep.DependsOn, id)
	}
	return append(steps, configStep)
}

func (plan *EditPlan) Execute(ctx context.Context, output io.Writer) error {
	service, loaded, request, prospective := plan.service, plan.loaded, plan.request, plan.prospective
	home, path := loaded.Context.Paths.ConfigHome, prospective.path
	unlock := func() {}
	if request.Scope == config.ScopeYard {
		var err error
		unlock, err = service.Hold(ctx, loaded)
		if err != nil {
			return err
		}
	}
	defer unlock()
	unlockCaptures, err := service.lockCaptures(ctx, loaded, request.Scope == config.ScopeYard, plan.captures)
	if err != nil {
		return err
	}
	defer unlockCaptures()
	if err := config.CheckLocalSettingsWritable(home); err != nil {
		return err
	}
	current, err := ReadTarget(path)
	if plan.Changed {
		current, err = ReadSnapshot(home, path)
	}
	if err != nil {
		return err
	}
	if err := prospective.check(); err != nil {
		return err
	}
	if request.SourceGuard != nil {
		if err := request.SourceGuard(); err != nil {
			return err
		}
	}
	if SameSnapshot(current, plan.desired) {
		if !plan.Changed && current.Identity != plan.baseline.Identity {
			return domain.ErrPlanStale
		}
		if err := prospective.Verify(); err != nil {
			return err
		}
		fmt.Fprintf(output, "config %s: already current\n", request.Action)
		return nil
	}
	if !plan.Changed || !SameSnapshot(current, plan.baseline) {
		return fmt.Errorf("%w: persistent configuration changed after confirmation", domain.ErrPlanStale)
	}
	if plan.recheck != nil {
		if err := plan.recheck(ctx); err != nil {
			return err
		}
	}
	guard := func() error {
		if err := prospective.CheckLocked(true); err != nil {
			return err
		}
		// The source guard runs native inspections that read this configuration
		// root, so it ran above; its caller holds the release update lock until
		// this write returns.
		for _, capture := range plan.captures {
			if capture.prepared != nil {
				if err := capture.prepared.Apply(ctx); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := plan.write(guard); err != nil {
		if errors.Is(err, config.ErrPersistentTargetStale) {
			return fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
		}
		return err
	}
	for _, capture := range plan.captures {
		if capture.identityChanged {
			if err := service.PublishIdentity(ctx, capture.Loaded); err != nil {
				return err
			}
		}
	}

	current, err = ReadSnapshot(home, path)
	if err != nil {
		return err
	}
	if !SameSnapshot(current, plan.desired) {
		return errors.New(plan.unverified)
	}
	if err := prospective.Verify(); err != nil {
		return err
	}
	fmt.Fprintf(output, "config %s: updated %s\n", request.Action, path)
	return nil
}

// CheckScalar reports every refusal of one scalar write before planning;
// protected allows a sensitive value.
func (service *Service) CheckScalar(loaded config.Loaded, action string, request Request, protected bool) error {
	definition, err := AuthoringDefinition(loaded.Catalog, action, request.Scope, request.Name, false)
	if err != nil || definition.Kind != config.SettingScalar || (definition.Sensitive && !protected) {
		return usageText("only non-sensitive scalar settings support exact authoring")
	}
	if !request.Git {
		if err := config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
			return AuthoringFailure{loaded.Context.Paths.ConfigHome, err}
		}
	}
	// The same collector as the plain authoring path reports every refusal.
	if err := ScalarRefusal(loaded, definition, request); err != nil {
		return Usage(err)
	}
	return nil
}

// PlanScalar plans one local assignment that CheckScalar accepted.
func (service *Service) PlanScalar(ctx context.Context, loaded config.Loaded, action string, request Request) (plan *EditPlan, err error) {
	path, err := ScalarPath(loaded, request.Scope)
	if err != nil {
		return nil, Usage(err)
	}
	baseline, err := ReadTarget(path)
	if err != nil {
		return nil, err
	}
	var value *string
	if action == "set" {
		value = &request.Value
	}
	candidate, err := service.Catalog.EditPersistentAssignmentContent(path, baseline.Content, request.Name, value)
	if err != nil {
		return nil, err
	}
	desired := config.PersistentFileSnapshot{Exists: baseline.Exists || action == "set", Content: candidate}
	prospectiveRequest := request
	if request.SourceGuard != nil && SelectionSetting(request.Name) {
		prospectiveRequest.Action = "selection-repair"
	}
	prospective, err := service.PrepareProspective(loaded, prospectiveRequest, path, desired)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			prospective.Close()
		}
	}()
	changed := !SameSnapshot(baseline, desired)
	if changed {
		protected, err := ReadSnapshot(loaded.Context.Paths.ConfigHome, path)
		if err != nil {
			return nil, err
		}
		if protected.Identity != baseline.Identity || !SameSnapshot(protected, baseline) {
			return nil, domain.ErrPlanStale
		}
	}
	if changed {
		if err := service.checkResourceChange(ctx, loaded, request); err != nil {
			return nil, err
		}
	}
	return service.newScalarPlan(ctx, loaded, []Request{request}, prospective, baseline, desired, func(guard func() error) error {
		return config.WriteLocalScalarFileIfUnchanged(loaded.Context.Paths.ConfigHome, path, baseline, candidate, guard)
	})
}

// PlanBatch checks and plans several local assignments of one scope.
func (service *Service) PlanBatch(ctx context.Context, loaded config.Loaded, requests []Request) (plan *EditPlan, err error) {
	scope := requests[0].Scope
	home := loaded.Context.Paths.ConfigHome
	path, baseline, targetErr := checkBatchTarget(loaded, scope)
	assignments, assignmentErrs := CheckBatchAssignments(loaded.Catalog, requests)
	check := func(locked bool) ([]error, error) {
		return service.checkBatchConstraints(loaded, scope, path, baseline, assignments, locked)
	}
	contextual, constraintsErr := check(false)
	var ingress []error
	for index, assignment := range assignments {
		if assignment.Valid && contextual[index] == nil {
			request := requests[index]
			request.Name = assignment.Name
			ingress = append(ingress, service.checkResourceChange(ctx, loaded, request))
		}
	}
	for index := range assignmentErrs {
		assignmentErrs[index] = domain.CollectRefusals(assignmentErrs[index], contextual[index])
	}
	if err := domain.CollectOrderedRefusals(targetErr, domain.CollectOrderedRefusals(assignmentErrs...),
		constraintsErr, domain.CollectRefusals(ingress...)); err != nil {
		return nil, AuthoringFailure{home, err}
	}

	canonical := make([]Request, len(requests))
	edits := make([]config.PersistentAssignment, len(requests))
	for index, assignment := range assignments {
		edits[index] = assignment.PersistentAssignment
		canonical[index] = requests[index]
		canonical[index].Name = assignment.Name
	}
	content, err := loaded.Catalog.EditPersistentAssignmentsContent(path, baseline.Content, edits)
	if err != nil {
		return nil, AuthoringFailure{home, err}
	}
	desired := config.PersistentFileSnapshot{Exists: true, Content: content}
	prospective, err := service.PrepareProspective(loaded, canonical[0], path, desired)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			prospective.Close()
		}
	}()
	prospective.checkBatch = func(locked bool) error {
		refusals, constraints := check(locked)
		return domain.CollectOrderedRefusals(domain.CollectOrderedRefusals(refusals...), constraints)
	}
	return service.newScalarPlan(ctx, loaded, canonical, prospective, *baseline, desired, func(guard func() error) error {
		return config.WriteLocalScalarFileIfUnchanged(home, path, *baseline, desired.Content, guard)
	})
}

// newScalarPlan plans the write of checked assignments. It first preserves
// the applied integration settings that the new values would hide.
func (service *Service) newScalarPlan(ctx context.Context, loaded config.Loaded, requests []Request, prospective *Prospective, baseline, desired config.PersistentFileSnapshot, write func(func() error) error) (plan *EditPlan, err error) {
	request := requests[0]
	action, path := request.Action, prospective.path
	changed := !SameSnapshot(baseline, desired)
	names := make([]string, 0, len(requests))
	for _, request := range requests {
		names = append(names, request.Name)
	}
	settingNames := strings.Join(names, ", ")
	var captures []SettingsCapture
	if changed && slices.ContainsFunc(requests, func(assignment Request) bool {
		return loaded.Catalog.IntegrationInitSetting(assignment.Name)
	}) {
		// Config-only and cold installations have no installed release contract.
		// Preserve their offline authoring without contacting a guest daemon.
		configHome, available, readErr := service.InstalledRelease()
		if readErr != nil {
			return nil, readErr
		}
		if available {
			store, readErr := releasetransition.NewPOSIXV2Store(configHome)
			if readErr != nil {
				return nil, readErr
			}
			snapshot, readErr := store.ReadCurrentJournal()
			if readErr != nil {
				return nil, readErr
			}
			if snapshot.Exists {
				journal, readErr := releasetransition.ParseJournal(snapshot.Payload)
				if readErr != nil {
					return nil, readErr
				}
				if journal.Checkpoint == releasetransition.JournalComplete {
					captures, err = service.PrepareCaptures(ctx, loaded, prospective, requests...)
					if err != nil {
						return nil, err
					}
				}
			}
		}
	}
	var captureBindings []string
	for _, capture := range captures {
		if capture.prepared != nil {
			captureBindings = append(captureBindings, capture.Loaded.Context.YardName+":"+capture.prepared.Binding())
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
		step.Consequence = service.WithEffect(step.Consequence, loaded, requests)
	}
	plan = &EditPlan{service: service, loaded: loaded, request: request, prospective: prospective, captures: captures,
		Action: domain.ActionID("config." + action), Changed: changed, baseline: baseline, desired: desired, Step: step,
		write: write, unverified: "persistent configuration verification failed"}
	if len(requests) == 1 {
		plan.State = appoperation.StateDigest(struct {
			Action, Name, Value, Scope, Path string
			Before, Desired                  config.PersistentFileSnapshot
			Dependencies, Semantics, Source  string
			Captures                         []string
		}{action, request.Name, request.Value, string(request.Scope), path, baseline, desired, prospective.binding, prospective.semantics, request.SourceBinding, captureBindings})
	} else {
		plan.State = appoperation.StateDigest(struct {
			Action, Scope, Path             string
			Names                           []string
			Before, Desired                 config.PersistentFileSnapshot
			Dependencies, Semantics, Source string
			Captures                        []string
		}{action, string(request.Scope), path, names, baseline, desired, prospective.binding, prospective.semantics, request.SourceBinding, captureBindings})
	}
	plan.recheck = func(ctx context.Context) error {
		if err := service.checkResourceChanges(ctx, loaded, requests); err != nil {
			return err
		}
		if len(requests) == 1 && request.Scope == config.ScopeYard && request.Name == "YARD_TEMPLATE" {
			return config.ValidateYardTemplateIntegrations(loaded, request.Value)
		}
		return nil
	}
	return plan, nil
}

// PlanDraft plans the write of a protected draft, which the owner-local
// authoring path captured, as one file setting.
func (service *Service) PlanDraft(loaded config.Loaded, request Request, path string, baseline config.PersistentFileSnapshot, content []byte) (plan *EditPlan, err error) {
	desired := config.PersistentFileSnapshot{Exists: true, Content: slices.Clone(content)}
	prospective, err := service.PrepareProspective(loaded, request, path, desired)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			prospective.Close()
		}
	}()
	changed := !SameSnapshot(baseline, desired)
	if changed {
		protected, err := ReadSnapshot(loaded.Context.Paths.ConfigHome, path)
		if err != nil {
			return nil, err
		}
		if protected.Identity != baseline.Identity || !SameSnapshot(protected, baseline) {
			return nil, domain.ErrPlanStale
		}
	}
	step := domain.OperationStep{ID: "config." + request.Action, Target: string(request.Scope) + " file setting " + request.Name,
		Observed: "fingerprint:" + appoperation.StateDigest(baseline), Desired: "fingerprint:" + appoperation.StateDigest(desired), Decision: domain.StepSkip,
		Preconditions: []string{"the retained owner-local draft is validated", "persistent setting scope, permissions, ownership and captured target remain valid"},
		Verify:        "read persistent file and compare its approved draft fingerprint", Consequence: fmt.Sprintf("replace persistent %s file setting %s", request.Scope, request.Name)}
	if changed {
		step.Decision = domain.StepApply
	}
	state := appoperation.StateDigest(struct {
		Path, Action, Name, Scope string
		Before, Desired           config.PersistentFileSnapshot
		Dependencies, Semantics   string
	}{path, request.Action, request.Name, string(request.Scope), baseline, desired, prospective.binding, prospective.semantics})
	return &EditPlan{service: service, loaded: loaded, request: request, prospective: prospective,
		Action: domain.ActionID("config." + request.Action), Changed: changed, baseline: baseline, desired: desired, Step: step, State: state,
		write: func(guard func() error) error {
			return config.WritePersistentFileIfUnchanged(loaded.Context.Paths.ConfigHome, path, baseline, desired.Content, guard)
		}, unverified: "persistent file configuration verification failed"}, nil
}
