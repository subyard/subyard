package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// streamingRunner replays native `incus monitor` output, then streams until cancelled.
type streamingRunner struct {
	*fakeRunner
	output string
	end    error // when set, the stream ends on its own after the output
	args   []string
}

func (runner *streamingRunner) Stream(ctx context.Context, _ string, args []string, stdout io.Writer) error {
	runner.args = args
	// Uneven chunks: a record can arrive across several writes.
	for remaining := runner.output; remaining != ""; {
		size := min(len(remaining), 37)
		if _, err := stdout.Write([]byte(remaining[:size])); err != nil {
			return err
		}
		remaining = remaining[size:]
	}
	if runner.end != nil {
		return runner.end
	}
	<-ctx.Done()
	return ctx.Err()
}

func monitorRecord(kind, project, metadata string) string {
	return fmt.Sprintf(`{"type":%q,"timestamp":"2026-11-29T15:59:51.25Z","project":%q,"metadata":%s}`+"\n\n", kind, project, metadata)
}

func TestBuilderEventTailExplainsStop(t *testing.T) {
	const project, vm = "subyard-e2e-vms-builder", "e2e-base-1"
	own := func(message, extra string) string {
		return monitorRecord("logging", "", `{"message":"`+message+`","level":"debug","context":{"instance":"`+vm+`","instanceType":"virtual-machine","project":"`+project+`"`+extra+`}}`)
	}
	output := own("Starting instance", "") +
		monitorRecord("logging", "", `{"message":"Handling API request","level":"debug","context":{"method":"GET"}}`) +
		monitorRecord("logging", "", `{"message":"Instance stopped","level":"debug","context":{"instance":"e2e-vm-1","project":"subyard-e2e-vms-slot-1"}}`) +
		monitorRecord("logging", "", `{"message":"Instance stopped","level":"debug","context":{"instance":"`+vm+`","project":"subyard-e2e-vms"}}`) +
		"not json\n" +
		own("Failed connecting to agent", "") + own("Failed connecting to agent", "") + own("Failed connecting to agent", "") +
		own("Instance stopped", `,"reason":"guest-shutdown","target":"stop"`) +
		monitorRecord("lifecycle", project, `{"action":"instance-shutdown","source":"/1.0/instances/`+vm+`","name":"`+vm+`","project":"`+project+`"}`) +
		monitorRecord("lifecycle", "default", `{"action":"instance-shutdown","name":"`+vm+`","project":"default"}`) +
		monitorRecord("operation", project, `{"description":"Stopping instance"}`)
	newRuntime := func(runner CommandRunner) *Runtime {
		cfg := fixtureConfig(t)
		cfg.Project = project
		return &Runtime{Config: cfg, Runner: runner}
	}
	cause := &readinessFailure{Label: "waiting for " + vm + " Incus agent", VM: vm, LastProbe: "error_kind=vm_stopped status=STOPPED held=30s"}

	t.Run("failure carries the VM's newest records", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, output: output}
		err := newRuntime(runner).watchVMEvents(context.Background(), vm).attach(cause)
		var failure *readinessFailure
		if !errors.As(err, &failure) || failure != cause {
			t.Fatalf("attached error lost the readiness failure: %v", err)
		}
		if got := strings.Join(runner.args, " "); got != "monitor --all-projects --type=lifecycle --type=logging --format=json" {
			t.Fatalf("monitor arguments = %q", got)
		}
		want := "incus events for e2e-base-1:\n" +
			"15:59:51.250 debug Starting instance\n" +
			"15:59:51.250 debug Failed connecting to agent (x3)\n" +
			"15:59:51.250 debug Instance stopped reason=guest-shutdown target=stop\n" +
			"15:59:51.250 lifecycle instance-shutdown"
		if !strings.HasSuffix(err.Error(), "\n"+want) {
			t.Fatalf("event tail:\n%s\nwant suffix:\n%s", err, want)
		}
	})

	t.Run("success detaches without output", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, output: output}
		if err := newRuntime(runner).watchVMEvents(context.Background(), vm).attach(nil); err != nil {
			t.Fatalf("attach(nil) = %v", err)
		}
	})

	t.Run("tail keeps the newest records within budget", func(t *testing.T) {
		var many strings.Builder
		for index := range 3 * vmEventLines {
			many.WriteString(own(fmt.Sprintf("record %03d %s", index, strings.Repeat("x", 100)), ""))
		}
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, output: many.String()}
		err := newRuntime(runner).watchVMEvents(context.Background(), vm).attach(cause)
		_, tail, _ := strings.Cut(err.Error(), "incus events for e2e-base-1:\n")
		if len(tail) > vmEventTailBytes || !strings.HasSuffix(tail, fmt.Sprintf("record %03d %s", 3*vmEventLines-1, strings.Repeat("x", 100))) ||
			strings.Contains(tail, fmt.Sprintf("record %03d ", 2*vmEventLines-1)) {
			t.Fatalf("tail of %d bytes is not the newest bounded records:\n%s", len(tail), tail)
		}
	})

	t.Run("ended stream is reported", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, end: errors.New("exit status 1")}
		events := newRuntime(runner).watchVMEvents(context.Background(), vm)
		<-events.done
		err := events.attach(cause)
		if !strings.HasSuffix(err.Error(), "incus events for e2e-base-1:\nno events recorded\nevent stream ended\nexit status 1") {
			t.Fatalf("ended stream not reported: %v", err)
		}
	})

	t.Run("runner without streaming leaves the error unchanged", func(t *testing.T) {
		if err := newRuntime(&fakeRunner{}).watchVMEvents(context.Background(), vm).attach(cause); err != cause {
			t.Fatalf("attach changed the error: %v", err)
		}
	})
}

// The process stream delivers output while running and ends its whole group on cancellation.
func TestProcessRunnerStreamEndsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- ProcessRunner{}.Stream(ctx, "sh", []string{"-c", "echo ready; sleep 300 & wait"}, writer)
		writer.Close()
	}()
	line := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(reader, line); err != nil || string(line) != "ready\n" {
		t.Fatalf("stream output = %q, %v", line, err)
	}
	cancel()
	go func() { _, _ = io.Copy(io.Discard, reader) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled stream reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled stream kept running")
	}
}
