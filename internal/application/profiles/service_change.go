package profiles

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
)

// ServiceChange is one planned change of an infrastructure service. Except for
// a registration, a yard command runs between its begin and its finish.
type ServiceChange struct {
	Selection   *ServiceSelection
	action      string
	owner, pool string
	// replaced is a registration left by a runtime that is gone, and repaired
	// one of this runtime under a previous owner identity.
	replaced     *ServiceSelection
	repaired     *ownerservice.Registration
	resumeSource string
}

// PrepareServiceRegistration plans the register or install of selected, whose
// record is still open.
func (service *Service) PrepareServiceRegistration(ctx context.Context, loaded config.Loaded, selected ServiceSelection, action, owner, pool string) (*ServiceChange, error) {
	id, registry := selected.Definition.InfrastructureService.ID, selected.Registry
	change := &ServiceChange{Selection: &selected, action: action, owner: owner}
	var record ownerservice.Registration
	before, resolveErr := registry.Resolve(owner, id, pool)
	if action == "register" {
		records, listErr := registry.List(id)
		if listErr != nil {
			return nil, listErr
		}
		for _, candidate := range records {
			if candidate.Pool == pool || pool == "" && len(records) == 1 {
				before, resolveErr = candidate, nil
				break
			}
		}
	}
	if resolveErr != nil && !serviceAbsent(resolveErr) {
		return nil, resolveErr
	}
	if resolveErr == nil {
		record = before
		pool = record.Pool
		if record.Yard != loaded.Context.YardName {
			return nil, domain.ErrPlanStale
		}
		if action == "install" {
			stale := selected
			stale.Record, stale.Gone = record, true
			gone, err := service.ServiceInstanceGone(ctx, loaded, &stale)
			if err != nil {
				return nil, err
			}
			if gone {
				change.replaced, record = &stale, ownerservice.Registration{}
			}
		}
	} else if pool == "" {
		pool = "default"
	}
	change.pool = pool
	if record.Generation == "" {
		generation, err := ownerservice.NewGeneration()
		if err != nil {
			return nil, err
		}
		record = ownerservice.Registration{Public: ownerservice.Public{SchemaVersion: 1, Owner: owner, Service: id, Pool: pool, Yard: loaded.Context.YardName, Project: loaded.Context.IncusProject, Instance: loaded.Context.YardInstanceName, Generation: generation}}
	}
	selected.Record = record
	if action == "install" && record.UUID == "" {
		native, err := service.Incus.ReconcileState(ctx, record.Project, record.Instance, loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], loaded.Context.IncusBridge)
		if err != nil {
			return nil, err
		}
		if native.InstanceFound {
			if _, _, err := service.ServiceRuntime(ctx, loaded, selected.Definition); err != nil {
				return nil, err
			}
		}
	}
	if action == "register" {
		uuid, ownership, err := service.ServiceRuntime(ctx, loaded, selected.Definition)
		if err != nil {
			return nil, err
		}
		if resolveErr == nil && (uuid != record.UUID || ownership != record.Ownership) {
			return nil, domain.ErrPlanStale
		}
		selected.Record.UUID, selected.Record.Ownership = uuid, ownership
		if record.Owner != owner {
			change.repaired = &before
			generation, err := ownerservice.NewGeneration()
			if err != nil {
				return nil, err
			}
			selected.Record.Owner, selected.Record.Generation = owner, generation
		}
	}
	return change, nil
}

// PrepareServiceCommand plans another change of a registered service. A remove
// whose instance is gone leaves only the registration to remove.
func (service *Service) PrepareServiceCommand(ctx context.Context, loaded config.Loaded, selection *ServiceSelection, action, owner, pool string) (*ServiceChange, error) {
	change := &ServiceChange{Selection: selection, action: action, owner: owner, pool: pool}
	if action == "remove" {
		var err error
		if selection.Gone, err = service.ServiceInstanceGone(ctx, loaded, selection); err != nil || selection.Gone {
			return change, err
		}
	}
	if err := service.CheckServiceSelection(ctx, loaded, selection); err != nil {
		return nil, err
	}
	if handler := selection.Definition.InfrastructureService.BindingHandler; action == "start" && handler != "" {
		source, err := os.ReadFile(filepath.Join(selection.Definition.Root, handler))
		if err != nil {
			return nil, err
		}
		change.resumeSource = appoperation.StateDigest(source)
	}
	return change, nil
}

func serviceAbsent(err error) bool {
	var absent *ownerservice.ResolutionError
	return errors.As(err, &absent) && absent.Code == "service_absent"
}

// RegistrationPending says that the registration changes whatever the yard needs.
func (change *ServiceChange) RegistrationPending() bool {
	selection := change.Selection
	return change.action == "remove" || change.action == "install" && (selection.Record.UUID == "" || selection.Registry.Published(selection.Record, selection.Publication) != nil)
}

// StateBinding identifies the approved change around its yard command.
func (change *ServiceChange) StateBinding(lifecycle string) string {
	return appoperation.StateDigest(struct {
		Service      ownerservice.Registration
		Lifecycle    string
		ResumeSource string
	}{change.Selection.Record, lifecycle, change.resumeSource})
}

// OperationStep is the registration step; pending is what RegistrationPending
// was when the change was planned.
func (change *ServiceChange) OperationStep(pending bool) domain.OperationStep {
	step := change.Selection.OperationStep()
	if pending {
		step.Decision = domain.StepApply
		step.Desired = "registered exact infrastructure runtime"
	}
	if change.replaced != nil {
		old := change.replaced.OperationStep()
		step.Observed = old.Observed + ": " + old.Target
	}
	switch change.action {
	case "remove":
		step.Desired = "exact service registration and publication absent"
	case "register":
		step.Desired = "registered infrastructure service; existing runtime and leases retained"
		if change.repaired != nil {
			step.Observed = fmt.Sprintf("previous owner=%s registration_generation=%s; native installation and UUID verified", change.repaired.Owner, change.repaired.Generation)
		}
	}
	return step
}

// checkServiceRuntime refuses a runtime other than the registered one.
func (service *Service) checkServiceRuntime(ctx context.Context, loaded config.Loaded, selection *ServiceSelection) error {
	uuid, ownership, err := service.ServiceRuntime(ctx, loaded, selection.Definition)
	if err == nil && (uuid != selection.Record.UUID || ownership != selection.Record.Ownership) {
		err = domain.ErrPlanStale
	}
	return err
}

// RegisterService publishes the approved registration of a running service.
func (service *Service) RegisterService(ctx context.Context, loaded config.Loaded, change *ServiceChange) error {
	selection := change.Selection
	if err := service.CheckServiceOwner(selection.Record.Owner); err != nil {
		return err
	}
	if err := service.checkServiceRuntime(ctx, loaded, selection); err != nil {
		return err
	}
	if change.repaired == nil {
		return selection.publish()
	}
	if err := selection.Registry.RepairOwner(*change.repaired, selection.Record); err != nil {
		return err
	}
	return selection.Registry.Publish(selection.Record, selection.Publication)
}

func (selection *ServiceSelection) publish() error {
	if err := selection.Registry.Save(selection.Record); err != nil {
		return err
	}
	return selection.Registry.Publish(selection.Record, selection.Publication)
}

// BeginServiceChange refuses a service that no longer is the planned one.
func (service *Service) BeginServiceChange(ctx context.Context, loaded config.Loaded, change *ServiceChange) error {
	if err := service.CheckServiceOwner(change.owner); err != nil {
		return err
	}
	selection := change.Selection
	if change.action != "install" {
		return service.CheckServiceSelection(ctx, loaded, selection)
	}
	current, resolveErr := selection.Registry.Resolve(change.owner, selection.Record.Service, change.pool)
	switch {
	case change.replaced != nil:
		return service.RequireServiceInstanceGone(ctx, loaded, change.replaced)
	case selection.Record.UUID == "":
		if !serviceAbsent(resolveErr) {
			return domain.ErrPlanStale
		}
		return nil
	case resolveErr != nil || current != selection.Record:
		return domain.ErrPlanStale
	}
	return service.checkServiceRuntime(ctx, loaded, selection)
}

// FinishServiceChange records what the yard command achieved. loaded is the
// yard as it is now.
func (service *Service) FinishServiceChange(ctx context.Context, loaded config.Loaded, change *ServiceChange) error {
	selection := change.Selection
	switch change.action {
	case "install":
		uuid, ownership, err := service.ServiceRuntime(ctx, loaded, selection.Definition)
		if err != nil {
			return err
		}
		if selection.Record.UUID != "" && (selection.Record.UUID != uuid || selection.Record.Ownership != ownership) {
			return domain.ErrPlanStale
		}
		selection.Record.UUID, selection.Record.Ownership = uuid, ownership
		if change.replaced != nil {
			if err := selection.Registry.Remove(change.replaced.Record, selection.Publication); err != nil {
				return err
			}
		}
		return selection.publish()
	case "start":
		return service.ApplyServiceBinding(ctx, selection, change.resumeSource, "", true)
	case "remove":
		if _, err := selection.Registry.Resolve(change.owner, selection.Record.Service, change.pool); !serviceAbsent(err) {
			return selection.Registry.Remove(selection.Record, selection.Publication)
		}
	}
	return nil
}
