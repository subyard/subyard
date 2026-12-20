package guestreset

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeClock advances by every wait, so the watcher never sleeps in tests; the watcher
// goroutine alone touches it.
type fakeClock struct{ now time.Time }

func (clock *fakeClock) Now() time.Time { return clock.now }

func (clock *fakeClock) After(delay time.Duration) <-chan time.Time {
	clock.now = clock.now.Add(delay)
	fired := make(chan time.Time, 1)
	fired <- clock.now
	return fired
}

type subscription struct {
	signals chan struct{}
	errors  chan error
}

// The watcher scans once per connection and Settle after each event, reconnects with a
// doubling backoff when Incus drops or refuses the subscription, and scans nothing else.
func TestWatcherScansOnEventsAndReconnects(t *testing.T) {
	clock := &fakeClock{now: boot}
	subscriptions := make(chan subscription)
	subscribed := make(chan time.Time, 8)
	scans := make(chan time.Time, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refusals := 2
	watcher := Watcher{
		Now: clock.Now, After: clock.After,
		Subscribe: func(ctx context.Context) (<-chan struct{}, <-chan error) {
			subscribed <- clock.Now()
			if refusals > 0 {
				refusals--
				signals, errs := make(chan struct{}), make(chan error, 1)
				errs <- errors.New("incusd is restarting")
				close(signals)
				close(errs)
				return signals, errs
			}
			select {
			case next := <-subscriptions:
				return next.signals, next.errors
			case <-ctx.Done():
				return nil, nil
			}
		},
		Scan: func(context.Context) (time.Time, error) {
			scans <- clock.Now()
			return time.Time{}, nil
		},
	}
	done := make(chan error, 1)
	go func() { done <- watcher.Run(ctx) }()

	first := subscription{signals: make(chan struct{}), errors: make(chan error)}
	subscriptions <- first
	var attempts []time.Time
	for range 3 {
		attempts = append(attempts, <-subscribed)
	}
	if gaps := []time.Duration{attempts[1].Sub(attempts[0]), attempts[2].Sub(attempts[1])}; gaps[0] != time.Second || gaps[1] != 2*time.Second {
		t.Fatalf("reconnect gaps = %v, want 1s then 2s", gaps)
	}
	connected := <-scans
	first.signals <- struct{}{}
	if scanned := <-scans; scanned.Sub(connected) != Settle {
		t.Fatalf("event scan %s after the connection, want %s", scanned.Sub(connected), Settle)
	}
	close(first.signals)
	second := subscription{signals: make(chan struct{}), errors: make(chan error)}
	subscriptions <- second
	<-subscribed
	<-scans // the reconnected subscription scans once
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-scans:
		t.Fatalf("scan without an event at %s", at)
	default:
	}
}
