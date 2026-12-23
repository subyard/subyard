package installation

import (
	"context"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

// The bound passes in the bubble's clock, not in real time.
func TestReleaseInspectionReportsItsBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := Check{Release: func() (func(context.Context) []domain.Inspected, error) {
			return func(ctx context.Context) []domain.Inspected {
				<-ctx.Done()
				return []domain.Inspected{{Key: "partial"}}
			}, nil
		}}
		started := time.Now()
		got := check.inspectRelease(t.Context())
		want := []domain.Inspected{{Key: "read", State: domain.InspectedUnknown, Resource: "release",
			Message: "installed release inspection did not finish within 30s", Next: "yard migrate --check"}}
		if elapsed := time.Since(started); elapsed != 30*time.Second || !reflect.DeepEqual(got, want) {
			t.Fatalf("after %s: %+v", elapsed, got)
		}
	})
}
