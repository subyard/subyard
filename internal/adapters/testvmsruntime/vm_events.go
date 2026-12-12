package testvmsruntime

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The Incus journal keeps only warnings, and a VM that powers off by itself loses its console
// ring buffer. Only the live event stream carries the debug records that explain a stop: who
// requested it, the QMP SHUTDOWN reason, the QEMU exit and the host cleanup, each timestamped.
const (
	builderEventsSection = "builder_incus_events"
	vmEventLines         = 200
	vmEventBytes         = 64 << 10
	vmEventLineBytes     = 64 << 10
	vmEventStderrBytes   = 1 << 10
	// The newest raw monitor stderr kept for redaction before its tail is cut.
	vmEventStderrReadBytes = 64 << 10
)

// vmEventsError carries a failed VM's newest event records into its incidents.
// Its text is only a pointer: broker event errors and quarantine reasons are cut short.
type vmEventsError struct {
	vm, records string
	count       int
}

func (err *vmEventsError) Error() string {
	return fmt.Sprintf("incus events for %s: %d records in incident section %s",
		err.vm, err.count, builderEventsSection)
}

// vmEventLog keeps the newest native lifecycle and log records of one VM.
type vmEventLog struct {
	project, vm string
	cancel      context.CancelFunc
	done        chan struct{}
	mu          sync.Mutex
	partial     []byte
	lines       []string
	last        string
	first       string
	repeats     int
	stderr      []byte
	stderrCut   bool
	closing     bool
	ended       error
	// guestResets counts Incus's "Instance stopped" records with reason guest-reset.
	guestResets int
}

type vmEventStderr struct{ log *vmEventLog }

func (writer vmEventStderr) Write(data []byte) (int, error) {
	log := writer.log
	log.mu.Lock()
	defer log.mu.Unlock()
	// Keep the newest raw window; attach drops its cut first line and redacts
	// the rest before taking the stored tail.
	log.stderr = append(log.stderr, data...)
	if extra := len(log.stderr) - vmEventStderrReadBytes; extra > 0 {
		log.stderr, log.stderrCut = log.stderr[extra:], true
	}
	return len(data), nil
}

// watchVMEvents streams the Incus events of vm in the runtime's project until attach.
// A runner without streaming support records nothing and attach leaves errors unchanged.
func (runtime *Runtime) watchVMEvents(ctx context.Context, vm string) *vmEventLog {
	log := &vmEventLog{project: runtime.Config.Project, vm: vm, done: make(chan struct{})}
	streamer, ok := runtime.Runner.(streamRunner)
	if !ok {
		close(log.done)
		return log
	}
	ctx, log.cancel = context.WithCancel(ctx)
	go func() {
		defer close(log.done)
		// Project-less logging records reach a project listener too (Incus 6.0.7 events.go).
		err := streamer.Stream(ctx, runtime.Config.Incus, []string{"monitor", "--project", log.project,
			"--type=lifecycle", "--type=logging", "--format=json"}, log, vmEventStderr{log})
		log.mu.Lock()
		if !log.closing {
			log.ended = errors.Join(errors.New("event stream ended"), err)
		}
		log.mu.Unlock()
	}()
	return log
}

func (log *vmEventLog) Write(data []byte) (int, error) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.partial = append(log.partial, data...)
	for {
		end := bytes.IndexByte(log.partial, '\n')
		if end < 0 {
			break
		}
		log.record(log.partial[:end])
		log.partial = log.partial[end+1:]
	}
	if len(log.partial) > vmEventLineBytes {
		log.partial = nil // An oversized record ends as one unparsable line.
	}
	return len(data), nil
}

func (log *vmEventLog) record(line []byte) {
	var event struct {
		Type      string
		Timestamp time.Time
		Project   string
		Metadata  json.RawMessage
	}
	if json.Unmarshal(line, &event) != nil {
		return
	}
	var text string
	switch event.Type {
	case "logging":
		var record struct {
			Message, Level string
			Context        map[string]string
		}
		if json.Unmarshal(event.Metadata, &record) != nil ||
			record.Context["instance"] != log.vm || record.Context["project"] != log.project {
			return
		}
		// The broker's own console reads would push the stop records out of the kept window.
		if record.Context["action"] == "console_retrieve" {
			return
		}
		if record.Message == "Instance stopped" && record.Context["reason"] == "guest-reset" {
			log.guestResets++
		}
		text = record.Level + " " + record.Message
		for _, key := range slices.Sorted(maps.Keys(record.Context)) {
			if key != "instance" && key != "instanceType" && key != "project" && key != "ephemeral" {
				text += " " + key + "=" + record.Context[key]
			}
		}
	case "lifecycle":
		var record struct {
			Action, Name, Project string
			Requestor             *struct{ Username, Protocol, Address string }
		}
		if json.Unmarshal(event.Metadata, &record) != nil || record.Name != log.vm ||
			cmp.Or(record.Project, event.Project) != log.project {
			return
		}
		text = "lifecycle " + record.Action
		if requestor := record.Requestor; requestor != nil {
			text += fmt.Sprintf(" requestor=%s/%s@%s", requestor.Protocol, requestor.Username, requestor.Address)
		}
	default:
		return
	}
	text = strings.ReplaceAll(text, "\n", " ")
	stamp := event.Timestamp.UTC().Format("15:04:05.000")
	if text == log.last && len(log.lines) > 0 {
		log.repeats++
		log.lines[len(log.lines)-1] = fmt.Sprintf("%s..%s %s (x%d)", log.first, stamp, text, log.repeats+1)
		return
	}
	log.last, log.first, log.repeats = text, stamp, 0
	log.lines = append(log.lines, stamp+" "+text)
	if len(log.lines) > vmEventLines {
		log.lines = log.lines[1:]
	}
}

// guestResetCount reports how many guest resets Incus has logged for the VM so far.
func (log *vmEventLog) guestResetCount() int {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.guestResets
}

// streaming says whether the log receives records; without them no guest reset is observable.
func (log *vmEventLog) streaming() bool { return log.cancel != nil }

// attach ends the stream and joins the newest records to a failure.
func (log *vmEventLog) attach(err error) error {
	if log.cancel != nil {
		log.mu.Lock()
		log.closing = true
		log.mu.Unlock()
		log.cancel()
	}
	<-log.done
	if err == nil || log.cancel == nil {
		return err
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	// Each record and each trailer is one line, so the kept lines count the stored records.
	var trailer []string
	if log.ended != nil {
		trailer = append(trailer, strings.ReplaceAll(log.ended.Error(), "\n", " | "))
		if stderr := strings.TrimSpace(redactedTail(lineAlignedTail(string(log.stderr), log.stderrCut), vmEventStderrBytes)); stderr != "" {
			trailer = append(trailer, "stderr: "+strings.ReplaceAll(stderr, "\n", " | "))
		}
	}
	// Redact the complete text before the cut: a secret can cross its boundary.
	records := sanitizeBrokerText(strings.Join(append(slices.Clone(log.lines), trailer...), "\n"))
	if len(records) > vmEventBytes {
		start := len(records) - vmEventBytes
		if next := strings.IndexByte(records[start:], '\n'); next >= 0 {
			start += next + 1
		}
		for !utf8.RuneStart(records[start]) {
			start++
		}
		records = records[start:]
	}
	count := 0
	if records != "" {
		count = max(0, strings.Count(records, "\n")+1-len(trailer))
	} else {
		records = "no events recorded"
	}
	return errors.Join(err, &vmEventsError{vm: log.vm, records: records, count: count})
}
