package testvmsruntime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// A killed `incus stop --force` client leaves its server-side stop running; the
// broker must await that operation instead of judging the state at once.
func TestForceStopAwaitsTheIncusStopOperation(t *testing.T) {
	const stopping = `{"id":"op-stop","description":"Stopping instance","status_code":103,` +
		`"resources":{"instances":["/1.0/instances/e2e-vm-1?project={project}"]}}`
	for _, scenario := range []struct {
		name string
		// polls is how many operation reads still show the stop in progress; -1 never ends.
		polls      int
		operations string
		killed     bool
		// stateLeads reports STOPPED one read before the operation ends.
		stateLeads bool
		// failedReads is how many operation reads after the force stop fail.
		failedReads int
		wantSleeps  int
		wantOutcome string
		wantError   []string
	}{
		{name: "client killed while Incus finishes the stop", polls: 3, operations: stopping, killed: true, wantSleeps: 3},
		{name: "stop finished with the client", polls: 0, operations: stopping},
		{name: "state stops before its operation ends", polls: 2, operations: stopping, killed: true,
			stateLeads: true, wantSleeps: 2},
		{name: "operation read fails under host pressure", polls: 3, operations: stopping, killed: true,
			failedReads: 2, wantSleeps: 5},
		{name: "no operation stops the instance", polls: -1, operations: "", wantOutcome: "error",
			wantError: []string{`stop could not be verified after force; state="RUNNING"`, "no Incus operation is in progress for it"}},
		{name: "operation on another instance", polls: -1, wantOutcome: "error",
			operations: `{"id":"op-other","description":"Stopping instance","status_code":103,"resources":{"instances":["/1.0/instances/e2e-vm-10"]}}`,
			wantError:  []string{"no Incus operation is in progress for it"}},
		{name: "finished operation", polls: -1, wantOutcome: "error",
			operations: `{"id":"op-done","description":"Stopping instance","status_code":400,"resources":{"instances":["/1.0/instances/e2e-vm-1"]}}`,
			wantError:  []string{"no Incus operation is in progress for it"}},
		{name: "stop outlives its budget", polls: -1, operations: stopping, killed: true, wantSleeps: 60, wantOutcome: "timeout",
			wantError: []string{
				"signal: killed",
				`stop could not be verified after force; state="RUNNING"`,
				`operation still in progress after 1m0s: id="op-stop" description="Stopping instance"`,
			}},
		{name: "operation reads fail until the budget", polls: -1, operations: stopping, killed: true,
			failedReads: 1000, wantSleeps: 60, wantOutcome: "timeout",
			wantError: []string{fakeIncusUnavailable, `stop could not be verified after force; state="RUNNING"`}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			rt, runner := cleanupDeadlineFixture(t)
			now := time.Date(2026, 12, 10, 2, 51, 8, 0, time.UTC)
			rt.Now = func() time.Time { return now }
			sleeps := 0
			rt.Sleep = func(ctx context.Context, duration time.Duration) error {
				sleeps++
				now = now.Add(duration)
				return ctx.Err()
			}
			forced, reads, failed := false, 0, 0
			stopped := func() bool { return forced && (scenario.polls == 0 || scenario.polls > 0 && reads > scenario.polls) }
			runner.handler = func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.HasPrefix(joined, "stop e2e-vm-1 ") && strings.Contains(joined, "--force"):
					forced = true
					if scenario.killed {
						return nil, nil, errors.New("signal: killed")
					}
					return nil, nil, nil
				case strings.HasPrefix(joined, "operation list "):
					if !forced {
						return []byte("[]"), nil, nil
					}
					if failed < scenario.failedReads {
						failed++
						return nil, nil, errors.New(fakeIncusUnavailable)
					}
					reads++
					if stopped() || scenario.operations == "" {
						return []byte("[]"), nil, nil
					}
					return []byte("[" + strings.ReplaceAll(scenario.operations, "{project}", rt.Config.Project) + "]"), nil, nil
				case strings.HasPrefix(joined, "list e2e-vm-1 "):
					if stopped() || scenario.stateLeads && forced && reads >= scenario.polls {
						return []byte("e2e-vm-1,STOPPED\n"), nil, nil
					}
					return []byte("e2e-vm-1,RUNNING\n"), nil, nil
				default:
					return cleanupDeadlineInventory(rt, args), nil, nil
				}
			}
			attempted, _, err := rt.forceStopDisposableVM(context.Background(), "e2e-vm-1")
			if !attempted || sleeps != scenario.wantSleeps {
				t.Fatalf("attempted=%v sleeps=%d, want %d (error %v)", attempted, sleeps, scenario.wantSleeps, err)
			}
			if len(scenario.wantError) == 0 {
				if err != nil {
					t.Fatalf("force stop failed although Incus stopped the instance: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("force stop succeeded although the instance never stopped")
			}
			for _, want := range scenario.wantError {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if outcome := failureOutcome(&drainStepError{step: "fence-and-stop", err: err}); outcome != scenario.wantOutcome {
				t.Errorf("journal outcome %q, want %q", outcome, scenario.wantOutcome)
			}
		})
	}
}
