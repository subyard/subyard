package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"

	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func (bootstrap *initBootstrap) description() string {
	if bootstrap.profile != "" {
		return "create named yard definition from profile " + bootstrap.profile
	}
	return "create named yard definition with empty environment profiles and coding tools"
}

func availableSSHPort(port int) error {
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return listener.Close()
}

func (execution *initExecution) checkRegistration(ctx context.Context, service *setupService, nativeRequired bool) error {
	return execution.checkRegistrationLocked(ctx, service, nativeRequired, false)
}

func (execution *initExecution) checkRegistrationLocked(ctx context.Context, service *setupService, nativeRequired, locked bool) error {
	if execution.bootstrap == nil {
		return nil
	}
	if _, native := execution.platform.(setup.Platform); execution.bootstrap.profile != "" && !native {
		return nil
	}
	loaded := execution.loaded
	_, err := config.FindYardRegistrationFile(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
	if !errors.Is(err, config.ErrUnknownYard) {
		return fmt.Errorf("%w: named-yard registration is no longer absent", domain.ErrPlanStale)
	}
	if _, err := os.Lstat(execution.bootstrap.targetPath); !errors.Is(err, os.ErrNotExist) {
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
	if err := availableSSHPort(loaded.Context.SSHPort); err != nil {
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

func (execution *initExecution) publishRegistration(ctx context.Context, service *setupService) error {
	unlock, err := service.HoldRegistrations(ctx, execution.loaded)
	if err != nil {
		return err
	}
	defer unlock()
	return config.CreatePersistentFile(execution.loaded.Context.Paths.ConfigHome, execution.bootstrap.targetPath, execution.bootstrap.content, func() error {
		if err := execution.checkRegistrationLocked(ctx, service, true, true); err != nil {
			return err
		}
		return execution.checkInputs(ctx, true)
	})
}
