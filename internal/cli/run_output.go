package cli

import (
	"context"
	"sync"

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
	record    audit.RunRecord // Set while the run executes.
	announce  bool            // Name a failed run; an RPC client reads no hint.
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
func (cli *CLI) recordOutput(family command.Family, readOnly, announce bool) (restore func()) {
	if family != command.FamilyInit && family != command.FamilyProvision || readOnly || cli.releaseTransitionChild {
		return func() {}
	}
	stdout, stderr := cli.options.Stdout, cli.options.Stderr
	cli.runOutput = &runOutput{announce: announce}
	cli.options.Stdout = &childwork.Recorded{Output: stdout, Copy: cli.runOutput}
	cli.options.Stderr = &childwork.Recorded{Output: stderr, Copy: cli.runOutput}
	return func() { cli.options.Stdout, cli.options.Stderr, cli.runOutput = stdout, stderr, nil }
}

// beginRun records an execution that passed its last refusal, best effort: the
// history never changes the operation.
func (prepared *preparedCommand) beginRun() {
	cli := prepared.CLI
	if cli.runOutput == nil || cli.hostDataHome() == "" || prepared.remotePhased || prepared.Loaded.Context.AccessKind != domain.AccessLocal {
		return
	}
	if record, err := audit.RunHistory(cli.setupHistory()).Begin(prepared.Loaded.Context.YardName, prepared.Definition.Name); err == nil {
		cli.runOutput.record = record
	}
}

// finishRun records the outcome of a begun run with the error its caller reports.
func (prepared *preparedCommand) finishRun(ctx context.Context, result domain.AdapterResult, err error) {
	cli := prepared.CLI
	output := cli.runOutput
	if output == nil || output.record.RunID == "" {
		return
	}
	status := setupOutcome(ctx, result, err).Status
	if status != "success" {
		reason := result.ErrorCode
		if err != nil {
			reason = err.Error()
		}
		report := cli.child(childOutput)
		report.options.Stderr = output
		report.errorf("%s: %s", prepared.Definition.Name, reason)
	}
	output.mu.Lock()
	saved := audit.RunHistory(cli.setupHistory()).Finish(output.record, status, output.tail, output.truncated)
	output.mu.Unlock()
	if saved == nil && status != "success" && output.announce {
		// The caller's error follows and stays the last line, which yard update quotes.
		cli.errorf("the output of this run is kept; to read it, run: %s logs --runs %s", cli.options.Program, output.record.RunID)
	}
}
