package readiness

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// A drift settles only when an observation at least SettleAge later repeats
// it; a probe diagnostic does not count.
func TestYardStateSettlesOnlyAfterSettleAge(t *testing.T) {
	const id = "01234567-89ab-4cde-8f01-23456789abcd"
	store := yardstate.Store{Root: filepath.Join(testkit.TempDir(t), yardstate.Directory)}
	service := Service{Now: time.Now, WriteAdmission: func(yardstate.Store) func(context.Context) (func(), bool, error) {
		return func(context.Context) (func(), bool, error) { return func() {}, true, nil }
	}}
	inputs := yardstate.Inputs{Engine: "test", Change: "/"}
	unknown := func(elapsed string) []yardstate.Record {
		return []yardstate.Record{{Source: "resource/demo.x", State: yardstate.StateUnknown, Diagnostic: "profile check elapsed_ms=" + elapsed}}
	}
	start := time.Now().Add(-time.Hour)
	for _, step := range []struct {
		at      time.Duration
		elapsed string
		settled bool
	}{{0, "1", false}, {time.Minute, "2", false}, {time.Minute + yardstate.SettleAge, "3", true}} {
		if !service.write(context.Background(), time.Second, store, id, inputs, start.Add(step.at), unknown(step.elapsed)) {
			t.Fatal("write failed")
		}
		if got := store.Read(id); got == nil || got.Settled != step.settled {
			t.Fatalf("at %v: %+v, want settled=%v", step.at, got, step.settled)
		}
	}
	// An older observation under the same inputs leaves the newer one.
	newest := store.Read(id).ObservedAt
	service.write(context.Background(), time.Second, store, id, inputs, start, unknown("4"))
	if !store.Read(id).ObservedAt.Equal(newest) {
		t.Fatal("an older observation replaced a newer one")
	}
	// One stamped in the future, as after a clock step back, is replaced.
	service.write(context.Background(), time.Second, store, id, inputs, time.Now().Add(time.Hour), unknown("5"))
	if service.write(context.Background(), time.Second, store, id, inputs, time.Now(), unknown("6")); store.Read(id).ObservedAt.After(time.Now()) {
		t.Fatal("a future-stamped snapshot stayed")
	}
}
