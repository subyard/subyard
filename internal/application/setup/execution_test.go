package setup

import (
	"context"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func TestInitExecutionLockScopeBelongsToOneLiveExecution(t *testing.T) {
	service := &Service{Hold: func(context.Context, config.Loaded) (func(), error) { return func() {}, nil }}
	loaded := config.Loaded{Context: domain.Context{YardName: "default"}}
	execution := &Execution{Loaded: loaded}
	ctx, unlock, err := execution.Lock(context.Background(), service)
	if err != nil {
		t.Fatal(err)
	}
	first := ctx.Value(boundaryKey{}).(*boundaryState)
	first.assessed = true
	other := &Execution{Loaded: loaded}
	other.Loaded.Context.YardName = "other"
	otherCtx, otherUnlock, err := other.Lock(ctx, service)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	if otherCtx.Value(boundaryKey{}) == first {
		t.Fatal("another execution reused the lock or assessment")
	}
	otherUnlock()
	unlock()
	if first.active || first.assessed {
		t.Fatal("released lock retained its assessment")
	}
	ctx, unlock, err = execution.Lock(ctx, service)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if ctx.Value(boundaryKey{}) == first {
		t.Fatal("expired context reused its lock scope")
	}
}
