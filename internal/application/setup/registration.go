package setup

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func (bootstrap *Draft) description() string {
	if bootstrap.Profile != "" {
		return "create named yard definition from profile " + bootstrap.Profile
	}
	return "create named yard definition with empty environment profiles and coding tools"
}

func AvailableSSHPort(port int) error {
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return listener.Close()
}

func (execution *Execution) checkRegistration(ctx context.Context, service *Service, nativeRequired bool) error {
	return execution.checkRegistrationLocked(ctx, service, nativeRequired, false)
}

func (execution *Execution) checkRegistrationLocked(ctx context.Context, service *Service, nativeRequired, locked bool) error {
	if execution.Bootstrap == nil {
		return nil
	}
	if _, native := execution.Platform.(Platform); execution.Bootstrap.Profile != "" && !native {
		return nil
	}
	loaded := execution.Loaded
	_, err := config.FindYardRegistrationFile(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
	if !errors.Is(err, config.ErrUnknownYard) {
		return fmt.Errorf("%w: named-yard registration is no longer absent", domain.ErrPlanStale)
	}
	if _, err := os.Lstat(execution.Bootstrap.TargetPath); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: named-yard registration target is no longer absent", domain.ErrPlanStale)
	}
	peers, err := service.Peers(loaded, locked)
	if err != nil {
		return err
	}
	for _, peer := range peers {
		if peer.SSHPort == loaded.Context.SSHPort || peer.IncusProject == loaded.Context.IncusProject || peer.Paths.HostBase == loaded.Context.Paths.HostBase {
			return fmt.Errorf("%w: named yard conflicts with registered yard %q", domain.ErrPlanStale, peer.YardName)
		}
	}
	if err := AvailableSSHPort(loaded.Context.SSHPort); err != nil {
		return fmt.Errorf("%w: planned owner-local SSH port is unavailable", domain.ErrPlanStale)
	}
	if service.Supplied {
		return nil // Synthetic platform owns its native observations.
	}
	incus := service.Incus()
	state, err := incus.ReconcileState(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName,
		loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], loaded.Context.IncusBridge)
	if err != nil {
		if !nativeRequired {
			return nil // Incus enrollment is an approved prerequisite, before publication.
		}
		return fmt.Errorf("inspect new named-yard namespace: %w", err)
	}
	if state.ProjectFound || state.InstanceFound || state.VolumeFound {
		return fmt.Errorf("%w: new named-yard Incus namespace already exists; preserve existing resources", domain.ErrPlanStale)
	}
	return nil
}

func (execution *Execution) PublishRegistration(ctx context.Context, service *Service) error {
	unlock, err := service.HoldRegistrations(ctx, execution.Loaded)
	if err != nil {
		return err
	}
	defer unlock()
	return config.CreatePersistentFile(execution.Loaded.Context.Paths.ConfigHome, execution.Bootstrap.TargetPath, execution.Bootstrap.Content, func() error {
		if err := execution.checkRegistrationLocked(ctx, service, true, true); err != nil {
			return err
		}
		return execution.checkInputs(ctx, true)
	})
}
