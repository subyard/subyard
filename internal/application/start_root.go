package application

import (
	"context"
	"errors"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// StartRoot lists what starting a yard does as root on the host. It is the only
// rule for that. weight is the VM CPU weight the start will configure, "" when it
// keeps the instance's own. starts is false for a running yard that stays up: its
// CPU weight then needs root only when it is not in force. networkManagerActive is
// nil for a start that reads NetworkManager's settings as the user.
func StartRoot(ctx context.Context, incus any, yard domain.Context, instance ports.InstanceInfo, weight string, starts bool,
	networkManagerActive func(context.Context) (bool, error)) ([]string, error) {
	var steps []string
	if networkManagerActive != nil {
		active, err := networkManagerActive(ctx)
		if err != nil {
			return nil, err
		}
		if active {
			steps = append(steps, "read NetworkManager's settings")
		}
	}
	configured := instance.Config["user.subyard.vm_cpu_weight"]
	if weight == "" {
		weight = configured
	}
	if weight == "" {
		return steps, nil
	}
	if !starts && weight == configured {
		scheduler, ok := incus.(interface {
			VMCPUConverged(context.Context, string, string, bool) (bool, error)
		})
		if !ok {
			return nil, errors.New("native VM host CPU scheduling is unavailable")
		}
		if ready, err := scheduler.VMCPUConverged(ctx, yard.IncusProject, yard.YardInstanceName, false); err != nil || ready {
			return steps, err
		}
	}
	return append(steps, "apply the VM CPU weight"), nil
}
