package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
)

// Bootstrap prepares the yard for a bring-up: the profile selection, the owner
// endpoint and init.
type Bootstrap interface {
	Augment(domain.ActionAssessment) domain.ActionAssessment
	Steps() []domain.OperationStep
	StateBinding() string
	Refresh(context.Context) error
	Apply(context.Context) error
}

// Operation is one prepared resource invocation. It runs as the adapter of its
// confirmed plan.
type Operation struct {
	Action
	// Service gives the resources with the current call state.
	Service   func() *Service
	Verb      string
	Arguments []string
	Bootstrap Bootstrap // nil without one
	// Native is the handler's present plan.
	Native  resource.PrepareResult
	Ingress *Ingress
	Intent  *StartupIntent
	// Output redirects what the handler returns to a protected stream.
	Output func(*resource.HandlerCall) error

	exact       *approval
	verify      *resource.PrepareResult // the approved plan to verify afterwards
	skipHandler bool
}

// SessionExit is the exit status of the operator's session.
type SessionExit struct{ Code int }

func (exit *SessionExit) Error() string {
	return fmt.Sprintf("resource session exited with status %d", exit.Code)
}

// PrepareOperation plans a verb whose handler prepares a v2 plan. refusal is
// the caller's own, reported together with the handler's.
func (service *Service) PrepareOperation(
	ctx context.Context, loaded config.Loaded, definition resource.Definition, arguments []string, refusal error,
) (*Operation, error) {
	verb := arguments[0]
	loaded = service.ShutdownContext(ctx, loaded, definition, verb)
	output, err := service.Prepare(ctx, loaded, definition, arguments)
	if refusal != nil {
		err = domain.CollectRefusals(err, refusal)
	}
	if err != nil {
		return nil, err
	}
	native, err := service.Registry.PrepareResult(service.Actions, definition.Command, verb, output)
	if err != nil {
		return nil, err
	}
	if native.Schema != resource.PrepareAssessmentSchemaV2 {
		return nil, fmt.Errorf("%w: exact resource mutations require a v2 native plan", resource.ErrResourcePlanInvalid)
	}
	local, ok := LocalAction(definition, native.Assessment.Action)
	if !ok {
		return nil, resource.ErrResourceActionUnknown
	}
	ingress, err := service.PrepareIngress(ctx, loaded, definition, verb)
	if err != nil {
		return nil, err
	}
	intent, err := service.PrepareStartupIntent(ctx, loaded, definition, verb)
	if err != nil {
		return nil, err
	}
	return &Operation{Action: Action{Loaded: loaded, Definition: definition, Local: local, Effect: native.Assessment.Effect},
		Verb: verb, Arguments: slices.Clone(arguments), Native: native, Ingress: ingress, Intent: intent}, nil
}

// ShutdownContext addresses the account a resource runtime runs as, which
// differs from the desired one until init applies a rename.
func (service *Service) ShutdownContext(ctx context.Context, loaded config.Loaded, definition resource.Definition, verb string) config.Loaded {
	if verb != definition.Shutdown {
		return loaded
	}
	return service.InstalledAccount(ctx, loaded)
}

func (operation *Operation) refreshBootstrap(ctx context.Context) error {
	if operation.Bootstrap == nil {
		return nil
	}
	return operation.Bootstrap.Refresh(ctx)
}

func (operation *Operation) bootstrapped(assessment domain.ActionAssessment) domain.ActionAssessment {
	if operation.Bootstrap == nil {
		return assessment
	}
	return operation.Bootstrap.Augment(assessment)
}

// Recheck assesses a handler without steps again after the confirmation of
// approved. It reports whether anything is left to change.
func (operation *Operation) Recheck(ctx context.Context, approved domain.ActionAssessment) (bool, error) {
	if err := operation.refreshBootstrap(ctx); err != nil {
		return false, fmt.Errorf("refresh bootstrap: %w", err)
	}
	fresh, err := operation.assess(ctx)
	if err != nil {
		return false, fmt.Errorf("refresh assessment: %w", err)
	}
	fresh = operation.bootstrapped(fresh)
	if fresh.Action != approved.Action {
		return false, fmt.Errorf("%w: resource action changed after confirmation", domain.ErrPlanStale)
	}
	if fresh.Changed && !slices.Equal(fresh.Consequences, approved.Consequences) {
		return false, fmt.Errorf("%w: resource consequences changed after confirmation", domain.ErrPlanStale)
	}
	return fresh.Changed, nil
}

func (operation *Operation) assess(ctx context.Context) (domain.ActionAssessment, error) {
	service := operation.Service()
	output, err := service.Prepare(ctx, operation.Loaded, operation.Definition, operation.Arguments)
	if err != nil {
		return domain.ActionAssessment{}, err
	}
	return service.Registry.AssessPrepareResult(service.Actions, operation.Definition.Command, operation.Verb, output)
}

// Run carries out the operation.
func (operation *Operation) Run(
	ctx context.Context,
	request domain.AdapterRequest,
	protectedInput io.Reader,
) (result domain.AdapterResult, diagnostics string, err error) {
	result = domain.AdapterResult{Schema: 1, OperationID: request.OperationID, Status: "error"}
	if protectedInput != nil {
		return result, "", errors.New("resource apply does not accept protected input")
	}
	if request.Adapter != "resource" || request.Action != operation.Local ||
		!slices.Equal(request.Arguments, operation.Arguments[1:]) {
		return result, "", errors.New("resource apply request does not match prepared action")
	}
	if err := resource.CheckHandler(operation.Definition.HandlerPath()); err != nil {
		return result, "", err
	}
	if operation.exact != nil {
		return operation.runExact(ctx, request)
	}
	if operation.Bootstrap != nil {
		if err := operation.Bootstrap.Apply(ctx); err != nil {
			return result, "", err
		}
		assessment, err := operation.assess(ctx)
		if err != nil {
			return result, "", err
		}
		local, ok := LocalAction(operation.Definition, assessment.Action)
		if !ok || local != operation.Local {
			return result, "", fmt.Errorf("%w: bootstrap changed resource action", domain.ErrPlanStale)
		}
		for _, consequence := range assessment.Consequences {
			if !slices.Contains(operation.Native.Assessment.Consequences, consequence) {
				return result, "", fmt.Errorf("%w: bootstrap changed resource consequences", domain.ErrPlanStale)
			}
		}
	}
	if !operation.skipHandler {
		runErr, err := operation.runHandler(ctx, request.OperationID)
		if err != nil {
			return result, "", err
		}
		if runErr != nil {
			if rollbackErr := operation.Ingress.Rollback(operation.Service(), operation.Action, request.OperationID); rollbackErr != nil {
				return result, "", fmt.Errorf("run resource handler: %w; owned ingress rollback failed: %v", runErr, rollbackErr)
			}
			if ctx.Err() != nil {
				return result, "", fmt.Errorf("run resource handler: %w", ctx.Err())
			}
			var exit *resource.HandlerExit
			if errors.As(runErr, &exit) {
				if operation.Effect == domain.ActionSession && exit.Code >= 0 {
					return result, "", &SessionExit{Code: exit.Code}
				}
				return result, "", fmt.Errorf("resource handler exited with status %d", exit.Code)
			}
			return result, "", fmt.Errorf("run resource handler: %w", runErr)
		}
	}
	if operation.verify != nil {
		if err := operation.verifyNative(ctx, *operation.verify); err != nil {
			return result, "", err
		}
	}
	if err := operation.Ingress.Apply(ctx, operation.Service(), operation.Action, request.OperationID); err != nil {
		return result, "", err
	}
	if err := operation.Intent.Commit(ctx, operation.Service()); err != nil {
		if operation.Ingress != nil && operation.Ingress.Up {
			if rollbackErr := operation.Ingress.Rollback(operation.Service(), operation.Action, request.OperationID); rollbackErr != nil {
				return result, "", fmt.Errorf("record startup intent: %w; owned ingress rollback failed: %v", err, rollbackErr)
			}
		}
		return result, "", err
	}
	result.Status = "ok"
	return result, "", nil
}

// runHandler returns the handler's own result in run; err says that it could
// not start.
func (operation *Operation) runHandler(ctx context.Context, operationID string) (run, err error) {
	service := operation.Service()
	environment := service.ApplyEnvironment(operation.Loaded, operation.Definition, operation.Local, operationID, operation.Effect)
	// A controller session acts for the operator on this computer, whichever
	// yard is selected. The wire side runs on the owner and gets no agent.
	if agent, ok := service.BaseEnvironment["SSH_AUTH_SOCK"]; ok && operation.Effect == domain.ActionSession &&
		slices.Contains(operation.Definition.ControllerSessions, operation.Verb) {
		environment["SSH_AUTH_SOCK"] = agent
	}
	if operation.verify != nil {
		steps, err := json.Marshal(operation.Native.Steps)
		if err != nil {
			return nil, err
		}
		environment["SUBYARD_RESOURCE_BINDING"] = operation.Native.Binding
		environment["SUBYARD_RESOURCE_STEPS"] = string(steps)
	}
	call := service.Call(operation.Definition, operation.Arguments, environment)
	if operation.Effect == domain.ActionSession {
		return service.Processes.Session(ctx, call)
	}
	owner, release, err := service.OwnerBarrier(ctx, operation.Loaded)
	if err != nil {
		return nil, err
	}
	defer release()
	call.OwnerLock = owner
	if operation.Output != nil {
		if err := operation.Output(&call); err != nil {
			return nil, err
		}
	}
	return service.Processes.Script(ctx, call), nil
}
