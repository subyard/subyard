package owners

import (
	"context"
	"errors"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
)

// Source reads the owner inventory of the installation that serves Loaded.
type Source struct {
	Service  Service
	Loaded   config.Loaded
	ReadOnly bool
	Selected *domain.Context
	// served adds each yard's condensed check for a controller.
	served bool
}

func (source Source) HostID(context.Context) (string, error) {
	hostID, pending, err := configsync.ResolveHostID(
		source.Loaded.Context.Paths.ConfigHome, source.Loaded.Environment,
	)
	if err != nil {
		return "", err
	}
	_ = pending // Before first setup this is the deterministic bootstrap candidate.
	return hostID, nil
}

func (source Source) Yards(context.Context) ([]domain.Context, error) {
	if source.Selected != nil {
		return []domain.Context{*source.Selected}, nil
	}
	names, err := config.YardNames(
		source.Loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		return nil, err
	}
	yards := make([]domain.Context, 0, len(names))
	for _, name := range names {
		loaded, err := source.Service.LoadYard(name, source.Loaded)
		if err != nil {
			home := source.Loaded.Context.Paths.ConfigHome
			if config.IsRetiredYardTemplate(err) {
				source.Service.WarnSkippedYard(name, config.Diagnose(home, err).Message("its registration is invalid or unavailable"))
				continue
			}
			return nil, YardLoadError(name, home, err)
		}
		if loaded.Context.AccessKind == domain.AccessLocal {
			yards = append(yards, loaded.Context)
		}
	}
	return yards, nil
}

func (source Source) Projects(ctx context.Context, yard domain.Context) ([]domain.ProjectRecord, error) {
	if source.ReadOnly {
		store, err := state.OpenProjectsReadOnly(yard.Paths.StateDir)
		if err != nil {
			return nil, err
		}
		return store.List(ctx)
	}
	store, err := state.OpenProjects(ctx, yard.Paths.StateDir)
	if err != nil {
		return nil, err
	}
	return store.List(ctx)
}

func (source Source) Runtime(
	ctx context.Context, yard domain.Context,
) (application.OwnerYardRuntime, error) {
	runtime, err := source.runtime(ctx, yard)
	// A yard's stable ID is served when its record is readable and no other
	// local yard shares it; controllers otherwise keep addressing the yard by
	// name.
	runtime.ID = yards.LocalID(yard)
	return runtime, err
}

func (source Source) runtime(
	ctx context.Context, yard domain.Context,
) (application.OwnerYardRuntime, error) {
	incusPort := source.Service.Incus()
	instance, err := incusPort.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return application.OwnerYardRuntime{State: "NOT_CREATED"}, nil
	}
	if err != nil {
		return application.OwnerYardRuntime{State: "UNKNOWN"}, nil
	}
	// Incus records the immutable fingerprint of the image actually used to
	// create the instance. Never substitute the desired input when it is absent.
	startState, waiting, err := application.StartAddressReadiness(instance, source.Service.LocalAddresses)
	if err != nil {
		return application.OwnerYardRuntime{}, err
	}
	role, service, pool, roleErr := source.Service.YardRole(yard, instance.Config["volatile.uuid"])
	if roleErr != nil {
		return application.OwnerYardRuntime{}, roleErr
	}
	var readiness *domain.OwnerYardReadiness
	if source.served {
		readiness = source.Service.ServedReadiness(yard, instance)
	}
	return application.OwnerYardRuntime{Role: role, Service: service, Pool: pool, State: instance.Status, Readiness: readiness,
		ResolvedYardImage: domain.ResolvedYardImage(instance.Config["volatile.base_image"]),
		StartState:        startState, WaitingForAddresses: waiting,
		DeferredPublications: ownerpublication.Deferred(instance)}, nil
}

func (service Service) Inventory(ctx context.Context, loaded config.Loaded) (domain.OwnerInventory, error) {
	return (application.OwnerInventoryBuilder{
		Source: Source{Service: service, Loaded: loaded}, Clock: service.Clock,
	}).Read(ctx)
}

func (service Service) InventoryReadOnly(ctx context.Context, loaded config.Loaded) (domain.OwnerInventory, error) {
	return (application.OwnerInventoryBuilder{
		Source: Source{Service: service, Loaded: loaded, ReadOnly: true}, Clock: service.Clock,
	}).Read(ctx)
}

// InventoryServed is the read-only inventory a controller requests, with
// the stable ID of each locally registered yard, so a controller can follow a
// later rename, and its last check.
func (service Service) InventoryServed(ctx context.Context, loaded config.Loaded) (domain.OwnerInventory, error) {
	return (application.OwnerInventoryBuilder{
		Source: Source{Service: service, Loaded: loaded, ReadOnly: true, served: true}, Clock: service.Clock,
	}).Read(ctx)
}
