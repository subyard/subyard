package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
	"github.com/Subyard/Subyard/internal/testkit"
)

func newBootstrapCommandFixture(t *testing.T, options ...fixtureOption) (*cliFixture, string) {
	t.Helper()
	fixture, applyLog := newResourceCommandFixture(t, append(options, withWorkingDir(""))...)
	root := fixture.Root
	// The shipped selection names a shipped package.
	if err := os.MkdirAll(filepath.Join(root, "config", "profiles", "existing"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(root, "config", "profiles", "existing", "profile.conf"), "", 0o644)
	path := filepath.Join(root, "config", "profiles", "fixture", "resources", "demo.res")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content = []byte(strings.ReplaceAll(string(content), "run run host-change reversible", "run run bootstrap-change recreatable"))
	content = []byte(strings.ReplaceAll(string(content), `ACTION="run-purge run persistent-data-destruction irreversible"`+"\n", ""))
	content = append(content, []byte("BOOTSTRAP=profile\nPROXY=\"demo DEMO_ADVERTISE_HOST DEMO_HOST_PORT tcp:127.0.0.1:6768 loopback-or-tailscale\"\n")...)
	writeCLIFile(t, path, string(content), 0600)
	writeCLIFile(t, filepath.Join(root, "config", "host.env"), "ENVIRONMENT_PROFILES=existing\n", 0600)
	writeCLIFile(t, filepath.Join(root, "config", "profiles", "fixture", "profile.json"), `{
 "schema_version":1,"settings":[
 {"name":"DEMO_ADVERTISE_HOST","type":"string","scopes":["shipped","host","yard","command"],"application":"next-command","optional":true},
 {"name":"DEMO_HOST_PORT","type":"port","scopes":["shipped","host","yard","command"],"application":"next-command","optional":true,"minimum":1,"maximum":65535,"host_listener":true},
 {"name":"OTHER_LISTENER_PORT","type":"port","scopes":["shipped","host","yard","command"],"application":"next-command","optional":true,"minimum":1,"maximum":65535,"host_listener":true}
 ]}`, 0o600)
	return fixture, applyLog
}

func TestResourceBootstrapProfileCASFailureDoesNotReserveEndpoint(t *testing.T) {
	fixture, _ := newBootstrapCommandFixture(t)
	root := fixture.Root
	if err := os.MkdirAll(filepath.Join(root, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	program := fixture.New(Options{})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.resources.Lookup("demo")
	path := filepath.Join(root, "state", "yards", "default", "config.env")
	snapshot, err := settings.ReadTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := program.setup().ResourceReservedPorts(loaded, definition)
	if err != nil {
		t.Fatal(err)
	}
	b := &setup.Bootstrap{Initial: loaded, Loaded: loaded, Definition: definition,
		SelectionPath: path, Selection: snapshot, SelectionEdit: config.ProfileEdit{Assignments: []config.PersistentAssignment{{Name: config.ProfileListSetting, Value: "existing fixture"}}},
		Request: resourceendpoint.Request{Directory: filepath.Join(root, "data", "resource-endpoints"), Yard: "default", Resource: "fixture.demo", Host: "127.0.0.1", PreferredPort: 6768, ReservedPorts: reserved}}
	probes := 0
	b.Manager = resourceendpoint.Manager{Occupied: func(context.Context, string, int) (bool, error) {
		probes++
		if probes == 3 {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			writeCLIFile(t, path, "ENVIRONMENT_PROFILES=concurrent\n", 0600)
		}
		return false, nil
	}}
	plan, err := b.Manager.Preview(context.Background(), b.Request)
	if err != nil {
		t.Fatal(err)
	}
	b.Endpoint = &plan
	err = b.Apply(context.Background(), program.setup())
	if !errors.Is(err, config.ErrPersistentTargetStale) {
		t.Fatalf("error=%v", err)
	}
	_, _, exists, readErr := resourceendpoint.ReadSaved(b.Request.Directory, b.Request.Yard, nil, b.Request.Resource)
	if readErr != nil || exists {
		t.Fatalf("stale profile wrote endpoint: exists=%v error=%v", exists, readErr)
	}
}

func TestResourceEndpointReservesPortsOfStoppedLocalYards(t *testing.T) {
	fixture, _ := newBootstrapCommandFixture(t)
	root := fixture.Root
	for name, contents := range map[string]string{
		"other":  "SSH_PORT=6769\nDEMO_HOST_PORT=6768\nOTHER_LISTENER_PORT=6770\n",
		"remote": "ACCESS_KIND=remote\nOWNER_ENDPOINT=owner.example\nOWNER_YARD_NAME=default\nSSH_PORT=6771\nDEMO_HOST_PORT=6772\n",
	} {
		path := filepath.Join(root, "state", "yards", name, "config.env")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		writeCLIFile(t, path, contents, 0600)
	}
	program := fixture.New(Options{})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.resources.Lookup("demo")
	ports, err := program.setup().ResourceReservedPorts(loaded, definition)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []int{6768, 6769, 6770} {
		if !slices.Contains(ports, expected) {
			t.Fatalf("configured local port %d not reserved: %v", expected, ports)
		}
	}
	for _, remote := range []int{6771, 6772} {
		if slices.Contains(ports, remote) {
			t.Fatalf("reserved remote owner's port %d", remote)
		}
	}
}

func TestResourceBootstrapPersistsEndpointAndLoadsItForNextCommand(t *testing.T) {
	fixture, _ := newBootstrapCommandFixture(t)
	root := fixture.Root
	path := filepath.Join(root, "config", "profiles", "fixture", "resources", "demo.res")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, path, string(content)+"ENDPOINT_DEFAULTS=\"tailscale-self 6768\"\n", 0600)
	writeCLIFile(t, filepath.Join(root, "config", "host.env"), "ENVIRONMENT_PROFILES=existing\nDEMO_ADVERTISE_HOST=127.0.0.1\nDEMO_HOST_PORT=16768\n", 0600)
	platform := newInitPlatformFixture()
	var stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"demo", "run", "--yes"}, WorkingDir: root, Stderr: &stderr, InitPlatform: platform})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	host, port, exists, err := resourceendpoint.ReadSaved(filepath.Join(root, "data", "resource-endpoints"), "default", nil, "fixture.demo")
	if err != nil || !exists || host != "127.0.0.1" || port != 16768 {
		t.Fatalf("saved=%q:%d exists=%v err=%v", host, port, exists, err)
	}
	// Removing the manual defaults must retain the endpoint chosen on first up.
	writeCLIFile(t, filepath.Join(root, "config", "host.env"), "ENVIRONMENT_PROFILES=existing\n", 0600)
	var status bytes.Buffer
	next := fixture.New(Options{Arguments: []string{"demo", "status"}, Stdout: &status})
	loaded, err := next.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Environment["ENVIRONMENT_PROFILES"] != "existing fixture" || loaded.Environment["DEMO_HOST_PORT"] != "16768" || loaded.Environment["DEMO_ADVERTISE_HOST"] != "127.0.0.1" {
		t.Fatal("next command lost saved profile or endpoint")
	}
	next = fixture.New(Options{Arguments: []string{"demo", "status"}, Stdout: &status})
	if code := next.Run(context.Background()); code != 0 {
		t.Fatalf("status failed: %d", code)
	}
	if !strings.Contains(status.String(), "127.0.0.1:16768") || !strings.Contains(status.String(), "saved") {
		t.Fatalf("status omitted saved endpoint: %s", status.String())
	}
}

func TestResourceBootstrapRunsWithoutOptionalEndpoint(t *testing.T) {
	const present = `{"BackendState":"Running","Self":{"TailscaleIPs":["100.64.1.2"]}}`
	for _, test := range []struct {
		name, policy, tailscale string
		mode                    os.FileMode
		code                    int
		endpoint                string
	}{
		{"absent", " optional", "", 0, 0, "none"},
		{"absent but required", "", "", 0, 1, ""},
		{"connected", " optional", "echo '" + present + "'", 0o700, 0, "assigned"},
		{"connected and required", "", "echo '" + present + "'", 0o700, 0, "unset"},
		// A provider that is there but does not work is never skipped.
		{"failing", " optional", "exit 1", 0o700, 1, ""},
		{"stopped", " optional", `echo '{"BackendState":"Stopped"}'`, 0o700, 1, ""},
		{"invalid status", " optional", "echo '{'", 0o700, 1, ""},
		{"not executable", " optional", "exit 0", 0o600, 1, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, _ := newBootstrapCommandFixture(t)
			resources := filepath.Join(fixture.Root, "config", "profiles", "fixture", "resources")
			descriptor, handler := filepath.Join(resources, "demo.res"), filepath.Join(resources, "demo", "handler.sh")
			content, err := os.ReadFile(descriptor)
			if err != nil {
				t.Fatal(err)
			}
			writeCLIFile(t, descriptor, string(content)+"ENDPOINT_DEFAULTS=\"tailscale-self 6768"+test.policy+"\"\n", 0o600)
			if content, err = os.ReadFile(handler); err != nil {
				t.Fatal(err)
			}
			report := "set -eu\n[ \"${SUBYARD_RESOURCE_MODE:-}\" != apply ] || printf '%s' \"${SUBYARD_RESOURCE_ENDPOINT:-unset}\" >\"$SUBYARD_REPOSITORY_ROOT/endpoint.log\"\n"
			writeCLIFile(t, handler, strings.Replace(string(content), "set -eu\n", report, 1), 0o700)
			// Only these tools exist, so the test computer's own Tailscale does not count.
			bin := testkit.TempDir(t)
			for _, tool := range []string{"sh", "wc"} {
				path, err := exec.LookPath(tool)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
					t.Fatal(err)
				}
			}
			testkit.WriteFile(t, filepath.Join(bin, "ss"), []byte("#!/bin/sh\n"), 0o700)
			if test.tailscale != "" {
				testkit.WriteFile(t, filepath.Join(bin, "tailscale"), []byte("#!/bin/sh\n"+test.tailscale+"\n"), test.mode)
			}
			var stdout, stderr bytes.Buffer
			run := func(arguments ...string) int {
				program := fixture.New(Options{Arguments: arguments, WorkingDir: fixture.Root, Stdout: &stdout, Stderr: &stderr, InitPlatform: newInitPlatformFixture()})
				program.baseEnv["PATH"] = bin
				return program.Run(context.Background())
			}
			if code := run("demo", "run", "--yes"); code != test.code {
				t.Fatalf("code=%d stderr=%s", code, stderr.String())
			}
			reported, _ := os.ReadFile(filepath.Join(fixture.Root, "endpoint.log"))
			if string(reported) != test.endpoint {
				t.Fatalf("handler endpoint=%q", reported)
			}
			_, _, saved, err := resourceendpoint.ReadSaved(filepath.Join(fixture.Root, "data", "resource-endpoints"), "default", nil, "fixture.demo")
			if err != nil || saved != (test.tailscale != "" && test.code == 0) {
				t.Fatalf("saved=%v err=%v", saved, err)
			}
			if test.endpoint != "none" {
				return
			}
			if code := run("demo", "status"); code != 0 || !strings.Contains(stdout.String(), "Endpoint: none (optional); demo run selects one") {
				t.Fatalf("status code=%d output=%s", code, stdout.String())
			}
		})
	}
}

// The status probes and the resource commands tell a handler the same about an
// optional endpoint, so they cannot disagree on whether it is a fault.
func TestStatusProbesReceiveOptionalEndpointState(t *testing.T) {
	for _, test := range []struct{ policy, settings, want string }{
		{" optional", "", "none"},
		{" optional", "DEMO_HOST_PORT=16768\n", "none"},
		{" optional", "DEMO_ADVERTISE_HOST=127.0.0.1\nDEMO_HOST_PORT=16768\n", "assigned"},
		{"", "", "unset"},
	} {
		fixture, _ := newBootstrapCommandFixture(t)
		resources := filepath.Join(fixture.Root, "config", "profiles", "fixture", "resources")
		descriptor := filepath.Join(resources, "demo.res")
		content, err := os.ReadFile(descriptor)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIFile(t, descriptor, string(content)+"ENDPOINT_DEFAULTS=\"tailscale-self 6768"+test.policy+"\"\nREADINESS=v1\n", 0o600)
		writeCLIFile(t, filepath.Join(resources, "demo", "handler.sh"), `#!/bin/sh
printf '%s=%s\n' "$1" "${SUBYARD_RESOURCE_ENDPOINT:-unset}" >>"$SUBYARD_REPOSITORY_ROOT/endpoint.log"
[ "$1" != readiness ] || echo '{"state":"ready"}'
`, 0o700)
		writeCLIFile(t, filepath.Join(fixture.Root, "config", "host.env"), "ENVIRONMENT_PROFILES=fixture\n"+test.settings, 0o600)
		program := fixture.New(Options{Incus: &testkit.Incus{}})
		loaded, err := program.loadContext("default")
		if err != nil {
			t.Fatal(err)
		}
		facts, err := program.localStatusFacts(loaded, nil).ReadStatusFacts(context.Background(), loaded.Context, true)
		if err != nil || len(facts.Shared) != 1 || facts.Shared[0].State != "up" {
			t.Fatalf("status=%+v err=%v", facts.Shared, err)
		}
		definition, _ := program.resources.Lookup("demo")
		command, ok := program.resourceService().ApplyEnvironment(loaded, definition, "", "", "")["SUBYARD_RESOURCE_ENDPOINT"]
		if !ok {
			command = "unset"
		}
		probes, _ := os.ReadFile(filepath.Join(fixture.Root, "endpoint.log"))
		if string(probes) != "is-up="+test.want+"\nreadiness="+test.want+"\n" || command != test.want {
			t.Errorf("policy=%q settings=%q: probes=%q command=%q", test.policy, test.settings, probes, command)
		}
	}
}

func TestResourceBootstrapPreservesProfilesAndInitializesAfterConsent(t *testing.T) {
	fixture, applyLog := newBootstrapCommandFixture(t)
	root := fixture.Root
	platform := newInitPlatformFixture()
	selection := filepath.Join(root, "state", "yards", "default", "config.env")
	prompt := &callbackPrompt{callback: func() {
		if len(platform.applied) != 0 {
			t.Fatal("init ran before consent")
		}
		if _, err := os.Stat(selection); !os.IsNotExist(err) {
			t.Fatalf("profile written before consent: %v", err)
		}
	}}
	var stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"demo", "run"}, WorkingDir: root, Stderr: &stderr, Prompt: prompt, InitPlatform: platform})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	if len(platform.applied) == 0 {
		t.Fatal("bootstrap skipped init")
	}
	content, err := os.ReadFile(selection)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "ENVIRONMENT_PROFILES_ADD='fixture'") {
		t.Fatalf("lost existing profile: %s", content)
	}
	if got := readResourceApplyLog(t, applyLog); got != "run\n" {
		t.Fatalf("apply=%q", got)
	}
}

func TestResourceBootstrapResumesResourceAfterPlatformRebuild(t *testing.T) {
	fixture, _ := newBootstrapCommandFixture(t)
	program := fixture.New(Options{
		InitPlatform: newInitPlatformFixture()})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.resources.Lookup("demo")
	bootstrap, err := program.setup().PrepareResourceBootstrap(context.Background(), loaded, definition, []string{"run", "--fixture-value", "two words"})
	if err != nil || bootstrap == nil || bootstrap.Init == nil {
		t.Fatalf("bootstrap=%#v err=%v", bootstrap, err)
	}
	// Applying bootstrap rebuilds the real adapter after acquiring sudo privileges.
	program.options.InitPlatform = nil
	bootstrap.Init.RebuildPlatform(program.setup())
	runtime := nativeRuntime(bootstrap.Init.Platform)
	if runtime.ResourceCommand != "demo" || !slices.Equal(runtime.ResourceArguments, []string{"run", "--fixture-value", "two words"}) {
		t.Fatalf("retained adapter rebuild lost the outer resource command: %q, %q", runtime.ResourceCommand, runtime.ResourceArguments)
	}
}

func TestResourceBootstrapKeepsGitOnlyYardSettingsAsFallback(t *testing.T) {
	fixture, _ := newBootstrapCommandFixture(t)
	root, environment := fixture.Root, fixture.Environment
	descriptor := filepath.Join(root, "config", "profiles", "fixture", "resources", "demo.res")
	content, err := os.ReadFile(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, descriptor, string(content)+"ENDPOINT_DEFAULTS=\"tailscale-self 6768\"\n", 0o600)
	writeCLIFile(t, filepath.Join(root, "config", "ports.env"), "SSH_PORT=2222\n", 0o600)
	configHome := filepath.Join(root, "state")
	cached := filepath.Join(configHome, config.GitSettingsRelativePath, "yards", "cached", "config.env")
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "ENVIRONMENT_PROFILES=existing\nYARD_IMAGE=cache:image\n"
	testkit.WriteFile(t, cached, []byte(original), 0o600)
	if err := configsync.RegisterSourceOrigin(configHome, testkit.TempDir(t), ""); err != nil {
		t.Fatal(err)
	}
	platform := newInitPlatformFixture()
	environment = append(environment, "DEMO_ADVERTISE_HOST=127.0.0.1", "DEMO_HOST_PORT=16768")
	program := fixture.New(Options{Environment: environment, InitPlatform: platform})
	loaded, err := program.loadContext("cached")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.resources.Lookup("demo")
	arguments := []string{"run", "--fixture-value", "two words"}
	bootstrap, err := program.setup().PrepareResourceBootstrap(context.Background(), loaded, definition, arguments)
	if err != nil || bootstrap == nil || bootstrap.Init == nil {
		t.Fatalf("bootstrap=%#v err=%v", bootstrap, err)
	}
	if err := bootstrap.Apply(context.Background(), program.setup()); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(configHome, "yards", "cached", "config.env")
	content, err = os.ReadFile(local)
	if err != nil || string(content) != "ENVIRONMENT_PROFILES_ADD='fixture'\n" {
		t.Fatalf("local profile selection copied cached settings: %q, %v", content, err)
	}
	host, port, exists, err := resourceendpoint.ReadSaved(filepath.Join(root, "data", "resource-endpoints"), "cached", nil, "fixture.demo")
	if err != nil || !exists || host != "127.0.0.1" || port != 16768 {
		t.Fatalf("saved endpoint=%q:%d exists=%v err=%v", host, port, exists, err)
	}
	content, err = os.ReadFile(cached)
	if err != nil || string(content) != original {
		t.Fatalf("resource bootstrap changed cached settings: %q, %v", content, err)
	}
	nextProgram := fixture.New(Options{Environment: environment})
	next, err := nextProgram.loadContext("cached")
	if err != nil {
		t.Fatal(err)
	}
	if next.Environment["ENVIRONMENT_PROFILES"] != "existing fixture" || next.Environment["YARD_IMAGE"] != "cache:image" {
		t.Fatalf("next command lost local selection or Git fallback: profiles=%q image=%q", next.Environment["ENVIRONMENT_PROFILES"], next.Environment["YARD_IMAGE"])
	}
	// Retained execution rebuilds the adapter after publishing the local selection.
	program.options.InitPlatform = nil
	bootstrap.Init.RebuildPlatform(program.setup())
	runtime := nativeRuntime(bootstrap.Init.Platform)
	if runtime.Yard.YardName != "cached" || runtime.ResourceCommand != "demo" || !slices.Equal(runtime.ResourceArguments, arguments) {
		t.Fatalf("retained adapter rebuild lost the selected yard or outer resource arguments: %s, %q, %q", runtime.Yard.YardName, runtime.ResourceCommand, runtime.ResourceArguments)
	}
}

func TestResourceBootstrapDeclineLeavesSelectionAndInitUntouched(t *testing.T) {
	fixture, applyLog := newBootstrapCommandFixture(t)
	root := fixture.Root
	platform := newInitPlatformFixture()
	prompt := &testkit.Prompt{Answers: []bool{false}}
	var stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"demo", "run"}, WorkingDir: root, Stderr: &stderr, Prompt: prompt, InitPlatform: platform})
	if code := program.Run(context.Background()); code != 1 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	if len(prompt.Requests) != 1 || prompt.Requests[0].Default != "yes" {
		t.Fatalf("prompts=%#v", prompt.Requests)
	}
	if !strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"), "profile") {
		t.Fatal("prompt omitted profile selection")
	}
	if len(platform.applied) != 0 {
		t.Fatal("declined bootstrap initialized yard")
	}
	for _, path := range []string{applyLog, filepath.Join(root, "state", "yards", "default", "config.env")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("declined bootstrap wrote %s: %v", path, err)
		}
	}
}

func TestResourceBootstrapRejectsSelectionDriftBeforeInit(t *testing.T) {
	fixture, applyLog := newBootstrapCommandFixture(t)
	root := fixture.Root
	platform := newInitPlatformFixture()
	selection := filepath.Join(root, "state", "yards", "default", "config.env")
	prompt := &callbackPrompt{callback: func() {
		if err := os.MkdirAll(filepath.Dir(selection), 0700); err != nil {
			t.Fatal(err)
		}
		writeCLIFile(t, selection, "ENVIRONMENT_PROFILES=changed\n", 0600)
	}}
	var stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"demo", "run"}, WorkingDir: root, Stderr: &stderr, Prompt: prompt, InitPlatform: platform})
	if code := program.Run(context.Background()); code != 1 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	if len(platform.applied) != 0 {
		t.Fatal("stale bootstrap initialized yard")
	}
	if _, err := os.Stat(applyLog); !os.IsNotExist(err) {
		t.Fatalf("stale bootstrap reached resource: %v", err)
	}
}

func TestResourceBootstrapRetainsPendingMetadataRepairAndPreservesReadyNoOp(t *testing.T) {
	for _, pending := range []bool{false, true} {
		digest := strings.Repeat("b", 64)
		metadata := "[[],\"matching metadata fingerprint\"]"
		if pending {
			metadata = "null"
		}
		incus := &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "running"}}, ExecSteps: []testkit.IncusExecStep{
			{Result: ports.InstanceExecResult{Stdout: []byte(`{"projects":"` + digest + `","wiring":"` + digest + `","roots":["/srv/workspaces/sample"]}`)}},
			{Result: ports.InstanceExecResult{Stdout: []byte(`{"projects":"` + digest + `","expected":[{"metadata":` + metadata + `}]}`)}},
		}}
		runtime := reconcileruntime.Runtime{RepositoryRoot: "../..", Profiles: []profile.Definition{}, Integrations: []profile.IntegrationDefinition{}, Incus: incus, Executor: incus, Yard: domain.Context{YardName: "selected"}}
		hooks, err := runtime.PrepareProjectHooks(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		hooks.CaptureOwnerProjects([]domain.ProjectRecord{{Schema: 1, ProjectID: "sample", Name: "Sample", YardPath: "/srv/workspaces/sample/src", Mode: domain.ProjectSync, SSHHost: "yard"}})
		runtime.HookPlan = hooks
		if err := runtime.PrepareProjectMetadata(context.Background()); err != nil {
			t.Fatal(err)
		}
		execution := &setup.Execution{Mode: setup.Reconcile, HookPlan: hooks}
		bootstrap := &setup.Bootstrap{}
		if execution.NeedsResourceInit() {
			bootstrap.Init = execution
		}
		assessment := bootstrap.Augment(domain.ActionAssessment{Changed: false})
		if assessment.Changed != pending {
			t.Fatalf("pending=%t resource changed=%t", pending, assessment.Changed)
		}
		if pending {
			found := false
			for _, step := range bootstrap.OperationSteps() {
				if strings.HasSuffix(step.ID, "init.project-metadata") {
					found = step.Decision == domain.StepApply
				}
			}
			if !found {
				t.Fatal("pending metadata repair omitted from combined resource plan")
			}
		}
	}
}

// The plan of a bring-up needs jq before its own init could install it. The
// refusal names every missing package and comes before any change.
func TestResourceBootstrapWithoutJQNamesInitBeforeAnyChange(t *testing.T) {
	bin := testkit.TempDir(t)
	fixture, applyLog := newBootstrapCommandFixture(t)
	run := func() (int, string) {
		var stderr bytes.Buffer
		program := fixture.New(Options{Arguments: []string{"demo", "run", "--yes"},
			Environment: append(slices.Clone(fixture.Environment), "PATH="+bin), InitPlatform: newInitPlatformFixture(), Stderr: &stderr})
		return program.Run(context.Background()), stderr.String()
	}
	code, output := run()
	if code != 1 || !strings.Contains(output, "not installed on this host: jq, git, curl; run yard -Y default init, then repeat the command") {
		t.Fatalf("exit=%d stderr=%s", code, output)
	}
	for _, path := range []string{applyLog, filepath.Join(fixture.Root, "state", "yards", "default", "config.env"), filepath.Join(fixture.Root, "data", "resource-endpoints")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the refused bring-up wrote %s: %v", path, err)
		}
	}
	testkit.WriteFile(t, filepath.Join(bin, "jq"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	if _, output := run(); strings.Contains(output, "not installed on this host") {
		t.Fatalf("packages that the planned init installs were refused: %s", output)
	}
}
