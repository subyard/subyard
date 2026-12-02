package reconcileruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

type vmAgentFixture struct {
	*testkit.Incus
	probe         func(context.Context, int) error
	state         func(int) (string, error)
	probes, reads int
}

func (fixture *vmAgentFixture) Exec(ctx context.Context, project, name string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if !slices.Equal(request.Command, []string{"true"}) {
		return fixture.Incus.Exec(ctx, project, name, request)
	}
	fixture.probes++
	return ports.InstanceExecResult{}, fixture.probe(ctx, fixture.probes)
}

func (fixture *vmAgentFixture) Instance(_ context.Context, _, _ string) (ports.InstanceInfo, error) {
	fixture.reads++
	status, err := fixture.state(fixture.reads)
	return ports.InstanceInfo{Type: domain.YardVM, Status: status}, err
}

func vmAgentFixtureRuntime(fixture *vmAgentFixture) Runtime {
	return Runtime{Incus: fixture, Executor: fixture, Yard: domain.Context{
		YardKind: domain.YardVM, IncusProject: "subyard", YardInstanceName: "yard",
	}}
}

func TestVMAgentWaitProbesBeforeReadingState(t *testing.T) {
	fixture := &vmAgentFixture{
		probe: func(context.Context, int) error { return nil },
		state: func(int) (string, error) { t.Fatal("state read before the ready probe"); return "", nil },
	}
	err := vmAgentFixtureRuntime(fixture).waitVMAgent(context.Background(), time.Second, 20*time.Millisecond, time.Millisecond, 20*time.Millisecond)
	if err != nil || fixture.probes != 1 || fixture.reads != 0 {
		t.Fatalf("ready wait: error=%v probes=%d state reads=%d", err, fixture.probes, fixture.reads)
	}
}

func TestVMAgentWaitRetriesProbeFailures(t *testing.T) {
	failures := []error{
		errors.New("VM agent isn't currently running"),
		errors.New("Failed to connect to the agent"),
		errors.New("Instance is not running"),
		context.DeadlineExceeded,
		errors.New("arbitrary exec error"),
	}
	fixture := &vmAgentFixture{
		probe: func(ctx context.Context, call int) error {
			if call > len(failures) {
				return nil
			}
			err := failures[call-1]
			if err == context.DeadlineExceeded {
				<-ctx.Done()
				return ctx.Err()
			}
			return err
		},
		state: func(int) (string, error) { return "Running", nil },
	}
	err := vmAgentFixtureRuntime(fixture).waitVMAgent(context.Background(), time.Second, 5*time.Millisecond, time.Millisecond, 20*time.Millisecond)
	if err != nil || fixture.probes != 6 || fixture.reads != 5 {
		t.Fatalf("retry wait: error=%v probes=%d state reads=%d", err, fixture.probes, fixture.reads)
	}
}

func TestVMAgentWaitResetsStoppedWindow(t *testing.T) {
	for _, status := range []string{"Running", "unreadable"} {
		t.Run(status, func(t *testing.T) {
			fixture := &vmAgentFixture{
				probe: func(ctx context.Context, call int) error {
					if call == 4 {
						return nil
					}
					if call == 3 {
						<-ctx.Done() // Separate STOPPED observations by more than the window.
					}
					return errors.New("agent offline")
				},
				state: func(call int) (string, error) {
					if call != 2 {
						return "Stopped", nil
					}
					if status == "unreadable" {
						return "", errors.New("state unavailable")
					}
					return status, nil
				},
			}
			err := vmAgentFixtureRuntime(fixture).waitVMAgent(context.Background(), time.Second, 20*time.Millisecond, time.Millisecond, 10*time.Millisecond)
			if err != nil || fixture.probes != 4 || fixture.reads != 3 {
				t.Fatalf("interrupted STOPPED window: error=%v probes=%d state reads=%d", err, fixture.probes, fixture.reads)
			}
		})
	}
}

func TestVMAgentWaitEndsOnHeldStoppedStateOrBudget(t *testing.T) {
	probeErr := errors.New("agent offline")
	for _, status := range []string{"Stopped", "Running"} {
		t.Run(status, func(t *testing.T) {
			fixture := &vmAgentFixture{
				probe: func(context.Context, int) error { return probeErr },
				state: func(int) (string, error) { return status, nil },
			}
			budget := 100 * time.Millisecond
			if status == "Stopped" {
				budget = 10 * time.Second
			}
			err := vmAgentFixtureRuntime(fixture).waitVMAgent(context.Background(), budget, 5*time.Millisecond, time.Millisecond, 10*time.Millisecond)
			if status == "Stopped" {
				const detail = "instance 'yard' stopped and is not booting (its last boot log: incus info yard --project subyard --show-log)"
				if err == nil || err.Error() != detail {
					t.Fatalf("held STOPPED wait: %v", err)
				}
			} else if !errors.Is(err, probeErr) || !strings.Contains(err.Error(), "within 100ms") {
				t.Fatalf("budget wait lost the last probe error: %v", err)
			}
		})
	}
}

func TestVMAgentWaitReturnsParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture := &vmAgentFixture{
		probe: func(probe context.Context, _ int) error {
			cancel()
			<-probe.Done()
			return fmt.Errorf("probe: %w", probe.Err())
		},
		state: func(int) (string, error) { t.Fatal("state read after cancellation"); return "", nil },
	}
	err := vmAgentFixtureRuntime(fixture).waitVMAgent(ctx, time.Second, 20*time.Millisecond, time.Millisecond, 20*time.Millisecond)
	if err != context.Canceled || fixture.probes != 1 || fixture.reads != 0 {
		t.Fatalf("cancelled wait: error=%v probes=%d state reads=%d", err, fixture.probes, fixture.reads)
	}
}
