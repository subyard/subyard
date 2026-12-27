package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application/lifecycle"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestStartProfileWaitUsesAppliedOwnerAfterCommitAndPublication(t *testing.T) {
	for _, scenario := range []string{"ready", "retry-refused", "refusal", "rename-marker", "missing-applied", "partial-applied"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newConfigApplyRepairFixture(t, false)
			options := fixture.cli.options
			root := options.RepositoryRoot
			publication, checked := filepath.Join(root, "publication"), filepath.Join(root, "profile-checked")
			writeCLIFile(t, filepath.Join(root, "config/profiles/sample/profile.json"), `{"schema_version":1,"startup_readiness":"startup.sh"}`, 0600)
			state := `{"state":"ready"}`
			if scenario == "refusal" {
				state = `{"state":"starting","reason":"synthetic service is reconnecting","hint":"run yard migrate to repair"}`
			}
			writeCLIFile(t, filepath.Join(root, "config/profiles/sample/startup.sh"), fmt.Sprintf(`#!/bin/sh
[ "$DEV_USER:$DEV_UID:$ENVIRONMENT_PROFILES" = dev:1000:sample ] || exit 19
[ -f %q ] || exit 20
case "$SUBYARD_STARTUP_REMAINING_MS" in ''|*[!0-9]*) exit 21 ;; esac
printf x >> %q
printf '%%s\n' '%s'
`, publication, checked, state), 0700)
			platform := &appliedProfilesPlatformFixture{appliedSelectionPlatformFixture: &appliedSelectionPlatformFixture{
				initPlatformFixture: newInitPlatformFixture(), settings: map[string]string{"DEV_USER": "dev", "DEV_UID": "1000"}}, profiles: []string{"sample"}, known: true}
			if scenario == "partial-applied" {
				platform.settings = map[string]string{"DEV_USER": "dev"}
			}
			if scenario == "missing-applied" {
				platform.settings = nil
			}
			options.InitPlatform, options.NetworkPolicy = platform, allowTestNetworkPolicy()
			native := options.Incus.(*testkit.Incus)
			key := "subyard/yard"
			instance := native.Instances[key]
			instance.Status = "Stopped"
			instance.Config = map[string]string{
				"user.subyard.desired_power": "stopped", "user.subyard.managed": "true",
				"user.subyard.name": "default", "user.subyard.bridge": "incusbr0",
				"user.subyard.initialized": "true", "boot.autostart": "false",
				"user.subyard.deferred_publication.synthetic": `{"version":1,"device":{"listen":"tcp:192.0.2.12:8080"}}`,
			}
			native.Instances[key] = instance
			runner := &testkit.ScriptedAdapter{}
			options.AdapterRunner = runner
			program := mustNew(t, options)
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			loaded.Context.DevUser, loaded.Context.DevUID = "next-user", 1002
			loaded.Environment["DEV_USER"], loaded.Environment["DEV_UID"] = "next-user", "1002"
			loaded.Environment["ENVIRONMENT_PROFILES"] = ""
			if scenario == "rename-marker" {
				writeCLIFile(t, config.DeveloperIdentityMarkerPath(loaded.Context.Paths.ConfigHome, "default"), `{}`, 0600)
			}
			definition, _ := program.manifest.Lookup("start")
			prepared := &preparedCommand{CLI: admitPreparedFixture(program), Definition: definition, Loaded: loaded, Arguments: []string{"--yes"}}
			if err := prepared.prepareLifecycle(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			if err := prepared.preparePlan(context.Background()); err != nil {
				t.Fatal(err)
			}
			ok := domain.AdapterResult{Schema: 1, OperationID: prepared.Plan.OperationID, Status: "ok"}
			runner.Steps = []testkit.AdapterStep{{Result: ok, Apply: func(domain.AdapterRequest) {
				instance := native.Instances[key]
				instance.Status = "Running"
				native.Instances[key] = instance
			}}, {Result: ok, Apply: func(request domain.AdapterRequest) {
				if native.Instances[key].Config["user.subyard.desired_power"] != "running" ||
					len(request.Arguments) != 2 || request.Arguments[1] != "--publication-retry-only" {
					t.Fatal("publication retry did not follow power commit", request)
				}
				testkit.WriteFile(t, publication, nil, 0600)
			}}}
			if scenario == "retry-refused" {
				testkit.WriteFile(t, publication, nil, 0600)
				runner.Steps[1].Err = errors.New("synthetic refusal")
			}
			orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, loaded, nil, &definition)
			if _, err := prepared.Confirm(context.Background(), orchestrator, true); err != nil {
				t.Fatal(err)
			}
			// A second check follows the first answer of a service that is still starting.
			ctx := testkit.ContextExpiringWhen(t, func() bool {
				calls, _ := os.ReadFile(checked)
				return len(calls) > 1
			})
			var diagnostics bytes.Buffer
			result, err := prepared.execute(ctx, orchestrator, &diagnostics)
			if scenario == "refusal" {
				var refusal *profile.StartupRefusal
				if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "yard started (desired=running)") || refusal.Reason != "synthetic service is reconnecting" || !strings.Contains(refusal.Hint, "yard migrate") {
					t.Fatalf("lost readiness refusal: %v", err)
				}
			} else if err != nil || result.Status != "ok" {
				t.Fatalf("start: %+v %v", result, err)
			}
			if warned := strings.Contains(diagnostics.String(), "publication on tcp:192.0.2.12:8080 waits for its address and its retry is not scheduled: synthetic refusal"); warned != (scenario == "retry-refused") {
				t.Fatalf("publication warning: %s", diagnostics.String())
			}
			_, probeErr := os.Stat(checked)
			if (probeErr == nil) != (scenario == "ready" || scenario == "retry-refused" || scenario == "refusal") {
				t.Fatalf("unexpected profile probe in %s: %v", scenario, probeErr)
			}
			if actual := native.Instances[key]; actual.Status != "Running" || actual.Config["user.subyard.desired_power"] != "running" || len(runner.Requests) != 2 {
				t.Fatal("profile refusal lost committed power or publication retry", actual, runner.Requests)
			}
		})
	}
}

func TestStartProfileReadinessBudgetExcludesSlowPhysicalBoot(t *testing.T) {
	fixture := newConfigApplyRepairFixture(t, false)
	options := fixture.cli.options
	root := options.RepositoryRoot
	checked := filepath.Join(root, "slow-boot-profile-checked")
	writeCLIFile(t, filepath.Join(root, "config/profiles/sample/profile.json"), `{"schema_version":1,"startup_readiness":"startup.sh"}`, 0600)
	writeCLIFile(t, filepath.Join(root, "config/profiles/sample/startup.sh"), fmt.Sprintf(`#!/bin/sh
[ "$SUBYARD_STARTUP_REMAINING_MS" -gt 25000 ] || exit 19
: > %q
printf '%%s\n' '{"state":"ready"}'
`, checked), 0700)
	options.InitPlatform = &appliedProfilesPlatformFixture{appliedSelectionPlatformFixture: &appliedSelectionPlatformFixture{
		initPlatformFixture: newInitPlatformFixture(), settings: map[string]string{"DEV_USER": "dev", "DEV_UID": "1000"}}, profiles: []string{"sample"}, known: true}
	program := mustNew(t, options)
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	if err := program.startedProfiles().WaitReady(context.Background(), loaded, time.Now().Add(-10*time.Minute), lifecycleReporter{output: &bytes.Buffer{}}); err != nil {
		t.Fatalf("physical boot consumed the profile readiness budget: %v", err)
	}
	if _, err := os.Stat(checked); err != nil {
		t.Fatal("applied profile was not observed", err)
	}
}

func TestLifecycleStartAnchorPrecedesPhysicalEffects(t *testing.T) {
	cliFixture := newFixture(t, withWorkingDir(""))
	root, environment := cliFixture.Root, cliFixture.Environment
	native := lifecycleIncus()
	runner := &testkit.ScriptedAdapter{}
	program := cliFixture.New(Options{RepositoryRoot: root, WorkingDir: root, Environment: environment,
		Incus: native, AdapterRunner: runner, NetworkPolicy: allowTestNetworkPolicy()})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	execution := &lifecycle.Execution{Action: "start"}
	if err := program.yardLifecycle(loaded).Observe(context.Background(), execution); err != nil {
		t.Fatal(err)
	}
	orchestrator := program.operationOrchestrator("start-anchor", loaded, nil, nil)
	plan, err := orchestrator.PlanAction(context.Background(), loaded.Context, "start", domain.RemoteOnController,
		"yard.start", domain.ActionDelta{Changed: true, Consequences: []string{"start selected yard"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	var captured time.Time
	before := time.Now()
	runner.Steps = []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, OperationID: plan.OperationID, Status: "ok"}, Apply: func(domain.AdapterRequest) {
		captured = execution.Started
		if captured.IsZero() || captured.Before(before) || captured.After(time.Now()) {
			t.Fatal("physical start has no invocation anchor")
		}
		instance := native.Instances["subyard/yard"]
		instance.Status = "Running"
		native.Instances["subyard/yard"] = instance
	}}}
	if _, err := program.yardLifecycle(loaded).ChangePower(context.Background(), execution, program.lifecycleRun(execution.Action, orchestrator, plan, &bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	if execution.Started != captured {
		t.Fatal("physical startup anchor was reset after the adapter")
	}
}
