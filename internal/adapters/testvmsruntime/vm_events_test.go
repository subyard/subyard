package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

// streamingRunner replays native `incus monitor` output, then streams until cancelled.
type streamingRunner struct {
	*fakeRunner
	output, stderr string
	end            error // when set, the stream ends on its own after the output
	args           []string
	streams        atomic.Int32
	active         atomic.Int32
}

func (runner *streamingRunner) Stream(ctx context.Context, _ string, args []string, stdout, stderr io.Writer) error {
	runner.streams.Add(1)
	runner.active.Add(1)
	defer runner.active.Add(-1)
	runner.args = args
	// Uneven chunks: a record can arrive across several writes.
	for remaining := runner.output; remaining != ""; {
		size := min(len(remaining), 37)
		if _, err := stdout.Write([]byte(remaining[:size])); err != nil {
			return err
		}
		remaining = remaining[size:]
	}
	if _, err := stderr.Write([]byte(runner.stderr)); err != nil {
		return err
	}
	if runner.end != nil {
		return runner.end
	}
	<-ctx.Done()
	return ctx.Err()
}

func monitorRecord(kind, project, at, metadata string) string {
	return fmt.Sprintf(`{"type":%q,"timestamp":"2026-11-29T%sZ","project":%q,"metadata":%s}`+"\n\n", kind, at, project, metadata)
}

const eventBuilderProject, eventBuilderVM = "subyard-e2e-vms-builder", "e2e-base-1"

func builderLogRecord(at, message, extra string) string {
	return monitorRecord("logging", "", at, `{"message":"`+message+`","level":"debug","context":{"instance":"`+eventBuilderVM+
		`","instanceType":"virtual-machine","project":"`+eventBuilderProject+`"`+extra+`}}`)
}

// builderStopEvents is a guest poweroff as Incus 6.0.7 reports it, among other instances' records.
var builderStopEvents = builderLogRecord("15:59:51.25", "Starting instance", "") +
	monitorRecord("logging", "", "15:59:51.30", `{"message":"Handling API request","level":"debug","context":{"method":"GET"}}`) +
	monitorRecord("logging", "", "15:59:52.00", `{"message":"Instance stopped","level":"debug","context":{"instance":"e2e-vm-1","project":"subyard-e2e-vms-slot-1"}}`) +
	monitorRecord("logging", "", "15:59:52.00", `{"message":"Instance stopped","level":"debug","context":{"instance":"`+eventBuilderVM+`","project":"subyard-e2e-vms"}}`) +
	"not json\n" +
	builderLogRecord("15:59:55.00", "Failed connecting to agent", "") +
	builderLogRecord("15:59:56.00", "Failed connecting to agent", "") +
	builderLogRecord("15:59:57.50", "Failed connecting to agent", "") +
	builderLogRecord("16:00:12.75", "Instance stopped", `,"reason":"guest-shutdown","target":"stop"`) +
	monitorRecord("lifecycle", eventBuilderProject, "16:00:13.00", `{"action":"instance-shutdown","source":"/1.0/instances/`+eventBuilderVM+
		`","name":"`+eventBuilderVM+`","project":"`+eventBuilderProject+`","requestor":{"username":"root","protocol":"unix","address":"@"}}`) +
	monitorRecord("lifecycle", "default", "16:00:13.00", `{"action":"instance-shutdown","name":"`+eventBuilderVM+`","project":"default"}`) +
	monitorRecord("operation", eventBuilderProject, "16:00:13.00", `{"description":"Stopping instance"}`)

const builderStopRecords = "15:59:51.250 debug Starting instance\n" +
	"15:59:55.000..15:59:57.500 debug Failed connecting to agent (x3)\n" +
	"16:00:12.750 debug Instance stopped reason=guest-shutdown target=stop\n" +
	"16:00:13.000 lifecycle instance-shutdown requestor=unix/root@@"

func TestBuilderEventRecordsExplainStop(t *testing.T) {
	newRuntime := func(runner CommandRunner) *Runtime {
		cfg := fixtureConfig(t)
		cfg.Project = eventBuilderProject
		return &Runtime{Config: cfg, Runner: runner}
	}
	cause := &readinessFailure{Label: "waiting for " + eventBuilderVM + " Incus agent", VM: eventBuilderVM,
		LastProbe: "error_kind=vm_stopped status=STOPPED held=30s"}
	recordsOf := func(t *testing.T, err error) *vmEventsError {
		t.Helper()
		var failure *readinessFailure
		var events *vmEventsError
		if !errors.As(err, &failure) || failure != cause || !errors.As(err, &events) {
			t.Fatalf("attached error lost the readiness failure or the records: %v", err)
		}
		return events
	}

	t.Run("failure carries the VM's newest records", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, output: builderStopEvents}
		err := newRuntime(runner).watchVMEvents(context.Background(), eventBuilderVM).attach(cause)
		events := recordsOf(t, err)
		if got := strings.Join(runner.args, " "); got != "monitor --project "+eventBuilderProject+" --type=lifecycle --type=logging --format=json" {
			t.Fatalf("monitor arguments = %q", got)
		}
		if events.records != builderStopRecords {
			t.Fatalf("records:\n%s\nwant:\n%s", events.records, builderStopRecords)
		}
		// Broker event errors and quarantine reasons are cut short: the text only points at the section.
		if want := "\nincus events for e2e-base-1: 4 records in incident section builder_incus_events"; !strings.HasSuffix(err.Error(), want) {
			t.Fatalf("error text = %q", err)
		}
	})

	t.Run("success detaches without output", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, output: builderStopEvents}
		if err := newRuntime(runner).watchVMEvents(context.Background(), eventBuilderVM).attach(nil); err != nil || runner.active.Load() != 0 {
			t.Fatalf("attach(nil) = %v with %d active streams", err, runner.active.Load())
		}
	})

	t.Run("records keep the newest within budget", func(t *testing.T) {
		var many strings.Builder
		for index := range 2 * vmEventLines {
			many.WriteString(builderLogRecord("16:00:00.00", fmt.Sprintf("record %03d %s", index, strings.Repeat("x", 400)), ""))
		}
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, output: many.String()}
		events := recordsOf(t, newRuntime(runner).watchVMEvents(context.Background(), eventBuilderVM).attach(cause))
		last := fmt.Sprintf("record %03d %s", 2*vmEventLines-1, strings.Repeat("x", 400))
		// The byte budget cuts at a record boundary, and the pointer counts only the kept records.
		lines := strings.Split(events.records, "\n")
		if len(events.records) > vmEventBytes || !strings.HasSuffix(events.records, last) ||
			!strings.HasPrefix(lines[0], "16:00:00.000 debug record ") ||
			events.count != len(lines) || events.count >= vmEventLines {
			t.Fatalf("%d records in %d bytes are not the newest bounded records", events.count, len(events.records))
		}
		if !strings.Contains(events.Error(), fmt.Sprintf(": %d records in", len(lines))) {
			t.Fatalf("pointer = %q", events.Error())
		}
	})

	t.Run("ended stream keeps a bounded stderr tail", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, end: errors.New("exit status 1"),
			stderr: strings.Repeat("y", 2*vmEventStderrBytes) + "Error: not\nauthorized\n"}
		watch := newRuntime(runner).watchVMEvents(context.Background(), eventBuilderVM)
		<-watch.done
		events := recordsOf(t, watch.attach(cause))
		want := "event stream ended | exit status 1\nstderr: " + strings.Repeat("y", vmEventStderrBytes-len("Error: not\nauthorized\n")) + "Error: not | authorized"
		if events.records != want || events.count != 0 {
			t.Fatalf("ended stream records = %q", events.records)
		}
	})

	t.Run("ended stream redacts stderr before its tail", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, end: errors.New("exit status 1"),
			stderr: "password=" + strings.Repeat("y", 2*vmEventStderrBytes) + "canary\n"}
		watch := newRuntime(runner).watchVMEvents(context.Background(), eventBuilderVM)
		<-watch.done
		events := recordsOf(t, watch.attach(cause))
		if strings.Contains(events.records, "canary") {
			t.Fatalf("stderr tail kept a value without its key: %q", events.records)
		}
	})

	t.Run("ended stream keeps the newest stderr", func(t *testing.T) {
		for _, stderr := range []string{
			strings.Repeat("ordinary stderr line\n", 5000) + "final failure\n",
			// The raw window starts inside this line, so its value lost its key.
			"password=" + strings.Repeat("y", 2*vmEventStderrReadBytes) + "canary\nfinal failure\n",
		} {
			runner := &streamingRunner{fakeRunner: &fakeRunner{}, end: errors.New("exit status 1"), stderr: stderr}
			watch := newRuntime(runner).watchVMEvents(context.Background(), eventBuilderVM)
			<-watch.done
			events := recordsOf(t, watch.attach(cause))
			if !strings.HasSuffix(events.records, "final failure") || strings.Contains(events.records, "canary") {
				t.Fatalf("stderr tail = %q", events.records[max(0, len(events.records)-200):])
			}
		}
	})

	t.Run("runner without streaming leaves the error unchanged", func(t *testing.T) {
		if err := newRuntime(&fakeRunner{}).watchVMEvents(context.Background(), eventBuilderVM).attach(cause); err != cause {
			t.Fatalf("attach changed the error: %v", err)
		}
	})

	t.Run("slot incident stores the records as a section", func(t *testing.T) {
		runner := &streamingRunner{fakeRunner: &fakeRunner{}, output: builderStopEvents}
		err := newRuntime(runner).watchVMEvents(context.Background(), eventBuilderVM).attach(cause)
		recorder := EventRecorder{StateDir: testkit.TempDir(t), Source: "test-yard"}
		slot := LeaseSlot{SlotID: "slot-001", ResourceGeneration: 2, LeaseEpoch: 1}
		artifact, saveErr := recorder.SaveIncident(slot, errors.Join(err, errors.New("fence quarantined slot access: denied")), nil)
		if saveErr != nil {
			t.Fatal(saveErr)
		}
		if artifact.Diagnostics[builderEventsSection] != builderStopRecords ||
			!strings.Contains(artifact.FailureReason, "4 records in incident section builder_incus_events") {
			t.Fatalf("slot incident lost the records: %+v", artifact)
		}
	})
}

// The process stream delivers output while running and ends its whole group on cancellation.
func TestProcessRunnerStreamEndsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- ProcessRunner{}.Stream(ctx, "sh", []string{"-c", "echo ready; sleep 300 & wait"}, writer, io.Discard)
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
