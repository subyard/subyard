package guestreset

import (
	"context"
	"fmt"
	"io"
	"time"
)

// Watcher rescans the yards after each Incus event that can mark a lost reboot. It never
// polls: without events it waits on the subscription alone.
type Watcher struct {
	// Subscribe opens the Incus event subscription. Signals closes when it ends; errors
	// carries why.
	Subscribe func(context.Context) (signals <-chan struct{}, errors <-chan error)
	// Scan runs one admission pass and returns when a too recent stop settles, or zero.
	Scan  func(context.Context) (time.Time, error)
	Now   func() time.Time
	After func(time.Duration) <-chan time.Time
	Out   io.Writer
}

const (
	reconnectFirst = time.Second
	reconnectLast  = time.Minute
	// A failed pass is retried this many times, Settle apart and doubling, and then waits
	// for the next event.
	scanRetries = 3
)

// Run serves the subscription until ctx ends, reconnecting with backoff when Incus drops it.
// Each connection starts with one pass, which also covers stops missed while disconnected.
func (watcher Watcher) Run(ctx context.Context) error {
	backoff := reconnectFirst
	for {
		connected := watcher.Now()
		reason := watcher.serve(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if watcher.Now().Sub(connected) >= reconnectLast {
			backoff = reconnectFirst
		}
		watcher.printf("Incus event subscription ended (%v); reconnecting in %s", reason, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-watcher.After(backoff):
		}
		backoff = min(2*backoff, reconnectLast)
	}
}

// serve runs one subscription and returns why it ended.
func (watcher Watcher) serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	signals, errs := watcher.Subscribe(ctx)
	// A refused subscription reports at once; it gets no pass.
	select {
	case err := <-errs:
		if err != nil {
			return err
		}
	default:
	}
	due, retries := watcher.Now(), 0
	for {
		var timer <-chan time.Time
		if !due.IsZero() {
			timer = watcher.After(max(due.Sub(watcher.Now()), 0))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errs:
			if err != nil {
				return err
			}
			errs = nil
		case _, open := <-signals:
			if !open {
				return fmt.Errorf("subscription closed")
			}
			if settled := watcher.Now().Add(Settle); due.IsZero() || settled.Before(due) {
				due = settled
			}
			retries = 0
		case <-timer:
			next, err := watcher.Scan(ctx)
			due = next
			if err != nil && ctx.Err() == nil {
				watcher.printf("FAIL: %v", err)
				if retries < scanRetries {
					retry := watcher.Now().Add(Settle << retries)
					if due.IsZero() || retry.Before(due) {
						due = retry
					}
					retries++
				}
			} else {
				retries = 0
			}
		}
	}
}

func (watcher Watcher) printf(format string, arguments ...any) {
	if watcher.Out != nil {
		fmt.Fprintf(watcher.Out, "subyard-guest-reset: "+format+"\n", arguments...)
	}
}
