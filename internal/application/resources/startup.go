package resources

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

const startupPrepareTimeout = 3 * time.Minute

// Startup is what one start of the yard does for its startup resource. The
// assessment is entirely owner-side while the VM is stopped. The approved
// ingress shape is checked again after power changes, then the normal resource
// operation performs guest checks and publishes the same route.
type Startup struct {
	service func() *Service
	loaded  config.Loaded
	// Scope identifies the captured startup resources and their intents, also
	// without a pending activation. The rest describes the pending one.
	Scope        string
	Consequences []string
	definition   resource.Definition
	ingress      *Ingress
	intent       *StartupIntent
	localAction  string
	assessment   resource.PrepareResult
	selection    string
}

// PrepareStartup plans what follows a start of the yard. service gives the
// resources with the current call state.
func PrepareStartup(ctx context.Context, service func() *Service, loaded config.Loaded) (*Startup, error) {
	scope, err := service().startupScope(ctx, loaded)
	if err != nil {
		return nil, err
	}
	startup := &Startup{service: service, loaded: loaded, Scope: scope}
	return startup, startup.prepare(ctx)
}

// Pending says that a resource waits for this start.
func (startup *Startup) Pending() bool { return startup != nil && startup.intent != nil }

// StepsComplete is false for a legacy assessment, which remains executable
// through its dedicated path but cannot prove full steps.
func (startup *Startup) StepsComplete() bool {
	return !startup.Pending() || startup.assessment.Schema == resource.PrepareAssessmentSchemaV2
}

func (startup *Startup) prepare(ctx context.Context) error {
	service, loaded := startup.service(), startup.loaded
	definitions := service.SelectedStartup(loaded)
	if len(definitions) == 0 {
		return nil
	}
	if len(definitions) > 1 {
		return errors.New("more than one startup resource is selected for this yard")
	}
	definition := definitions[0]
	intent, err := service.PrepareStartupIntent(ctx, loaded, definition, definition.BringUp)
	if err != nil || intent == nil {
		return err
	}
	if intent.Before != StartupPending {
		return nil
	}
	if definition.Proxy == nil || definition.Proxy.AddressPolicy != resource.ProxyAddressOwnerIPv4UDP {
		return errors.New("startup resource requires public UDP ingress")
	}
	output, err := service.PrepareMode(ctx, loaded, definition, []string{definition.BringUp}, "prepare-start", PrepareTimeout, nil)
	if err != nil {
		return err
	}
	result, err := service.Registry.PrepareResult(service.Actions, definition.Command, definition.BringUp, output)
	if err != nil {
		return err
	}
	assessment := result.Assessment
	if !assessment.Changed {
		return errors.New("pending startup resource reported no activation")
	}
	local, ok := LocalAction(definition, assessment.Action)
	if !ok {
		return errors.New("startup resource returned an unknown action")
	}
	ingress, err := service.PrepareIngress(ctx, loaded, definition, definition.BringUp)
	if err != nil || ingress == nil {
		return err
	}
	assessment = ingress.Augment(assessment)
	for index, consequence := range assessment.Consequences {
		assessment.Consequences[index] = strings.Replace(consequence, "update the stopped yard", "briefly restart the running yard after startup if the ACL changes", 1)
	}
	assessment = intent.Augment(assessment)
	startup.definition, startup.Consequences, startup.ingress, startup.intent = definition, assessment.Consequences, ingress, intent
	startup.localAction, startup.assessment, startup.selection = local, result, appoperation.StateDigest(definitions)
	return nil
}

// Refresh rechecks the captured activation.
func (startup *Startup) Refresh(ctx context.Context) error {
	service := startup.service()
	if appoperation.StateDigest(service.SelectedStartup(startup.loaded)) != startup.selection {
		return fmt.Errorf("%w: startup resource selection changed", domain.ErrPlanStale)
	}
	if err := startup.intent.Refresh(ctx, service); err != nil {
		return err
	}
	if err := startup.ingress.Refresh(ctx, service); err != nil {
		return err
	}
	fresh := &Startup{service: startup.service, loaded: startup.loaded}
	if err := fresh.prepare(ctx); err != nil {
		return err
	}
	if !fresh.Pending() || fresh.localAction != startup.localAction ||
		!slices.Equal(fresh.Consequences, startup.Consequences) ||
		fresh.ingress.Preview.Before.Fingerprint != startup.ingress.Preview.Before.Fingerprint ||
		fresh.ingress.Preview.After.Fingerprint != startup.ingress.Preview.After.Fingerprint ||
		fresh.assessment.Binding != startup.assessment.Binding || !domain.EqualOperationSteps(fresh.assessment.Steps, startup.assessment.Steps) {
		return domain.ErrPlanStale
	}
	return nil
}

func sameStartupIngressEffects(before, after yardnetwork.IngressPreview) bool {
	if before.Target != after.Target || !reflect.DeepEqual(before.Before.Policy, after.Before.Policy) ||
		!reflect.DeepEqual(before.After.Policy, after.After.Policy) ||
		before.After.Changed != after.After.Changed || before.After.Physical != after.After.Physical ||
		len(before.After.Updates) != len(after.After.Updates) {
		return false
	}
	for i, original := range before.After.Updates {
		current := after.After.Updates[i]
		if current.Yard.Yard != original.Yard.Yard || !maps.Equal(current.NIC, original.NIC) ||
			current.Access != original.Access || current.RemoveACL != original.RemoveACL ||
			!reflect.DeepEqual(current.ACL, original.ACL) {
			return false
		}
	}
	return true
}

// Apply activates the resource in the started yard.
func (startup *Startup) Apply(ctx context.Context, operationID string) error {
	service := startup.service()
	if err := startup.intent.Refresh(ctx, service); err != nil {
		return err
	}
	output, err := service.PrepareMode(ctx, startup.loaded, startup.definition,
		[]string{startup.definition.BringUp}, "prepare", startupPrepareTimeout, nil)
	if err != nil {
		return err
	}
	prepared, err := service.Registry.PrepareResult(service.Actions, startup.definition.Command, startup.definition.BringUp, output)
	if err != nil {
		return err
	}
	assessment := prepared.Assessment
	if len(startup.assessment.Steps) != 0 {
		if err := domain.CheckOperationSteps(startup.assessment.Steps, prepared.Steps); err != nil {
			return err
		}
	}
	local, ok := LocalAction(startup.definition, assessment.Action)
	if !ok || local != startup.localAction || (!assessment.Changed && prepared.Schema != resource.PrepareAssessmentSchemaV2) {
		return domain.ErrPlanStale
	}
	for _, consequence := range assessment.Consequences {
		if !slices.Contains(startup.Consequences, consequence) {
			return fmt.Errorf("%w: startup resource consequences changed", domain.ErrPlanStale)
		}
	}
	ingress, err := service.PrepareIngress(ctx, startup.loaded, startup.definition, startup.definition.BringUp)
	if err != nil {
		return err
	}
	if ingress == nil || !sameStartupIngressEffects(startup.ingress.Preview, ingress.Preview) {
		return fmt.Errorf("%w: startup ingress effects changed after yard start", domain.ErrPlanStale)
	}
	operation := &Operation{Action: Action{Loaded: startup.loaded, Definition: startup.definition, Local: local, Effect: assessment.Effect},
		Service: startup.service, Verb: startup.definition.BringUp, Arguments: []string{startup.definition.BringUp},
		Native: prepared, Ingress: ingress, Intent: startup.intent}
	// The start owns the enclosing yard lock and its conditional steps; only the
	// native postcondition is verified here.
	if approved := startup.assessment; approved.Schema == resource.PrepareAssessmentSchemaV2 {
		if prepared.Schema != approved.Schema || assessment.Action != approved.Assessment.Action || prepared.Binding != approved.Binding {
			return fmt.Errorf("%w: native startup resource action or target binding changed", domain.ErrPlanStale)
		}
		if err := domain.CheckOperationSteps(approved.Steps, prepared.Steps); err != nil {
			return err
		}
		operation.verify, operation.skipHandler = &approved, !assessment.Changed
	}
	result, _, err := operation.Run(ctx, domain.AdapterRequest{Schema: 1, OperationID: operationID, Adapter: "resource", Action: local}, nil)
	if err != nil {
		return err
	}
	if result.Status != "ok" {
		return errors.New("startup resource did not converge")
	}
	return nil
}

func (startup *Startup) Binding() string {
	if !startup.Pending() {
		return ""
	}
	return appoperation.StateDigest(struct {
		Resource      resource.Definition
		Assessment    resource.PrepareResult
		Ingress       yardnetwork.IngressPreview
		Before, After string
	}{startup.definition, startup.assessment, startup.ingress.Preview, startup.intent.Before, startup.intent.After})
}

func (startup *Startup) Steps() []domain.OperationStep {
	if !startup.Pending() {
		return nil
	}
	steps := domain.CloneOperationSteps(startup.assessment.Steps)
	for index := range steps {
		steps[index].ID = "startup-" + steps[index].ID
		for dep := range steps[index].DependsOn {
			steps[index].DependsOn[dep] = "startup-" + steps[index].DependsOn[dep]
		}
		if steps[index].Decision == domain.StepConditional && len(steps[index].DependsOn) == 0 {
			steps[index].DependsOn = []string{"power"}
		}
	}
	return steps
}

// This captures the original pending set even when no activation is needed.
func (service *Service) startupScope(ctx context.Context, loaded config.Loaded) (string, error) {
	definitions := service.SelectedStartup(loaded)
	type selected struct {
		Definition resource.Definition
		Before     string
		After      string
	}
	var values []selected
	for _, definition := range definitions {
		intent, err := service.PrepareStartupIntent(ctx, loaded, definition, definition.BringUp)
		if err != nil {
			return "", err
		}
		before, after := "", ""
		if intent != nil {
			before, after = intent.Before, intent.After
		}
		values = append(values, selected{definition, before, after})
	}
	return appoperation.StateDigest(values), nil
}

// CheckScope refuses startup resources other than the captured ones.
func (startup *Startup) CheckScope(ctx context.Context) error {
	current, err := startup.service().startupScope(ctx, startup.loaded)
	if err == nil && current != startup.Scope {
		err = fmt.Errorf("%w: startup resource scope changed", domain.ErrPlanStale)
	}
	return err
}

// Lock holds the yard's integrations.
func (startup *Startup) Lock(ctx context.Context) (func(), error) {
	return startup.service().Hold(ctx, startup.loaded)
}
