package testkit

import (
	"context"
	"sync"
	"testing"
	"time"
)

// ExpiringContext returns a context whose deadline arrives when the test calls
// expire, so slow work under load cannot exhaust it first.
func ExpiringContext() (ctx context.Context, expire func()) {
	done := make(chan struct{})
	return expiringContext{Context: context.Background(), done: done}, sync.OnceFunc(func() { close(done) })
}

// ContextExpiringWhen returns an ExpiringContext that expires once reached reports true.
func ContextExpiringWhen(t testing.TB, reached func() bool) context.Context {
	ctx, expire := ExpiringContext()
	go func() {
		for !reached() {
			select {
			case <-t.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		expire()
	}()
	return ctx
}

type expiringContext struct {
	context.Context
	done chan struct{}
}

func (ctx expiringContext) Done() <-chan struct{} { return ctx.done }

func (ctx expiringContext) Err() error {
	select {
	case <-ctx.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
