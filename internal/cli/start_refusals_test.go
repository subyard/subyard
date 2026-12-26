package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// planWriter calls planned once the operation plan is shown, which is the last
// output before a start executes.
type planWriter struct {
	bytes.Buffer
	planned func()
}

func (writer *planWriter) Write(data []byte) (int, error) {
	defer writer.planned()
	return writer.Buffer.Write(data)
}

func (relay relayStart) setIntent(intent string) {
	instance := relay.native.Instances[relay.instance.Project+"/"+relay.instance.Name]
	for _, values := range []map[string]string{instance.Config, instance.LocalConfig} {
		values[resources.StartupIntentKey(relay.definition)] = intent
	}
}

// expectStart runs the start and compares what follows the shown plan.
func (relay relayStart) expectStart(t *testing.T, incus ports.IncusReader, planned func(), change func(*CLI), result, refusal string) {
	t.Helper()
	stdout, stderr := &planWriter{planned: planned}, &bytes.Buffer{}
	options := relay.program.options
	options.Arguments, options.Stdout, options.Stderr = []string{"-Y", "private", "start", "--yes"}, stdout, stderr
	options.Incus, options.Executor, options.NetworkPolicy = incus, relay.native, relay.service
	program := mustNew(t, options)
	change(program)
	code := program.Run(context.Background())
	_, got, found := strings.Cut(stdout.String(), "before desired power commit\n")
	if code != 1 || !found || got != result || stderr.String() != "yard: start: "+refusal+"\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// changingIncus applies change after the first read that follows armed.
type changingIncus struct {
	*stoppedActivationNative
	armed  bool
	change func()
}

func (incus *changingIncus) Instance(ctx context.Context, project, name string) (ports.InstanceInfo, error) {
	instance, err := incus.stoppedActivationNative.Instance(ctx, project, name)
	if incus.armed {
		incus.armed = false
		incus.change()
	}
	return instance, err
}

// The startup scope is its own check: the change falls between the check of the
// captured target and the read of the scope.
func TestStartRefusesAStartupScopeChangedAfterThePlan(t *testing.T) {
	relay := relayStartFixture(t, resources.StartupDisabled, nil)
	incus := &changingIncus{stoppedActivationNative: relay.native, change: func() { relay.setIntent(resources.StartupPending) }}
	runner := &testkit.ScriptedAdapter{}
	relay.expectStart(t, incus, func() { incus.armed = true }, func(program *CLI) { program.options.AdapterRunner = runner },
		"", "operation plan is stale: startup resource scope changed")
	if len(runner.Requests) != 0 {
		t.Fatalf("a stale start changed power: %+v", runner.Requests)
	}
}

// setHandler makes the relay's handler give another assessment when condition holds.
func (relay relayStart) setHandler(t *testing.T, condition, from, to string) {
	t.Helper()
	body, err := os.ReadFile(relay.definition.HandlerPath())
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(`{"schema":"yard.resource-action-assessment.v1","action":"up","changed":true,"consequences":["activate sample relay"]}`, from, to, 1)
	before, after, _ := strings.Cut(string(body), "case ")
	testkit.WriteFile(t, relay.definition.HandlerPath(), []byte(before+"if "+condition+"; then printf '%s\\n' '"+other+"'; exit 0; fi\ncase "+after), 0o700)
}

// What changes while the yard starts leaves it started, but its resource and
// the public route of that resource are not activated.
func TestStartReportsAPendingResourceActivation(t *testing.T) {
	const prepare = `[ "$SUBYARD_RESOURCE_MODE" = prepare ]`
	for _, test := range []struct {
		drift  string
		change func(*testing.T, relayStart)
		want   string
	}{
		{"intent", func(_ *testing.T, relay relayStart) { relay.setIntent(resources.StartupEnabled) }, ""},
		{"activation", func(t *testing.T, relay relayStart) { relay.setHandler(t, prepare, "true", "false") }, ""},
		{"consequences", func(t *testing.T, relay relayStart) {
			relay.setHandler(t, prepare, "activate sample relay", "remove data")
		}, ": startup resource consequences changed"},
	} {
		t.Run(test.drift, func(t *testing.T) {
			relay := relayStartFixture(t, resources.StartupPending, nil)
			runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Apply: func(domain.AdapterRequest) {
				relay.setStatus(t, "Running")
				test.change(t, relay)
			}}}}
			relay.expectStart(t, relay.native, func() {}, func(program *CLI) { program.options.AdapterRunner = runner },
				"  [ ok ] yard-private started (desired=running)\n",
				"yard started but resource activation is pending: operation plan is stale"+test.want)
			if calls, err := os.ReadFile(relay.calls); err != nil || strings.Contains(string(calls), "apply up") {
				t.Fatalf("a stale activation ran: %q, %v", calls, err)
			}
		})
	}
}

// The recheck under the integration lock is the last one before the power change.
func TestStartRefusesAnActivationChangedAfterThePlan(t *testing.T) {
	relay := relayStartFixture(t, resources.StartupPending, nil)
	calls := shellquote.Word(relay.calls)
	relay.setHandler(t, "grep -q planned "+calls+" && [ \"$(grep -c prepare-start "+calls+")\" = 2 ]", "activate sample relay", "remove data")
	runner := &testkit.ScriptedAdapter{}
	relay.expectStart(t, relay.native, func() { testkit.WriteFile(t, relay.calls, []byte("planned\n"), 0o600) },
		func(program *CLI) { program.options.AdapterRunner = runner }, "", "operation plan is stale")
	if len(runner.Requests) != 0 {
		t.Fatalf("a stale start changed power: %+v", runner.Requests)
	}
}

// networkIncus is an Incus port that carries the native network policy.
type networkIncus struct {
	*stoppedActivationNative
	yardnetwork.Host
}

// A start with a pending resource asks for privileges last: it already holds
// the integration lock and has rechecked the captured activation.
func TestStartAsksForPrivilegesAfterTheLockedRecheck(t *testing.T) {
	relay := relayStartFixture(t, resources.StartupPending, nil)
	note := func(line string) string { return "printf '%s\\n' " + line + " >> " + shellquote.Word(relay.calls) }
	lock := filepath.Join(relay.loaded.Context.Paths.ConfigHome, "generated", "integration-locks", "private.lock")
	bin := testkit.TempDir(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	testkit.NewExecFake(t, bin, "sudo").On(testkit.Match{Args: []string{"-n", "true"}}, testkit.Reply{
		Script: "if flock -n " + shellquote.Word(lock) + " true; then " + note("unlocked") + "; else " + note("locked") + "; fi; return 1"})
	relay.expectStart(t, networkIncus{relay.native, relay.host}, func() {
		testkit.WriteFile(t, relay.calls, []byte("planned\n"), 0o600)
	}, func(program *CLI) {
		program.options.NetworkPolicy = nil
		program.effectiveUID = func() int { return 1000 }
		program.operatorTerminal = func() bool { return false }
	}, "", "start needs root to activate its startup resource: sudo authorization is required for root steps in start; rerun 'yard start' in an operator terminal")
	// Execution prepares the plan again, then rechecks it under the lock.
	if calls, err := os.ReadFile(relay.calls); err != nil || string(calls) != "planned\nprepare-start up\nprepare-start up\nlocked\n" {
		t.Fatalf("effects after the plan = %q, %v", calls, err)
	}
}

// A started yard whose installed profiles cannot be waited for stays started;
// the wait is announced before the first readiness check.
func TestStartReportsProfileReadiness(t *testing.T) {
	const started = "  [ ok ] yard started (desired=running)\n"
	for _, test := range []struct{ name, result, refusal string }{
		{"identity", started, "identity readiness is unavailable: $CONFIG (persistent settings directory): cannot read configuration source: source is missing (observed metadata unavailable)"},
		{"context", started, "installed profile context is unavailable: fixture guest is unresponsive"},
		{"pending", started + "  waiting for installed profile services\n", "profile readiness is pending: profile sample startup: readiness check unavailable; hint: run yard migrate to repair; inspect the profile service"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t)
			output, seen := filepath.Join(fixture.Root, "stdout"), filepath.Join(fixture.Root, "seen")
			fixture.Write("config/profiles/sample/profile.json", `{"schema_version":1,"startup_readiness":"startup.sh"}`)
			fixture.Write("config/profiles/sample/startup.sh", "#!/bin/sh\ncat "+shellquote.Word(output)+" > "+shellquote.Word(seen)+"\nexit 19\n", 0o700)
			if test.name != "identity" {
				fixture.Write(filepath.Join(fixture.ConfigHome, "config.env"), "")
			}
			incus := sessionIncus("Stopped")
			options := Options{Incus: incus, Executor: incus, NetworkPolicy: allowTestNetworkPolicy()}
			options.InitPlatform = &appliedProfilesPlatformFixture{appliedSelectionPlatformFixture: &appliedSelectionPlatformFixture{
				initPlatformFixture: newInitPlatformFixture(), settings: map[string]string{"DEV_USER": "dev", "DEV_UID": "1000"}}, profiles: []string{"sample"}, known: true}
			if test.name == "context" {
				options.InitPlatform = unreadableAppliedPlatformFixture{newInitPlatformFixture()}
			}
			options.AdapterRunner = &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Apply: func(domain.AdapterRequest) {
				instance := incus.Instances["subyard/yard"]
				instance.Status = "Running"
				incus.Instances["subyard/yard"] = instance
			}}}}
			stdout, err := os.Create(output)
			if err != nil {
				t.Fatal(err)
			}
			defer stdout.Close()
			options.Stdout = stdout
			run := fixture.Run(options, "start", "--yes")
			_, result, _ := strings.Cut(fixture.Read(output), "before desired power commit\n")
			got := strings.ReplaceAll(run.Stderr, fixture.ConfigHome, "$CONFIG")
			if run.Code != 1 || result != test.result || got != "yard: start: yard started (desired=running) but "+test.refusal+"\n" {
				t.Fatalf("code=%d stdout=%q stderr=%q", run.Code, result, got)
			}
			if observed, _ := os.ReadFile(seen); test.name == "pending" && !strings.HasSuffix(string(observed), test.result) {
				t.Fatalf("the readiness check started after %q", observed)
			}
		})
	}
}

// A run refuses a relative state directory while it loads the configuration, so
// only the status report itself can meet a project state that does not open.
func TestStatusReportsProjectStateThatDoesNotOpen(t *testing.T) {
	fixture := newFixture(t)
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Incus: lifecycleIncus(), Stdout: &stdout, Stderr: &stderr})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	loaded.Context.Paths.StateDir = "relative"
	if code := program.printYardStatus(context.Background(), loaded, false); code != 1 || stdout.String() != "" ||
		stderr.String() != "yard: open project state: state directory must be absolute\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
}
