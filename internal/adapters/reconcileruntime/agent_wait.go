package reconcileruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

const (
	vmAgentBudget        = 10 * time.Minute
	vmAgentProbeTimeout  = 5 * time.Second
	vmAgentProbeInterval = time.Second
	vmAgentStoppedWindow = 30 * time.Second
)

func (runtime Runtime) ensureNetworkPolicy(ctx context.Context) error {
	// Another command may have changed the policy since the network-policy stage;
	// applying it can restart a VM whose CPU weight only root can set.
	if runtime.AuthorizeRoot != nil {
		if err := runtime.authorizeRoot(ctx, runtime.networkPolicyRoot(ctx)); err != nil {
			return err
		}
	}
	return runtime.ensureNetworkPolicyWith(ctx, runtime.NetworkPolicy.Ensure)
}

// ensureNetworkPolicyWith applies the network policy with ensure and waits
// for the agent of a running VM yard that it may have restarted.
func (runtime Runtime) ensureNetworkPolicyWith(ctx context.Context, ensure func(context.Context, yardnetwork.Yard) error) error {
	if err := ensure(ctx, runtime.networkPolicyYard()); err != nil || runtime.Yard.YardKind != domain.YardVM {
		return err
	}
	instance, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return nil
	}
	if err != nil || !strings.EqualFold(instance.Status, "running") {
		return err
	}
	return runtime.waitVMAgent(ctx, vmAgentBudget, vmAgentProbeTimeout, vmAgentProbeInterval, vmAgentStoppedWindow)
}

// Follow incus_wait_instance_agent (scripts/lib/host.sh:131-163). Native exec
// may finish draining its streams after its probe context is cancelled.
func (runtime Runtime) waitVMAgent(ctx context.Context, budget, probeTimeout, interval, stoppedWindow time.Duration) error {
	deadline, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	project, name := runtime.Yard.IncusProject, runtime.Yard.YardInstanceName
	var stoppedSince time.Time
	var lastProbe error
	for deadline.Err() == nil {
		probe, cancelProbe := context.WithTimeout(deadline, probeTimeout)
		_, err := runtime.Executor.Exec(probe, project, name, ports.InstanceExecRequest{Command: []string{"true"}})
		cancelProbe()
		if err != nil {
			lastProbe = err
		}
		if deadline.Err() != nil {
			break
		}
		if err == nil {
			return nil
		}
		instance, err := runtime.Incus.Instance(deadline, project, name)
		if deadline.Err() == nil && err == nil && strings.EqualFold(instance.Status, "stopped") {
			if stoppedSince.IsZero() {
				stoppedSince = time.Now()
			}
			if time.Since(stoppedSince) >= stoppedWindow {
				return fmt.Errorf("instance '%s' stopped and is not booting (its last boot log: incus info %s --project %s --show-log)", name, name, project)
			}
		} else {
			stoppedSince = time.Time{}
		}
		select {
		case <-deadline.Done():
		case <-time.After(interval):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if lastProbe == nil {
		lastProbe = deadline.Err()
	}
	return fmt.Errorf("instance '%s' guest agent did not become ready within %s: %w", name, budget, lastProbe)
}
