package projects

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestExplicitProjectPathSyntax(t *testing.T) {
	for _, test := range []struct {
		selector string
		want     bool
	}{
		{selector: "Subyard"},
		{selector: "Subyard-d2dfd1fb"},
		{selector: "default/Subyard"},
		{selector: "." + string(filepath.Separator) + "Subyard", want: true},
		{selector: ".." + string(filepath.Separator) + "Subyard", want: true},
		{selector: ".", want: true},
		{selector: "..", want: true},
		{selector: filepath.Join(string(filepath.Separator), "srv", "Subyard"), want: true},
	} {
		if got := ExplicitPath(test.selector); got != test.want {
			t.Fatalf("isExplicitProjectPath(%q) = %t, want %t", test.selector, got, test.want)
		}
	}
}

func TestGlobalProjectPathReportsWhereCopiesAreRegistered(t *testing.T) {
	ctx := context.Background()
	source := testkit.TempDir(t)
	first := domain.ProjectRecord{ProjectID: "demo", Name: "demo", HostPath: source}
	second := domain.ProjectRecord{ProjectID: "demo-2", Name: "demo-2", HostPath: source}
	service := Service{}

	t.Run("one yard", func(t *testing.T) {
		stores := map[string]ports.ProjectStore{"work": testkit.NewMemoryState(first, second)}
		_, err := service.resolveInStores(ctx, stores, source)
		want := fmt.Sprintf("%v: project path %q has multiple copies in yard %q; select by name: work/demo, work/demo-2",
			state.ErrAmbiguous, source, "work")
		if !errors.Is(err, state.ErrAmbiguous) || err.Error() != want {
			t.Fatalf("got %v, want %s", err, want)
		}
	})
	t.Run("multiple yards", func(t *testing.T) {
		stores := map[string]ports.ProjectStore{
			"work": testkit.NewMemoryState(first),
			"test": testkit.NewMemoryState(second),
		}
		_, err := service.resolveInStores(ctx, stores, source)
		want := fmt.Sprintf("%v: project path %q is registered in multiple yards", state.ErrAmbiguous, source)
		if !errors.Is(err, state.ErrAmbiguous) || err.Error() != want {
			t.Fatalf("got %v, want %s", err, want)
		}
	})
}
