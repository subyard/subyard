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
	vmEventLines     = 30
	vmEventTailBytes = 2 << 10
	vmEventLineBytes = 64 << 10
)

// vmEventLog keeps the newest native lifecycle and log records of one VM.
type vmEventLog struct {
	project, vm string
	cancel      context.CancelFunc
	done        chan struct{}
	mu          sync.Mutex
	partial     []byte
	lines       []string
	last        string
	repeats     int
	closing     bool
	ended       error
}

// watchVMEvents streams the Incus events of vm until attach. A runner without
// streaming support records nothing and attach leaves errors unchanged.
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
		err := streamer.Stream(ctx, runtime.Config.Incus, []string{"monitor", "--all-projects",
			"--type=lifecycle", "--type=logging", "--format=json"}, log)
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
		text = record.Level + " " + record.Message
		for _, key := range slices.Sorted(maps.Keys(record.Context)) {
			if key != "instance" && key != "instanceType" && key != "project" && key != "ephemeral" {
				text += " " + key + "=" + record.Context[key]
			}
		}
	case "lifecycle":
		var record struct{ Action, Name, Project string }
		if json.Unmarshal(event.Metadata, &record) != nil || record.Name != log.vm ||
			cmp.Or(record.Project, event.Project) != log.project {
			return
		}
		text = "lifecycle " + record.Action
	default:
		return
	}
	stamp := event.Timestamp.UTC().Format("15:04:05.000") + " "
	if text == log.last && len(log.lines) > 0 {
		log.repeats++
		log.lines[len(log.lines)-1] = fmt.Sprintf("%s%s (x%d)", stamp, text, log.repeats+1)
		return
	}
	log.last, log.repeats = text, 0
	log.lines = append(log.lines, stamp+text)
	if len(log.lines) > vmEventLines {
		log.lines = log.lines[1:]
	}
}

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
	lines := slices.Clone(log.lines)
	if len(lines) == 0 {
		lines = append(lines, "no events recorded")
	}
	if log.ended != nil {
		lines = append(lines, log.ended.Error())
	}
	tail := sanitizeBrokerText(strings.Join(lines, "\n"))
	if len(tail) > vmEventTailBytes {
		start := len(tail) - vmEventTailBytes
		for !utf8.RuneStart(tail[start]) {
			start++
		}
		tail = tail[start:]
	}
	return errors.Join(err, fmt.Errorf("incus events for %s:\n%s", log.vm, tail))
}
