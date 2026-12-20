package incusclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"github.com/lxc/incus/v7/shared/api"
)

// QMPLogLimit bounds the part of the QMP log that is kept: its end, where a lost reboot shows.
const QMPLogLimit = 4 << 20

// QMPLog reads the end of the QMP log of the instance's current or last QEMU run. Incus logs
// QMP commands too and starts the log afresh only with a start, so a long run's log can exceed
// QMPLogLimit; the whole log is read and only its last QMPLogLimit bytes, from a line start, kept.
// truncated reports such a cut, which loses the run's start.
func (client *Client) QMPLog(ctx context.Context, project, name string) (log string, truncated bool, err error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return "", false, err
	}
	content, err := server.UseProject(project).GetInstanceLogfile(name, "qemu.qmp.log")
	if err != nil {
		return "", false, normalizeError("read QMP log", err)
	}
	defer content.Close()
	stop := context.AfterFunc(ctx, func() { content.Close() })
	defer stop()
	log, truncated, err = readTail(content, QMPLogLimit)
	if err != nil {
		return "", false, normalizeError("read QMP log", err)
	}
	return log, truncated, nil
}

// readTail returns the last limit bytes of reader, from the first line start among them
// when the reader held more, and whether it held more.
func readTail(reader io.Reader, limit int) (string, bool, error) {
	buffer := make([]byte, 0, 2*limit)
	chunk := make([]byte, 64<<10)
	truncated := false
	for {
		count, err := reader.Read(chunk)
		buffer = append(buffer, chunk[:count]...)
		if len(buffer) > 2*limit-len(chunk) {
			buffer = append(buffer[:0], buffer[len(buffer)-limit:]...)
			truncated = true
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false, err
		}
	}
	if len(buffer) > limit {
		buffer, truncated = buffer[len(buffer)-limit:], true
	}
	if truncated {
		if newline := bytes.IndexByte(buffer, '\n'); newline >= 0 {
			buffer = buffer[newline+1:]
		} else {
			buffer = nil
		}
	}
	return string(buffer), truncated, nil
}

// GuestResetSignals subscribes to the Incus events that can mark an instance Incus left
// stopped at a guest reboot: an error logged about an instance (the lost reboot emits no
// lifecycle event, only "Failed to cleanly stop instance") and an instance stop or shutdown. Signals coalesce; the channel closes when the subscription ends, and errors
// carries why.
func (client *Client) GuestResetSignals(ctx context.Context) (<-chan struct{}, <-chan error) {
	signals := make(chan struct{}, 1)
	errorsOut := make(chan error, 1)
	fail := func(err error) (<-chan struct{}, <-chan error) {
		errorsOut <- err
		close(signals)
		close(errorsOut)
		return signals, errorsOut
	}
	server, err := client.connect(ctx, false)
	if err != nil {
		return fail(err)
	}
	listener, err := server.GetEventsAllProjectsByType([]string{api.EventTypeLogging, api.EventTypeLifecycle})
	if err != nil {
		return fail(normalizeError("open event stream", err))
	}
	// A handler may still run after Wait returns; closed guards the send.
	var mutex sync.Mutex
	closed := false
	_, err = listener.AddHandler([]string{api.EventTypeLogging, api.EventTypeLifecycle}, func(event api.Event) {
		if !guestResetSignal(event) {
			return
		}
		mutex.Lock()
		defer mutex.Unlock()
		if closed {
			return
		}
		select {
		case signals <- struct{}{}:
		default:
		}
	})
	if err != nil {
		listener.Disconnect()
		return fail(normalizeError("register event handler", err))
	}
	go func() {
		stop := context.AfterFunc(ctx, listener.Disconnect)
		err := listener.Wait()
		stop()
		if err != nil && ctx.Err() == nil {
			errorsOut <- normalizeError("event stream", err)
		}
		mutex.Lock()
		closed = true
		close(signals)
		mutex.Unlock()
		close(errorsOut)
	}()
	return signals, errorsOut
}

func guestResetSignal(event api.Event) bool {
	switch event.Type {
	case api.EventTypeLogging:
		var entry api.EventLogging
		if json.Unmarshal(event.Metadata, &entry) != nil {
			return false
		}
		return entry.Level == "error" && entry.Context["instance"] != ""
	case api.EventTypeLifecycle:
		var entry api.EventLifecycle
		if json.Unmarshal(event.Metadata, &entry) != nil {
			return false
		}
		return entry.Action == "instance-stopped" || entry.Action == "instance-shutdown"
	}
	return false
}
