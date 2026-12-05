package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// A stale runtime whose apply runs a host command through sudo is refused after
// consent and before any change when sudo cannot run without a terminal; the
// refusal names the exact command that fixes it.
func TestProfileRuntimeRootCommandRefusesBeforeApplyWithoutDetachedSudo(t *testing.T) {
	fixture := newConfigApplyRepairFixture(t, false)
	state := ports.RuntimeObservation{State: ports.RuntimeStateStale, Actual: strings.Repeat("a", 64), Desired: strings.Repeat("b", 64)}
	platform := &sampleRepairPlatformFixture{initPlatformFixture: newInitPlatformFixture(), observation: &state}
	fixture.cli.options.InitPlatform = platform
	probes, detached := 0, false
	fixture.cli.detachedRoot = func(context.Context) bool { probes++; return detached }
	ctx := context.Background()
	request := releasetransition.ProcessRequest{ConfigHome: fixture.cli.env["SUBYARD_CONFIG_HOME"]}
	owner := fixture.cli.profileActivationReconciler(request, "sample-runtime").(*profileRuntimeActivationReconciler)

	// Without a root step nothing probes sudo.
	if _, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if err := owner.PreflightActivation(ctx); err != nil || probes != 0 {
		t.Fatalf("preflight without a root step: err=%v probes=%d", err, probes)
	}

	state.RootCommand = "loginctl enable-linger dev"
	if _, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	err := owner.PreflightActivation(ctx)
	var diagnostic interface{ ActivationDiagnostic() (string, string) }
	if !errors.As(err, &diagnostic) {
		t.Fatalf("preflight did not refuse with a public diagnostic: %v", err)
	}
	message, retry := diagnostic.ActivationDiagnostic()
	if !strings.Contains(message, "yard default") || !strings.Contains(message, "loginctl enable-linger dev") ||
		retry != "run sudo loginctl enable-linger dev in a terminal, then rerun yard update" {
		t.Fatalf("refusal does not name the fix: message=%q retry=%q", message, retry)
	}
	// Apply rechecks its own observation and changes nothing.
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err == nil || len(platform.applied) != 0 {
		t.Fatalf("apply ran without root: err=%v applied=%v", err, platform.applied)
	}

	// Root, or sudo that works without a terminal, lets the handler run it.
	detached = true
	if err := owner.PreflightActivation(ctx); err != nil {
		t.Fatalf("preflight refused available root: %v", err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); len(platform.applied) != 1 {
		t.Fatalf("apply with root did not run: err=%v applied=%v", err, platform.applied)
	}
}
