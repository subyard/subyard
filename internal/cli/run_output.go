package cli

import (
	"context"
	"sync"
	"time"

	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
)

// runOutput holds the end of what one init or provision prints, for the run history.
type runOutput struct {
	mu        sync.Mutex
	tail      []byte
	truncated bool
	started   time.Time // Set when the run passed its last refusal.
}

func (output *runOutput) Write(value []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	output.tail = append(output.tail, value...)
	if excess := len(output.tail) - audit.MaxRunOutput; excess > 0 {
		output.truncated = true
		output.tail = output.tail[excess:]
	}
	return len(value), nil
}

// recordOutput keeps what this call prints from now on, if it is an init or
// provision that may execute. It precedes the preparation, which hands the
// streams to the adapters.
func (cli *CLI) recordOutput(family command.Family, readOnly bool) (restore func()) {
	if family != command.FamilyInit && family != command.FamilyProvision || readOnly || cli.releaseTransitionChild {
		return func() {}
	}
	stdout, stderr := cli.options.Stdout, cli.options.Stderr
	cli.runOutput = &runOutput{}
	cli.options.Stdout = &childwork.Recorded{Output: stdout, Copy: cli.runOutput}
	cli.options.Stderr = &childwork.Recorded{Output: stderr, Copy: cli.runOutput}
	return func() { cli.options.Stdout, cli.options.Stderr, cli.runOutput = stdout, stderr, nil }
}

// finishRun records a run that did not succeed, with the error its caller reports.
// It is best effort: the history never changes the operation.
func (prepared *preparedCommand) finishRun(ctx context.Context, result domain.AdapterResult, err error) {
	cli, status := prepared.CLI, setupOutcome(ctx, result, err).Status
	output := cli.runOutput
	if output == nil || output.started.IsZero() || cli.hostDataHome() == "" || status == "success" {
		return
	}
	var reason any = result.ErrorCode
	if err != nil {
		reason = err
	}
	report := cli.child(childOutput)
	report.options.Stderr = output
	report.errorf("%s: %v", prepared.Definition.Name, reason)
	output.mu.Lock()
	run, writeErr := audit.RunHistory(cli.setupHistory()).Write(audit.RunRecord{Yard: prepared.Loaded.Context.YardName,
		Command: prepared.Definition.Name, Status: status, StartedAt: output.started, Truncated: output.truncated}, output.tail)
	output.mu.Unlock()
	if writeErr == nil {
		// The caller's error follows and stays the last line, which yard update quotes.
		cli.errorf("the output of this run is kept; to read it, run: %s logs --runs %s", cli.options.Program, run)
	}
}
