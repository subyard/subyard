package profiles

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
)

// ServiceSelection is one registered infrastructure service.
type ServiceSelection struct {
	Definition  profile.Definition
	Record      ownerservice.Registration
	Registry    ownerservice.Registry
	Publication string
	Gone        bool // The recorded instance no longer exists; only the registration is left.
}

// ServiceRuntimeUnproven is a runtime read that succeeded but does not prove
// the declared owner; a failed read is returned as it is.
type ServiceRuntimeUnproven string

func (finding ServiceRuntimeUnproven) Error() string { return string(finding) }

// ServiceRuntime checks native installation ownership and UUID; a matching name,
// enabled setting, profile or reachable broker cannot authorize registration.
func (service *Service) ServiceRuntime(ctx context.Context, loaded config.Loaded, definition profile.Definition) (string, string, error) {
	if loaded.Context.AccessKind != domain.AccessLocal || !definition.InfrastructureService.Matches(loaded.Environment) {
		return "", "", ServiceRuntimeUnproven("runtime does not match its declared infrastructure service")
	}
	state, err := service.Incus.ReconcileState(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName, loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], loaded.Context.IncusBridge)
	if err != nil {
		return "", "", err
	}
	project, id := state.ProjectConfig, yards.LocalID(loaded.Context)
	if !state.InstanceFound || !serviceProjectOwned(state, loaded) || state.Instance.Config["user.subyard.managed"] != "true" || !domain.YardMarkerOwned(state.Instance.Config, "user.subyard.name", loaded.Context.YardName, id) {
		return "", "", ServiceRuntimeUnproven("service runtime ownership is unproven")
	}
	uuid := state.Instance.Config["volatile.uuid"]
	if uuid == "" || project["user.subyard.installation"] == domain.AdoptedInstallation && project["user.subyard.adopted_uuid"] != uuid {
		return "", "", ServiceRuntimeUnproven("service runtime UUID is unproven")
	}
	ownership := map[string]string{}
	for _, key := range []string{"user.subyard.installation", "user.subyard.adopted_uuid", "user.subyard.operator_uid", "user.subyard.data_home", "user.subyard.config_home", "user.subyard.yard_name", "user.subyard.instance_name", "user.subyard.bridge"} {
		ownership[key] = project[key]
	}
	return uuid, appoperation.StateDigest(ownership), nil
}

func serviceProjectOwned(state ports.ReconcileState, loaded config.Loaded) bool {
	project := state.ProjectConfig
	return state.ProjectFound && (project["user.subyard.installation"] == "1" || project["user.subyard.installation"] == domain.AdoptedInstallation) && project["user.subyard.operator_uid"] == strconv.Itoa(os.Getuid()) && project["user.subyard.data_home"] == loaded.Context.Paths.DataHome && project["user.subyard.config_home"] == loaded.Context.Paths.ConfigHome && domain.YardMarkerOwned(project, "user.subyard.yard_name", loaded.Context.YardName, yards.LocalID(loaded.Context)) && project["user.subyard.instance_name"] == loaded.Context.YardInstanceName
}

// OperationStep verifies the registration before any effect.
func (selection *ServiceSelection) OperationStep() domain.OperationStep {
	record := selection.Record
	target := fmt.Sprintf("owner=%s service=%s pool=%s project=%s instance=%s runtime_uuid=%s registration_generation=%s", record.Owner, record.Service, record.Pool, record.Project, record.Instance, record.UUID, record.Generation)
	observed := "captured infrastructure service binding"
	if selection.Gone {
		observed = "registration whose recorded instance is gone"
	}
	return domain.OperationStep{ID: "service", Target: target, Observed: observed, Desired: "same owner runtime and registration", Decision: domain.StepConditional, Preconditions: []string{"registration generation, native UUID and installation ownership are unchanged"}, Verify: "verify the exact owner service registration before effects", Consequence: target}
}

func (service *Service) checkServiceRecord(selection *ServiceSelection) error {
	owner, err := service.InstallationOwner()
	if err != nil {
		return err
	}
	if owner != selection.Record.Owner {
		return fmt.Errorf("%w: service owner identity changed", domain.ErrPlanStale)
	}
	current, err := selection.Registry.Resolve(selection.Record.Owner, selection.Record.Service, selection.Record.Pool)
	if err != nil || current != selection.Record {
		return fmt.Errorf("%w: infrastructure service registration changed", domain.ErrPlanStale)
	}
	return nil
}

// CheckServiceSelection refuses a service whose registration or runtime changed.
func (service *Service) CheckServiceSelection(ctx context.Context, loaded config.Loaded, selection *ServiceSelection) error {
	if err := service.checkServiceRecord(selection); err != nil {
		return err
	}
	current := selection.Record
	uuid, ownership, err := service.ServiceRuntime(ctx, loaded, selection.Definition)
	if err != nil {
		return err
	}
	if uuid != current.UUID || ownership != current.Ownership || loaded.Context.IncusProject != current.Project || loaded.Context.YardInstanceName != current.Instance {
		return fmt.Errorf("%w: infrastructure service runtime changed", domain.ErrPlanStale)
	}
	return nil
}

// CheckServiceOwner refuses an installation with another identity.
func (service *Service) CheckServiceOwner(expected string) error {
	actual, err := service.InstallationOwner()
	if err != nil {
		return err
	}
	if actual != expected {
		return domain.ErrPlanStale
	}
	return nil
}

// ServiceInstanceGone proves that a registration outlived its instance, as
// after a teardown that failed late. Only complete Incus reads prove it: the
// project is absent or still this yard's, and no instance has the recorded UUID.
func (service *Service) ServiceInstanceGone(ctx context.Context, loaded config.Loaded, selection *ServiceSelection) (bool, error) {
	if err := service.checkServiceRecord(selection); err != nil {
		return false, err
	}
	record := selection.Record
	if loaded.Context.AccessKind != domain.AccessLocal {
		return false, nil
	}
	state, err := service.Incus.ReconcileState(ctx, record.Project, record.Instance, loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], loaded.Context.IncusBridge)
	if err != nil {
		return false, err
	}
	if state.ProjectFound && (record.Project != loaded.Context.IncusProject || record.Instance != loaded.Context.YardInstanceName || !serviceProjectOwned(state, loaded)) {
		return false, nil
	}
	instances, err := service.Incus.ListInstances(ctx)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(instances, func(instance ports.InstanceInfo) bool {
		uuid := instance.Config["volatile.uuid"]
		return uuid == record.UUID || uuid == "" && instance.Project == record.Project
	}), nil
}

// RequireServiceInstanceGone refuses a service whose recorded instance came back.
func (service *Service) RequireServiceInstanceGone(ctx context.Context, loaded config.Loaded, selection *ServiceSelection) error {
	gone, err := service.ServiceInstanceGone(ctx, loaded, selection)
	if err == nil && !gone {
		err = fmt.Errorf("%w: infrastructure service runtime changed", domain.ErrPlanStale)
	}
	return err
}

// ServiceBinding is what the service's own handler says an operation affects.
type ServiceBinding struct {
	Schema  int      `json:"schema_version"`
	Binding string   `json:"binding"`
	Facts   []string `json:"facts"`
}

// Observation and mutation execute the same opened, bounded handler bytes.
func (service *Service) runServiceBinding(ctx context.Context, selection *ServiceSelection, expectedSource string, output io.Writer, arguments ...string) (string, error) {
	handler := selection.Definition.InfrastructureService.BindingHandler
	if handler == "" {
		return "", nil
	}
	digest := ""
	err := service.Processes.ServiceBinding(ctx, filepath.Join(selection.Definition.Root, handler),
		append([]string{"--project", selection.Record.Project, "--instance", selection.Record.Instance}, arguments...),
		resource.EnvironmentList(service.BaseEnvironment), output, func(source []byte) error {
			digest = appoperation.StateDigest(source)
			if expectedSource != "" && digest != expectedSource {
				return domain.ErrPlanStale
			}
			return nil
		})
	var exit *resource.HandlerExit
	switch {
	case err == nil:
		return digest, nil
	case !errors.As(err, &exit):
		return "", err
	case len(arguments) == 0:
		return "", errors.New("service operation binding unavailable")
	case exit.Code == 75:
		return "", domain.ErrPlanStale
	}
	return "", fmt.Errorf("service operation fencing unavailable; run yard service update %s before retrying", selection.Record.Service)
}

// ObserveServiceBinding reads the binding and the digest of the handler that gave it.
func (service *Service) ObserveServiceBinding(ctx context.Context, selection *ServiceSelection) (ServiceBinding, string, error) {
	var binding ServiceBinding
	output := &childwork.BoundedOutput{Limit: 16384}
	source, err := service.runServiceBinding(ctx, selection, "", output)
	if err != nil || source == "" {
		return binding, "", err
	}
	decoder := json.NewDecoder(bytes.NewReader(output.Bytes()))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&binding) != nil || decoder.Decode(new(any)) != io.EOF || binding.Schema != 1 || len(binding.Binding) != 64 || strings.ToLower(binding.Binding) != binding.Binding || len(binding.Facts) > 128 {
		return binding, "", errors.New("invalid service operation binding")
	}
	if _, err := hex.DecodeString(binding.Binding); err != nil {
		return binding, "", errors.New("invalid service operation binding")
	}
	for _, fact := range binding.Facts {
		if len(fact) > 512 || strings.ContainsAny(fact, "\x00\x1b\r\n") {
			return binding, "", errors.New("unsafe service operation fact")
		}
	}
	return binding, source, nil
}

// ApplyServiceBinding fences an operation at its binding, or resumes the service.
func (service *Service) ApplyServiceBinding(ctx context.Context, selection *ServiceSelection, source, binding string, resume bool) error {
	arguments := []string{"--apply-binding", binding}
	if resume {
		arguments = []string{"--resume"}
	}
	_, err := service.runServiceBinding(ctx, selection, source, io.Discard, arguments...)
	return err
}

// UnregisterService removes the registration of a service whose instance is gone.
func (service *Service) UnregisterService(ctx context.Context, loaded config.Loaded, selection *ServiceSelection) error {
	if err := service.RequireServiceInstanceGone(ctx, loaded, selection); err != nil {
		return err
	}
	return selection.Registry.Remove(selection.Record, selection.Publication)
}
