package transport

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
)

// serveOwner connects a session to an owner that runs handle for each request.
func serveOwner(t *testing.T, handle rpc.HandlerFunc) *OwnerSession {
	t.Helper()
	client, server := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = rpc.Session{Handler: handle, EngineVersion: "test", DrainOnEOF: true,
			Capabilities: rpc.CapabilitiesForSession("workspace")}.Serve(context.Background(), server, server)
	}()
	t.Cleanup(func() { _ = client.Close(); <-served })
	session := NewOwnerSession(rpc.NewCodec(client, client), client.Close)
	if err := session.Negotiate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestCancelledOwnerOperationReturnsAfterItStopped(t *testing.T) {
	var stopped atomic.Bool
	started := make(chan struct{})
	session := serveOwner(t, func(ctx context.Context, _ rpc.Call, _ rpc.Emit) (any, error) {
		close(started)
		<-ctx.Done()
		time.Sleep(200 * time.Millisecond)
		stopped.Store(true)
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { <-started; cancel() }()
	if _, err := session.Execute(ctx, operation.ExactPlan{Plan: domain.OperationPlan{OperationID: "op-1"}}); err == nil {
		t.Fatal("cancelled operation succeeded")
	}
	if !stopped.Load() {
		t.Fatal("the call returned while the owner was still working")
	}
}

func TestCancelledOwnerCallDoesNotWaitForever(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	session := serveOwner(t, func(context.Context, rpc.Call, rpc.Emit) (any, error) {
		started <- struct{}{}
		<-release
		return nil, nil
	})
	defer close(release)
	session.stopLimit = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { <-started; cancel() }()
	if _, err := session.Execute(ctx, operation.ExactPlan{Plan: domain.OperationPlan{OperationID: "op-1"}}); err == nil {
		t.Fatal("unanswered operation succeeded")
	}
}

// A connection that takes no more bytes must not hold up the cancellation.
func TestCancelledOwnerCallLeavesAStalledConnection(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	session := NewOwnerSession(rpc.NewCodec(client, client), client.Close)
	session.stopLimit = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		_, err := session.Execute(ctx, operation.ExactPlan{Plan: domain.OperationPlan{OperationID: "op-1"}})
		result <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("unsent operation succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled connection held up the cancellation")
	}
}
