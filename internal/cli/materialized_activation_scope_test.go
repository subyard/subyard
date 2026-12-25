package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestMaterializedActivationOmitsDisabledIntegrationScope(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "injected-platform", true: "native-platform"}[native], func(t *testing.T) {
			fixture := newSourceScopeFixture(t)
			if native {
				fixture.program.options.InitPlatform = nil
			}
			fixture.program.options.Incus = &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
			fixture.program.options.Executor = nil
			profile := filepath.Join(fixture.root, "config/yards/profiles/restricted.env")
			if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, profile, []byte("ALLOWS_CODING_TOOLS=false\n"), 0o600)
			for _, name := range []string{"default", "named"} {
				path := filepath.Join(fixture.configHome, "yards", name, "config.env")
				before, err := os.ReadFile(path)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, append(before, []byte("YARD_TEMPLATE=restricted\n")...), 0o600)
				loaded, err := fixture.program.resolveReleaseTransitionContext(context.Background(), name, fixture.configHome)
				if err != nil || loaded.Integrations.AllowsCodingTools {
					t.Fatalf("restricted fixture did not disable coding tools: %s %v", name, err)
				}
			}
			// A disabled owner must not read or require the native integration hook.
			if err := os.Remove(filepath.Join(fixture.root, "config/projects-changed.sh")); err != nil {
				t.Fatal(err)
			}
			reconciler := fixture.reconciler(false).materializedConfigActivationReconciler
			releases := releasetransition.ReleasePair{From: "release-b", Target: "release-b"}
			if _, err := reconciler.Observe(context.Background(), releases, releasetransition.ReleaseLinks{}); err != nil || len(fixture.boundary.applied) != 0 {
				t.Fatalf("disabled scope was read or performed writes: %v", err)
			}
		})
	}
}

// Release activation applies yard settings without refusing ignored
// profile-only operator assignments of any yard.
func TestMaterializedActivationIgnoresProfileOnlyOperatorAssignments(t *testing.T) {
	fixture := newSourceScopeFixture(t)
	fixture.program.options.InitPlatform = nil
	fixture.program.options.Incus = &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	fixture.program.options.Executor = nil
	host := filepath.Join(fixture.configHome, "config.env")
	settings, err := os.ReadFile(host)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, host, append(settings, []byte("YARD_CAPS=\nYARD_DEVICES=fuse\n")...), 0o600)
	named := filepath.Join(fixture.configHome, "yards", "named", "config.env")
	settings, err = os.ReadFile(named)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, named, append(settings, []byte("YARD_MOUNTS=cache:/srv/cache:rw:0755\n")...), 0o600)
	reconciler := fixture.reconciler(false).materializedConfigActivationReconciler
	reconciler.yard, reconciler.allLocal = "", true
	releases := releasetransition.ReleasePair{From: "release-b", Target: "release-b"}
	if _, err := reconciler.Observe(context.Background(), releases, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatalf("activation refused ignored profile-only assignments: %v", err)
	}
}
