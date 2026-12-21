package projects

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// CaptureOwner captures the registration during preparation without creating locks or state.
// Execute checks it again under the host mutation lock after confirmation.
func (service Service) CaptureOwner(ctx context.Context, execution *Execution) error {
	yard := execution.Loaded.Context
	if yard.AccessKind != domain.AccessRemote {
		return nil
	}
	root := filepath.Join(yard.Paths.DataHome, "owner-inventory")
	connections, err := (ownerinventory.Connections{Root: root}).ListReadOnly()
	if err != nil {
		return err
	}
	for _, connection := range connections {
		if connection.Destination != yard.OwnerEndpoint {
			continue
		}
		if err := service.checkOwnerRoute(ctx, execution, connection); err != nil {
			return err
		}
		execution.OwnerConnection = &connection
		return nil
	}
	if strings.HasPrefix(filepath.Clean(yard.Paths.StateDir), filepath.Join(root, "routing")+string(filepath.Separator)) {
		return fmt.Errorf("%w: owner project route is no longer registered", domain.ErrPlanStale)
	}
	return nil
}

func (service Service) checkOwnerRoute(ctx context.Context, execution *Execution, connection ownerinventory.Connection) error {
	yard := execution.Loaded.Context
	root := filepath.Join(yard.Paths.DataHome, "owner-inventory")
	if !strings.HasPrefix(filepath.Clean(yard.Paths.StateDir), filepath.Join(root, "routing")+string(filepath.Separator)) {
		return nil
	}
	effective, err := service.Owners.EffectiveConnection(ctx, execution.Loaded, connection)
	if err != nil {
		return fmt.Errorf("%w: revalidate owner project route: %v", domain.ErrPlanStale, err)
	}
	if yard.OwnerEndpoint != connection.Destination ||
		yard.Paths.StateDir != filepath.Join(root, "routing", connection.HostID, yard.OwnerYardName, "projects") ||
		effective.Yards[yard.OwnerYardName].SSHHost != yard.SSHHost {
		return fmt.Errorf("%w: owner project route changed; prepare the command again", domain.ErrPlanStale)
	}
	return nil
}

// BeginMutation revalidates the owner and role under the owner's host lock,
// which the returned function releases.
func (service Service) BeginMutation(ctx context.Context, execution *Execution) (func(), error) {
	release := func() {}
	if execution != nil && execution.OwnerConnection != nil {
		store := ownerinventory.Connections{Root: filepath.Join(execution.Loaded.Context.Paths.DataHome, "owner-inventory")}
		var err error
		release, err = store.BeginHostMutation(ctx, *execution.OwnerConnection)
		if err != nil {
			return nil, fmt.Errorf("revalidate project owner: %w", err)
		}
		// The lease guards the persisted owner. Compatibility route metadata
		// remains in its registration, so validate that effective route again.
		if err := service.checkOwnerRoute(ctx, execution, *execution.OwnerConnection); err != nil {
			release()
			return nil, err
		}
	}
	if err := service.RecheckRole(ctx, execution); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (service Service) RecheckRole(ctx context.Context, execution *Execution) error {
	if execution == nil || !execution.RequiresProjects {
		return nil
	}
	if execution.Loaded.Context.AccessKind == domain.AccessRemote {
		_, err := service.OwnerState(ctx, execution.Loaded.Context, []string{"check-role"})
		if err != nil {
			return fmt.Errorf("recheck project yard role on owner: %w", err)
		}
		return nil
	}
	fresh, err := service.Owners.LoadYard(execution.Loaded.Context.YardName, execution.Loaded)
	if err != nil {
		return fmt.Errorf("recheck project yard role: %w", err)
	}
	if err := RequireRole(fresh); err != nil {
		return err
	}
	if execution.RequiresActiveTarget && execution.Record.Target != "" {
		return ValidateTarget(service.RepositoryRoot, fresh, execution.Record.Target)
	}
	return nil
}
