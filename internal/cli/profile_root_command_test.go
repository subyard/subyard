package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

func profileRootCommandFixture(t *testing.T) (*profileRuntimeActivationReconciler, *ports.RuntimeObservation, *sampleRepairPlatformFixture, *int, *error) {
	t.Helper()
	fixture := newConfigApplyRepairFixture(t, false)
	state := &ports.RuntimeObservation{State: ports.RuntimeStateStale, Actual: strings.Repeat("a", 64), Desired: strings.Repeat("b", 64)}
	platform := &sampleRepairPlatformFixture{initPlatformFixture: newInitPlatformFixture(), observation: state}
	fixture.cli.options.InitPlatform = platform
	request := releasetransition.ProcessRequest{ConfigHome: fixture.cli.env["SUBYARD_CONFIG_HOME"]}
	owner := fixture.cli.profileActivationReconciler(request, "sample-runtime").(*profileRuntimeActivationReconciler)
	calls, failure := new(int), new(error)
	owner.authorize = func(context.Context) error {
		*calls++
		if *failure == nil {
			owner.cli.env["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
		}
		return *failure
	}
	return owner, state, platform, calls, failure
}

// The public diagnostic must survive the release boundary's text and single
// safe-action rules.
func assertPublicRootRefusal(t *testing.T, err error, command string) {
	t.Helper()
	var diagnostic interface{ ActivationDiagnostic() (string, string) }
	if !errors.As(err, &diagnostic) {
		t.Fatalf("refusal has no public diagnostic: %v", err)
	}
	message, retry := diagnostic.ActivationDiagnostic()
	if !strings.Contains(message, "yard default") || !strings.Contains(message, command) ||
		retry != "run sudo "+command+" in a terminal, then rerun yard update" {
		t.Fatalf("refusal does not name the fix: message=%q retry=%q", message, retry)
	}
	for _, text := range []string{message, retry} {
		if len(text) > 512 || strings.TrimSpace(text) != text || strings.ContainsFunc(text, unicode.IsControl) {
			t.Fatalf("unsafe public text %q", text)
		}
	}
	if strings.ContainsAny(retry, ";&|") {
		t.Fatalf("retry is not one safe action: %q", retry)
	}
}

// A stale runtime whose apply runs a root step authorizes sudo after consent and
// before any change; without authorization it is refused with the exact fix.
func TestProfileRuntimeRootCommandAuthorizesOrRefusesBeforeApply(t *testing.T) {
	owner, state, platform, calls, failure := profileRootCommandFixture(t)
	ctx := context.Background()

	// Without a root step nothing asks for sudo.
	if _, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if err := owner.PreflightActivation(ctx); err != nil || *calls != 0 {
		t.Fatalf("preflight without a root step: err=%v calls=%d", err, *calls)
	}

	state.RootCommand = "loginctl enable-linger dev"
	if _, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	*failure = errors.New("sudo authorization is required for root steps in update; rerun 'yard update' in an operator terminal")
	err := owner.PreflightActivation(ctx)
	assertPublicRootRefusal(t, err, "loginctl enable-linger dev")
	if *calls != 1 {
		t.Fatalf("preflight authorized %d times", *calls)
	}
	// Apply rechecks its own observation and changes nothing.
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err == nil || len(platform.applied) != 0 {
		t.Fatalf("apply ran without root: err=%v applied=%v", err, platform.applied)
	} else {
		assertPublicRootRefusal(t, err, "loginctl enable-linger dev")
	}

	// Authorized sudo lets the handler run its root step.
	*failure = nil
	if err := owner.PreflightActivation(ctx); err != nil {
		t.Fatalf("preflight refused authorized sudo: %v", err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); len(platform.applied) != 1 {
		t.Fatalf("authorized apply did not run: err=%v applied=%v", err, platform.applied)
	}
}

// One authorization covers every yard; each yard without it is its own refusal.
func TestProfileRuntimeRootCommandRefusesEachYardOnce(t *testing.T) {
	owner, _, _, calls, failure := profileRootCommandFixture(t)
	*failure = errors.New("no terminal")
	err := owner.authorizeRootCommands(context.Background(), map[string]string{
		"work": "systemctl start user@1000.service", "default": "loginctl enable-linger dev",
	})
	var refusals *domain.Refusals
	if *calls != 1 || !errors.As(err, &refusals) || len(refusals.Unwrap()) != 2 {
		t.Fatalf("refusals = %v calls=%d", err, *calls)
	}
	first, second := refusals.Unwrap()[0].Error(), refusals.Unwrap()[1].Error()
	if !strings.Contains(first, "yard default") || !strings.Contains(second, "yard work") || !strings.Contains(second, "user@1000.service") {
		t.Fatalf("refusals out of order or incomplete: %q %q", first, second)
	}
}

// A root step reports host session facts; a consented recovery plan stays valid
// when it changes.
func TestProfileRuntimeRecoveryDoesNotBindRootCommand(t *testing.T) {
	owner, state, platform, _, _ := profileRootCommandFixture(t)
	ctx := context.Background()
	state.RootCommand = "loginctl enable-linger dev"
	first, err := owner.PrepareActivationRecovery(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil {
		t.Fatal(err)
	}
	state.RootCommand = "systemctl start user@1000.service"
	second, err := owner.PrepareActivationRecovery(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || first != second || owner.rootCommands["default"] != state.RootCommand {
		t.Fatalf("recovery bound the root step: %v %s %s %v", err, first, second, owner.rootCommands)
	}
	state.RootCommand = ""
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); errors.Is(err, domain.ErrPlanStale) || len(platform.applied) != 1 {
		t.Fatalf("recovery went stale on a root step change: %v applied=%v", err, platform.applied)
	}
}
