package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/configmaterial"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestConfigPathsShowsEffectiveLayersWithoutValues(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	configDir := loadConfigCommandContext(t, root, environment, "default").Context.Paths.ConfigDir
	hostRule := filepath.Join(configHome, "overrides", "host", "agents", "codex", "rules", "repo.rules")
	writeConfigCommandFile(t, hostRule, "private-canary-value\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "config.env"),
		"AGENT_codex_RULES='"+filepath.Join(configDir, "../private/agents/codex/rules/repo.rules")+"'\n", 0o600)
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "paths"},
		Environment: environment, WorkingDir: root, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("config paths failed: code=%d stderr=%s", code, stderr.String())
	}
	output := stdout.String()
	for _, expected := range []string{
		"shipped-defaults: " + configDir,
		"configuration-root: " + configHome,
		"source host-scalar-settings: " + filepath.Join(configHome, "config.env") + " (present)",
		"file-setting codex.rules: " + hostRule + " (scope=host, role=file settings, consumer=",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("config paths omitted %q:\n%s", expected, output)
		}
	}
	if strings.Contains(output, "private-canary-value") || strings.Contains(output, home+"/.subyard/operator-overlay") {
		t.Fatalf("config paths leaked a value or legacy source:\n%s", output)
	}
}

func TestConfigDesiredFingerprintIgnoresReleaseRootAlias(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	aliasOne := filepath.Join(testkit.TempDir(t), "release-one", "agents", "codex", "config.toml")
	aliasTwo := filepath.Join(testkit.TempDir(t), "release-two", "agents", "codex", "config.toml")
	writeConfigCommandFile(t, aliasOne, "model = \"stable\"\n")
	writeConfigCommandFile(t, aliasTwo, "model = \"stable\"\n")

	targetFor := func(source string) configTarget {
		targetLoaded := loaded
		targetLoaded.Environment = make(map[string]string, len(loaded.Environment))
		for name, value := range loaded.Environment {
			targetLoaded.Environment[name] = value
		}
		targetLoaded.Environment["CODING_TOOL_INTEGRATIONS"] = "codex"
		targetLoaded.Environment["AGENT_codex_CONFIG"] = source
		targetLoaded.Environment["AGENT_codex_CONFIG_DEST"] = ".codex/config.toml"
		targetLoaded.Environment["AGENT_codex_RULES"] = ""
		return configTarget{Name: "default", Loaded: targetLoaded}
	}
	program := fixture.New(Options{
		RepositoryRoot: root,
		Environment:    environment,
		Incus:          &testkit.Incus{Instances: map[string]ports.InstanceInfo{}},
	})

	first, err := program.assessConfigTarget(context.Background(), targetFor(aliasOne), true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := program.assessConfigTarget(context.Background(), targetFor(aliasTwo), true)
	if err != nil {
		t.Fatal(err)
	}
	if first.DesiredFingerprint != second.DesiredFingerprint {
		t.Fatalf("same asset bytes through release aliases produced fingerprints %q and %q",
			first.DesiredFingerprint, second.DesiredFingerprint)
	}

	// Another release compares these values with the ones it stored.
	if first.DesiredFingerprint != "f1e90dc1a02507c4382726ae5d7b24273493649f951b2f77f066e61dc0cc7c31" || first.MaterializedFingerprint != "222667f43f9523fc629245ed567d43490d97c8c68ac48af5bae6433827d01900" {
		t.Errorf("fingerprints %s and %s", first.DesiredFingerprint, first.MaterializedFingerprint)
	}

	writeConfigCommandFile(t, aliasTwo, "model = \"changed\"\n")
	changed, err := program.assessConfigTarget(context.Background(), targetFor(aliasTwo), true)
	if err != nil {
		t.Fatal(err)
	}
	if first.DesiredFingerprint == changed.DesiredFingerprint {
		t.Fatal("changed asset bytes did not change the desired fingerprint")
	}
}

func TestConfigShowExplainsScalarDerivedAndFileSettingsWithoutSecrets(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	hostRule := filepath.Join(
		configHome, "overrides", "host", "agents", "codex", "rules", "repo.rules",
	)
	writeConfigCommandFile(t, hostRule, "secret-file-contents\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "config.env"),
		"SSH_PORT=2200\n")
	yardFile := filepath.Join(configHome, "yards", "named", "config.env")
	writeConfigCommandFile(t, yardFile, "SSH_PORT=2300\n")
	environment = append(environment, "SSH_PORT=2400", "SECRET_TOKEN=s3cr3t-command-value")

	for _, test := range []struct {
		name      string
		arguments []string
		contains  []string
	}{
		{
			name: "summary", arguments: []string{"-Y", "named", "config", "show"},
			contains: []string{
				"SETTING", "SSH_PORT", "2400", "command", "environment", "next command",
				"AGENT_codex_RULES", hostRule, "config apply",
			},
		},
		{
			name:      "scalar precedence",
			arguments: []string{"-Y", "named", "config", "show", "SSH_PORT"},
			contains: []string{
				"setting: SSH_PORT", "effective: 2400", "shipped defaults",
				filepath.Join(configHome, "config.env") + ":1", yardFile + ":1",
				"environment", "overridden", "effective",
			},
		},
		{
			name:      "derived setting",
			arguments: []string{"-Y", "named", "config", "show", "YARD_INSTANCE_NAME"},
			contains: []string{
				"setting: YARD_INSTANCE_NAME", "effective: yard-named", "derived from yard name",
			},
		},
		{
			name:      "file setting",
			arguments: []string{"-Y", "named", "config", "show", "AGENT_codex_RULES"},
			contains: []string{
				"setting: AGENT_codex_RULES", hostRule, "file settings",
				"effective file source",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			program := mustNew(t, Options{
				RepositoryRoot: root, Program: "yard", Arguments: test.arguments,
				Environment: environment, WorkingDir: root, Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("config show failed: code=%d stderr=%s", code, stderr.String())
			}
			output := stdout.String()
			for _, expected := range test.contains {
				if !strings.Contains(output, expected) {
					t.Fatalf("config show omitted %q:\n%s", expected, output)
				}
			}
			for _, secret := range []string{
				"s3cr3t-host-value", "s3cr3t-command-value", "secret-file-contents",
			} {
				if strings.Contains(output+stderr.String(), secret) {
					t.Fatalf("config show leaked %q:\n%s%s", secret, output, stderr.String())
				}
			}
		})
	}

	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"-Y", "named", "config", "show", "SECRET_TOKEN"},
		Environment: environment, WorkingDir: root, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 2 ||
		!strings.Contains(stderr.String(), `unknown setting "SECRET_TOKEN"`) {
		t.Fatalf("unknown setting diagnostic: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	for _, secret := range []string{"s3cr3t-host-value", "s3cr3t-command-value"} {
		if strings.Contains(stdout.String()+stderr.String(), secret) {
			t.Fatalf("unknown setting diagnostic leaked %q", secret)
		}
	}
}

func TestConfigStatusAndApplyAllLocalExcludeRemoteYards(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	environment = append(environment,
		"SUBYARD_ENGINE_CONTEXT=1", "SUBYARD_CONFIG_LOADED=1", "ACCESS_KIND=local")
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "named", "config.env"),
		"SSH_PORT=3333\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "remote", "config.env"),
		"ACCESS_KIND=remote\nREMOTE_DEST=owner.example\nREMOTE_YARD=inner\nSSH_PORT=4444\n")
	defaultLoaded := loadConfigCommandContext(t, root, environment, "default")
	writeConfigCommandFile(t, filepath.Join(
		defaultLoaded.Context.Paths.ConfigDir, "..", "private", "yards", "private.env",
	), "SSH_PORT=5555\n")
	namedLoaded := loadConfigCommandContext(t, root, environment, "named")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		defaultLoaded.Context.IncusProject + "/" + defaultLoaded.Context.YardInstanceName: {
			Name: defaultLoaded.Context.YardInstanceName, Project: defaultLoaded.Context.IncusProject,
			Status: "Running",
		},
		namedLoaded.Context.IncusProject + "/" + namedLoaded.Context.YardInstanceName: {
			Name: namedLoaded.Context.YardInstanceName, Project: namedLoaded.Context.IncusProject,
			Status: "Running",
		},
	}}
	appendHashSteps(t, fake, defaultLoaded)
	appendHashSteps(t, fake, namedLoaded)
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "status", "--all-local"},
		Environment: environment, WorkingDir: root,
		InitPlatform: &appliedSelectionPlatformFixture{initPlatformFixture: newInitPlatformFixture()},
		Incus:        fake, Executor: fake, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("config status failed: code=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stdout.String(), "yard default materialized-config: converged") ||
		!strings.Contains(stdout.String(), "yard named materialized-config: converged") ||
		strings.Contains(stdout.String(), "yard private materialized-config:") ||
		strings.Contains(stdout.String(), "yard remote materialized-config:") {
		t.Fatalf("all-local selection is wrong:\n%s", stdout.String())
	}

	fake.ExecSteps = nil
	appendHashSteps(t, fake, defaultLoaded)
	appendHashSteps(t, fake, namedLoaded)
	appendHashSteps(t, fake, defaultLoaded)
	appendHashSteps(t, fake, namedLoaded)
	applier := &recordingConfigApplier{}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "apply", "--all-local", "--yes"},
		Environment: environment, WorkingDir: root,
		Incus: fake, Executor: fake, Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("config apply failed: code=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if len(applier.yards) != 0 {
		t.Fatalf("config apply refreshed converged yards %#v", applier.yards)
	}
}

func TestDispatcherConfigApplierSelectsDirectAndDriftAwareCommands(t *testing.T) {
	root := testkit.TempDir(t)
	capture := filepath.Join(root, "arguments")
	dispatcher := filepath.Join(root, "yard")
	writeConfigCommandFile(t, dispatcher, "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CAPTURE\"\nif [ \"${6:-}\" = --config-consent-fd ]; then cat <&3 > \"$CAPTURE.consent\"; fi\n", 0o700)
	consent := &ports.ConfigConsent{InstanceUUID: "uuid", Files: []ports.ConfigFileConsent{{Destination: "/home/dev/a", Token: "absent"}}}
	for _, test := range []struct {
		name       string
		applyDrift bool
		consent    *ports.ConfigConsent
		want       string
	}{
		{name: "direct", want: "-Y\nnamed\ninit\n--configs\n--yes\n"},
		// An init child receives the confirmed tokens on a descriptor named by
		// an option that a binary without compare-and-write rejects.
		{name: "consented", consent: consent, want: "-Y\nnamed\ninit\n--configs\n--yes\n--config-consent-fd\n3\n"},
		// A config apply child plans and confirms for itself.
		{name: "drift-aware", applyDrift: true, consent: consent, want: "-Y\nnamed\nconfig\napply\n--yes\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			applier := dispatcherConfigApplier{
				path: dispatcher, environment: map[string]string{"CAPTURE": capture},
				applyDrift: test.applyDrift,
			}
			_ = os.Remove(capture + ".consent")
			if err := applier.ApplyConfig(context.Background(), "named", test.consent); err != nil {
				t.Fatal(err)
			}
			arguments, err := os.ReadFile(capture)
			if err != nil || string(arguments) != test.want {
				t.Fatalf("dispatcher arguments = %q, want %q, err=%v", arguments, test.want, err)
			}
			if passed, err := os.ReadFile(capture + ".consent"); test.name == "consented" && (err != nil || string(passed) != `{"instance_uuid":"uuid","files":[{"destination":"/home/dev/a","token":"absent"}]}`) {
				t.Fatalf("consent descriptor = %q, %v", passed, err)
			}
		})
	}
}

// refusalReportDispatcher is an init --configs child that writes the report
// file $REPORT names, if any, on the descriptor its parent named, and exits
// with $EXIT.
const refusalReportDispatcher = `#!/bin/sh
[ -z "$SUBYARD_CONFIG_REFUSALS_FD" ] || [ ! -f "$REPORT" ] || eval "cat \"\$REPORT\" >&$SUBYARD_CONFIG_REFUSALS_FD"
exit "${EXIT:-1}"
`

// testFileRefusals are the refusals of each relayed state of yard named.
func testFileRefusals() map[string]error {
	return map[string]error{
		"unreadable":      configmaterial.FileRefusal{Yard: "named", File: configmaterial.File{Destination: "/home/dev/.claude/settings.json", Token: configmaterial.TokenUnreadable}},
		"changed":         configmaterial.FileRefusal{Yard: "named", File: configmaterial.File{Destination: "/home/dev/.claude/settings.json", Problem: configmaterial.ProblemChanged}},
		"unowned-invalid": configmaterial.FileRefusal{Yard: "named", File: configmaterial.File{Destination: "/home/dev/.claude/settings.json", Problem: configmaterial.ProblemUnownedInvalid}},
		"unassessed": domain.CollectRefusals(
			configmaterial.FileRefusal{Yard: "named", File: configmaterial.File{Destination: "/home/dev/.codex/config.toml", Problem: configmaterial.ProblemUnassessed}},
			configmaterial.FileRefusal{Yard: "named", File: configmaterial.File{Destination: "/home/dev/.claude/settings.json", Problem: configmaterial.ProblemUnassessed}}),
	}
}

// A failed init --configs child's typed file refusals replace its exit
// status; no report, a malformed or an oversized one relays nothing.
func TestDispatcherConfigApplierRelaysOnlyTypedFileRefusals(t *testing.T) {
	root := testkit.TempDir(t)
	dispatcher := filepath.Join(root, "yard")
	writeConfigCommandFile(t, dispatcher, refusalReportDispatcher, 0o700)
	refusal := testFileRefusals()["unassessed"]
	reports := map[string][]byte{
		"report":    configmaterial.EncodeRefusals(refusal),
		"garbage":   []byte("not a report"),
		"oversized": append(configmaterial.EncodeRefusals(refusal), bytes.Repeat([]byte(" "), configmaterial.MaxRefusalReport)...),
	}
	for _, test := range []struct {
		name, exit, want string
		drift, noTemp    bool
	}{
		{name: "report", want: refusal.Error()},
		{name: "none", want: "exit status 1"},
		{name: "garbage", want: "exit status 1"},
		{name: "oversized", want: "exit status 1"},
		{name: "report", exit: "0"},
		// A config apply child plans for itself and is named no descriptor.
		{name: "report", drift: true, want: "exit status 1"},
		// Without a report file the child still refreshes, and relays nothing.
		{name: "report", noTemp: true, exit: "0"},
		{name: "report", noTemp: true, want: "exit status 1"},
	} {
		t.Run(fmt.Sprint(test.name, test.exit, test.drift, test.noTemp), func(t *testing.T) {
			environment := map[string]string{"EXIT": test.exit}
			if payload, ok := reports[test.name]; ok {
				environment["REPORT"] = filepath.Join(testkit.TempDir(t), "report")
				testkit.WriteFile(t, environment["REPORT"], payload, 0o600)
			}
			if test.noTemp {
				t.Setenv("TMPDIR", filepath.Join(root, "missing"))
			}
			err := dispatcherConfigApplier{path: dispatcher, environment: environment, applyDrift: test.drift}.ApplyConfig(context.Background(), "named", nil)
			if test.want == "" && err != nil || test.want != "" && (err == nil || err.Error() != test.want) {
				t.Fatalf("error %v, want %q", err, test.want)
			}
			if relayed := errors.As(err, new(configmaterial.FileRefusal)); relayed != (test.want == refusal.Error()) {
				t.Fatalf("relayed %v: %v", relayed, err)
			}
		})
	}
}

// For each relayed state, config apply through an init --configs child and
// through the in-process refresh print the same final line, which names the
// writer's step; a child that relays nothing is run again.
func TestConfigApplyRelayedRefusalMatchesInProcessRefusal(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "named", "config.env"), "SSH_PORT=3333\n")
	loaded := loadConfigCommandContext(t, root, environment, "named")
	dispatcher := filepath.Join(testkit.TempDir(t), "yard")
	writeConfigCommandFile(t, dispatcher, refusalReportDispatcher, 0o700)
	run := func(applier ports.ConfigApplier, report []byte) (string, string) {
		t.Helper()
		fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running", Config: map[string]string{"volatile.uuid": "named"}}}}
		childEnvironment := slices.Clone(environment)
		if report != nil {
			path := filepath.Join(testkit.TempDir(t), "report")
			testkit.WriteFile(t, path, report, 0o600)
			childEnvironment = append(childEnvironment, "REPORT="+path)
		}
		var stdout, stderr bytes.Buffer
		program := fixture.New(Options{
			RepositoryRoot: root, Program: "yard", Arguments: []string{"-Y", "named", "config", "apply", "--yes"},
			Environment: childEnvironment, WorkingDir: root, DispatcherPath: dispatcher, Prompt: &testkit.Prompt{},
			Incus: fake, Executor: symlinkedSettingsExecutor{}, Config: applier, Stdout: &stdout, Stderr: &stderr,
		})
		if code := program.Run(context.Background()); code == 0 {
			t.Fatalf("config apply succeeded:\n%s%s", stdout.String(), stderr.String())
		}
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return lines[len(lines)-1], lastNext(lines[len(lines)-1])
	}
	for state, step := range map[string]string{
		"unreadable":      "replace it with a regular file or remove it, then run yard -Y named config apply",
		"changed":         "run yard -Y named config apply",
		"unowned-invalid": "correct or remove it in the yard, then run yard -Y named config apply",
		"unassessed":      "run yard -Y named config apply",
	} {
		t.Run(state, func(t *testing.T) {
			refusal := testFileRefusals()[state]
			inProcess, next := run(failingConfigApplier{err: refusal}, nil)
			relayed, _ := run(nil, configmaterial.EncodeRefusals(refusal))
			if relayed != inProcess || next != step || !strings.Contains(inProcess, "/home/dev/") {
				t.Fatalf("relayed %q\nin process %q\nwant step %q", relayed, inProcess, step)
			}
		})
	}
	for name, report := range map[string][]byte{"no report": nil, "garbage": []byte("{")} {
		if _, next := run(nil, report); next != "run yard -Y named init --configs" {
			t.Fatalf("%s: next %q", name, next)
		}
	}
	// A file refusal beside another failure names no file's step on either
	// path: the child reports nothing, and the refresh runs again.
	mixed := domain.CollectRefusals(testFileRefusals()["unowned-invalid"], errors.New("apply agent: failed"))
	_, inProcess := run(failingConfigApplier{err: mixed}, nil)
	if _, relayed := run(nil, configmaterial.EncodeRefusals(mixed)); inProcess != "run yard -Y named init --configs" || relayed != inProcess {
		t.Fatalf("mixed failure: in process %q, relayed %q", inProcess, relayed)
	}
}

func TestConfigStatusDetectsGuestDriftWithoutPrintingContents(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "status"},
		Environment: environment, WorkingDir: root,
		Incus: fake, Executor: fake, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "agent config drift") {
		t.Fatalf("drift was not detected: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "permissions") {
		t.Fatal("status printed agent config contents")
	}
}

// symlinkedSettingsExecutor observes every config file drifted, and in
// instance the settings.json files unreadable, as a symlinked one is.
type symlinkedSettingsExecutor struct{ instance string }

func (executor symlinkedSettingsExecutor) Exec(_ context.Context, _, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if payload, ok := testkit.GuestTokenObservation(request.Command, nil); ok || len(request.Command) < 7 || request.Command[4] != configmaterial.ModeObserve {
		return ports.InstanceExecResult{Stdout: payload}, nil
	}
	raw := configmaterial.TokenAbsent
	if instance == executor.instance && strings.HasSuffix(request.Command[6], "/settings.json") {
		raw = configmaterial.TokenUnreadable
	}
	return ports.InstanceExecResult{Stdout: []byte(fmt.Sprintf(`{"converged":false,"fingerprint":%q,"raw":%q}`, strings.Repeat("0", 64), raw))}, nil
}

// A symlinked settings.json refuses its yard alone, before consent, with the
// file and the operator's step; the other yard is refreshed, and the plan
// does not read as one without drift.
func TestConfigApplyRefusesOnlyTheYardWithAnUnreadableFile(t *testing.T) {
	cliFixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := cliFixture.Root, cliFixture.ConfigHome, cliFixture.Environment
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "named", "config.env"), "SSH_PORT=3333\n")
	defaultLoaded := loadConfigCommandContext(t, root, environment, "default")
	namedLoaded := loadConfigCommandContext(t, root, environment, "named")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	for _, loaded := range []config.Loaded{defaultLoaded, namedLoaded} {
		fake.Instances[loaded.Context.IncusProject+"/"+loaded.Context.YardInstanceName] = ports.InstanceInfo{
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running", Config: map[string]string{"volatile.uuid": loaded.Context.YardName}}
	}
	assets, err := effectiveConfigAssets(namedLoaded)
	settings := slices.IndexFunc(assets, func(asset configAsset) bool { return strings.HasSuffix(asset.Destination, "/settings.json") })
	if err != nil || settings < 0 {
		t.Fatalf("fixture needs a settings.json: %v", err)
	}
	executor := symlinkedSettingsExecutor{instance: namedLoaded.Context.YardInstanceName}
	step := assets[settings].Destination + " is not a readable regular file; it was kept; next: replace it with a regular file or remove it, then run yard -Y named config apply"
	for _, arguments := range [][]string{{"-Y", "named", "config", "status"}, {"config", "apply", "--all-local", "--yes"}} {
		applier := &recordingConfigApplier{}
		var stdout, stderr bytes.Buffer
		program := cliFixture.New(Options{
			RepositoryRoot: root, Program: "yard", Arguments: arguments,
			Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
			Incus: fake, Executor: executor, Config: applier, Stdout: &stdout, Stderr: &stderr,
		})
		code := program.Run(context.Background())
		output := stdout.String() + stderr.String()
		if !strings.Contains(output, step) || strings.Contains(output, "no running local yards have materialized configuration drift") {
			t.Fatalf("%v: code=%d\n%s", arguments, code, output)
		}
		if arguments[2] == "apply" && (code == 0 || !slices.Equal(applier.yards, []string{"default"})) {
			t.Fatalf("apply: code=%d refreshed %v\n%s", code, applier.yards, output)
		}
	}
}

// lostGuestExecutor observes every config file drifted until lost, and then
// loses the transport of instance.
type lostGuestExecutor struct {
	instance string
	lost     *bool
}

func (executor lostGuestExecutor) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if *executor.lost && instance == executor.instance {
		return ports.InstanceExecResult{}, errors.New("guest transport lost")
	}
	return symlinkedSettingsExecutor{}.Exec(ctx, project, instance, request)
}

// A yard that can no longer be assessed after confirmation is refused alone:
// the other yard of the plan is still refreshed.
func TestConfigApplyRefusesOnlyTheYardThatFailsReassessment(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "named", "config.env"), "SSH_PORT=3333\n")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	var named config.Loaded
	for _, yard := range []string{"default", "named"} {
		loaded := loadConfigCommandContext(t, root, environment, yard)
		fake.Instances[loaded.Context.IncusProject+"/"+loaded.Context.YardInstanceName] = ports.InstanceInfo{
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running", Config: map[string]string{"volatile.uuid": yard}}
		named = loaded
	}
	lost := false
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply", "--all-local"},
		Environment: environment, WorkingDir: root, Prompt: &callbackPrompt{callback: func() { lost = true }},
		Incus: fake, Executor: lostGuestExecutor{instance: named.Context.YardInstanceName, lost: &lost}, Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	code := program.Run(context.Background())
	output := stdout.String() + stderr.String()
	if code == 0 || !slices.Equal(applier.yards, []string{"default"}) || !strings.Contains(output, "yard named materialized config") || !strings.Contains(output, "guest transport lost") {
		t.Fatalf("code=%d refreshed %v\n%s", code, applier.yards, output)
	}
}

func TestConfigStatusRendersProfileRuntimeDiagnostics(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {Status: "Running"}}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	diagnostics := ports.RuntimeDiagnostics{{Parameter: "sample.input.invalid", Installed: "changed", Desired: "current"}}
	platform := &sampleRepairPlatformFixture{initPlatformFixture: newInitPlatformFixture(), observation: &ports.RuntimeObservation{State: ports.RuntimeStateStale, Actual: strings.Repeat("a", 64), Desired: strings.Repeat("b", 64), Diagnostics: &diagnostics}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "status"}, Environment: environment,
		WorkingDir: root, Incus: fake, Executor: fake, InitPlatform: platform, Stdout: &stdout, Stderr: &stderr})
	if code := program.Run(context.Background()); code != 1 || !strings.Contains(stdout.String(), "sample.input.invalid") || strings.Contains(stdout.String()+stderr.String(), "yard is stopped") {
		t.Fatalf("profile diagnostic hidden: exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestConfigApplyRepairsWritableSettingsAndRejectsWritableSecrets(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	writable := filepath.Join(configHome, "overrides", "host", "writable.conf")
	writeConfigCommandFile(t, writable, "value\n")
	if err := os.Chmod(writable, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(writable), 0o775); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(configHome, "secrets", "token")
	writeConfigCommandFile(t, secret, "value\n")
	if err := os.Chmod(secret, 0o620); err != nil {
		t.Fatal(err)
	}
	applier := &recordingConfigApplier{}
	var stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "apply", "--yes"},
		Environment: environment, WorkingDir: root,
		Config: applier, Stdout: &bytes.Buffer{}, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "group/world writable: "+secret) || strings.Contains(stderr.String(), "writable.conf") {
		t.Fatalf("writable secret was not the only refusal: code=%d stderr=%s", code, stderr.String())
	}
	if len(applier.yards) != 0 {
		t.Fatalf("writable secret was applied to %#v", applier.yards)
	}
	for path, want := range map[string]os.FileMode{writable: 0o644, filepath.Dir(writable): 0o755, secret: 0o620} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s mode = %v, want %v (%v)", path, info.Mode(), want, err)
		}
	}
}

func TestManagedConfigTreeReportsEveryUnsafePath(t *testing.T) {
	root := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(root, "config.env"), []byte("fixture\n"), 0o666)
	for _, directory := range []string{"generated", "secrets"} {
		if err := os.Mkdir(filepath.Join(root, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, filepath.Join(root, "generated", "unsafe"), []byte("fixture\n"), 0o666)
	testkit.WriteFile(t, filepath.Join(root, "secrets", "one"), []byte("fixture\n"), 0o666)
	testkit.WriteFile(t, filepath.Join(root, "secrets", "two"), []byte("fixture\n"), 0o620)
	if findings := inspectManagedConfigTree(root); len(findings) != 4 {
		t.Fatalf("findings=%v", findings)
	}
	err := validateManagedConfigTree(root)
	if findings := inspectManagedConfigTree(root); len(findings) != 2 || err == nil ||
		!strings.Contains(err.Error(), "secrets/one") || !strings.Contains(err.Error(), "secrets/two") {
		t.Fatalf("findings=%v err=%v", findings, err)
	}
}

func TestConfigValidationAllowsReadableManagedFilesAndRejectsUnsafePermissions(t *testing.T) {
	for _, test := range []struct {
		name     string
		relative string
		mode     os.FileMode
		wantErr  string
	}{
		{name: "host config group readable", relative: "config.env", mode: 0o640},
		{name: "host config world readable", relative: "config.env", mode: 0o644},
		{name: "secret group readable", relative: "secrets/token", mode: 0o640},
		{name: "secret world readable", relative: "secrets/token", mode: 0o644},
		{name: "generated group readable", relative: "generated/codex/config", mode: 0o640},
		{name: "generated world readable", relative: "generated/codex/config", mode: 0o644},
		{name: "group writable", relative: "secrets/token", mode: 0o620, wantErr: "group/world writable"},
		{name: "world writable secret", relative: "secrets/token", mode: 0o602, wantErr: "group/world writable"},
		{name: "world writable generated", relative: "generated/codex/config", mode: 0o602},
		{name: "group and world writable", relative: "config.env", mode: 0o666},
	} {
		t.Run(test.name, func(t *testing.T) {
			configHome := filepath.Join(testkit.TempDir(t), "config")
			path := filepath.Join(configHome, filepath.FromSlash(test.relative))
			writeConfigCommandFile(t, path, "value\n", test.mode)
			if err := os.Chmod(path, test.mode); err != nil {
				t.Fatal(err)
			}

			err := validateManagedConfigTree(configHome)
			if test.wantErr == "" && err != nil {
				t.Fatalf("mode %04o was rejected: %v", test.mode, err)
			}
			if test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("mode %04o error = %v, want %q", test.mode, err, test.wantErr)
			}
			if info, err := os.Stat(path); test.wantErr == "" && (err != nil || info.Mode().Perm() != test.mode&^0o022) {
				t.Fatalf("mode %04o was not repaired: %v %v", test.mode, info.Mode(), err)
			}
		})
	}
}

func TestConfigValidationKeepsOwnershipSymlinkAndTypeChecks(t *testing.T) {
	t.Run("foreign owner", func(t *testing.T) {
		path := filepath.Join(testkit.TempDir(t), "config.env")
		writeConfigCommandFile(t, path, "value\n", 0o600)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateConfigOwnerMode(path, info, false, uint32(os.Getuid()+1)); err == nil ||
			!strings.Contains(err.Error(), "not operator-owned") {
			t.Fatalf("foreign owner error = %v", err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		configHome := filepath.Join(testkit.TempDir(t), "config")
		target := filepath.Join(testkit.TempDir(t), "target")
		writeConfigCommandFile(t, target, "value\n", 0o600)
		if err := os.MkdirAll(configHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(configHome, "config.env")); err != nil {
			t.Fatal(err)
		}
		if err := validateManagedConfigTree(configHome); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink error = %v", err)
		}
	})

	t.Run("non regular file", func(t *testing.T) {
		configHome := filepath.Join(testkit.TempDir(t), "config")
		path := filepath.Join(configHome, "config.env")
		if err := os.MkdirAll(configHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := validateManagedConfigTree(configHome); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("non-regular error = %v", err)
		}
	})
}

func TestConfigValidationExcludesRuntimeStateTrees(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	configHome := fixture.ConfigHome
	for _, path := range []string{
		filepath.Join(configHome, "keys", "ledger.lock"),
		filepath.Join(configHome, "projects", "default.json"),
		filepath.Join(configHome, "tools", "bin", "sops"),
	} {
		writeConfigCommandFile(t, path, "runtime state\n")
		if err := os.Chmod(path, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if err := validateManagedConfigTree(configHome); err != nil {
		t.Fatalf("runtime state was treated as managed settings: %v", err)
	}
}

func TestConfigAuthoringNoOpsDoNotPromptOrRewriteTargets(t *testing.T) {
	for _, test := range []struct {
		name      string
		initial   string
		arguments []string
	}{
		{
			name: "equal set", initial: "SSH_PORT='2299'\n",
			arguments: []string{"config", "set", "SSH_PORT", "2299", "--scope", "host"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			target := filepath.Join(configHome, "config.env")
			writeConfigCommandFile(t, target, test.initial)
			before, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			prompt := &testkit.Prompt{}
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{
				RepositoryRoot: root, Program: "yard", Arguments: test.arguments,
				Environment: environment, WorkingDir: root, Prompt: prompt,
				Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("command failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			after, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("target changed: before=%q after=%q err=%v", before, after, err)
			}
			if len(prompt.Requests) != 0 {
				t.Fatalf("no-op prompted: %#v", prompt.Requests)
			}
		})
	}
}

func TestConfigUnsetAbsentTargetDoesNotPrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "overrides", "shared", "config.env")
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	prompt := &testkit.Prompt{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "unset", "E2E_VM_CPU", "--scope", "shared"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("absent unset failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent scalar target was created: %v", err)
	}
	if len(prompt.Requests) != 0 {
		t.Fatalf("absent unset prompted: %#v", prompt.Requests)
	}
}

func TestConfigImportUnchangedDoesNotPromptOrRewriteTarget(t *testing.T) {
	cliFixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := cliFixture.Root, cliFixture.ConfigHome, cliFixture.Environment
	content := "model = \"fixture\"\n"
	source := filepath.Join(testkit.TempDir(t), "config.toml")
	writeConfigCommandFile(t, source, content)
	target := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	writeConfigCommandFile(t, target, content)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	prompt := &testkit.Prompt{}
	var stdout, stderr bytes.Buffer
	program := cliFixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "import", "AGENT_codex_CONFIG", source, "--scope", "host",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("import failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	after, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("target changed: before=%q after=%q err=%v", before, after, err)
	}
	if len(prompt.Requests) != 0 {
		t.Fatalf("unchanged import prompted: %#v", prompt.Requests)
	}
}

func TestConfigImportEmptyContentCreatesMissingTarget(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	source := filepath.Join(testkit.TempDir(t), "config.toml")
	writeConfigCommandFile(t, source, "")
	target := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "import", "AGENT_codex_CONFIG", source, "--scope", "host",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("empty import failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if got, err := os.ReadFile(target); err != nil || len(got) != 0 {
		t.Fatalf("empty target = %q err=%v", got, err)
	}
	if len(prompt.Requests) != 1 {
		t.Fatalf("empty import prompts = %#v", prompt.Requests)
	}
}

func TestConfigEditUnchangedDoesNotPromptAfterEditingDraft(t *testing.T) {
	cliFixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := cliFixture.Root, cliFixture.ConfigHome, cliFixture.Environment
	content := "model = \"fixture\"\n"
	target := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	writeConfigCommandFile(t, target, content)
	marker := filepath.Join(testkit.TempDir(t), "editor-ran")
	editor := writeConfigAuthoringEditor(t, ": >\"$EDITOR_MARKER\"\n")
	environment = append(environment, "EDITOR="+editor, "EDITOR_MARKER="+marker)
	prompt := &testkit.Prompt{}
	var stdout, stderr bytes.Buffer
	program := cliFixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "edit", "AGENT_codex_CONFIG", "--scope", "host"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("edit failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("editor did not run before planning: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != content {
		t.Fatalf("target changed: %q err=%v", got, err)
	}
	if len(prompt.Requests) != 0 {
		t.Fatalf("unchanged edit prompted: %#v", prompt.Requests)
	}
}

func TestConfigEditChangedDeclineLeavesPersistentTargetUntouched(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	writeConfigCommandFile(t, target, "model = \"before\"\n")
	marker := filepath.Join(testkit.TempDir(t), "editor-ran")
	editor := writeConfigAuthoringEditor(t, "printf '%s\\n' 'model = \\\"after\\\"' >\"$1\"\n: >\"$EDITOR_MARKER\"\n")
	environment = append(environment, "EDITOR="+editor, "EDITOR_MARKER="+marker)
	prompt := &testkit.Prompt{Answers: []bool{false}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "edit", "AGENT_codex_CONFIG", "--scope", "host"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("declined edit: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("editor did not run before confirmation: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "model = \"before\"\n" {
		t.Fatalf("declined edit changed target: %q err=%v", got, err)
	}
	if len(prompt.Requests) != 1 || prompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("edit prompt = %#v", prompt.Requests)
	}
}

func TestConfigEditInvalidDraftFailsBeforePrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	writeConfigCommandFile(t, target, "model = \"before\"\n")
	editor := writeConfigAuthoringEditor(t, "printf '%s\\n' 'password=secret' >\"$1\"\n")
	environment = append(environment, "EDITOR="+editor)
	prompt := &testkit.Prompt{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "edit", "AGENT_codex_CONFIG", "--scope", "host"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), "secret material") {
		t.Fatalf("invalid edit: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "model = \"before\"\n" {
		t.Fatalf("invalid draft changed target: %q err=%v", got, err)
	}
	if len(prompt.Requests) != 0 {
		t.Fatalf("invalid draft prompted: %#v", prompt.Requests)
	}
}

func TestConfigSetChangedUsesOneDefaultYesPrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, "SSH_PORT='2299'\n")
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "set", "SSH_PORT", "2300", "--scope", "host"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("changed set: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "SSH_PORT='2300'\n" {
		t.Fatalf("target = %q err=%v", got, err)
	}
	if len(prompt.Requests) != 1 || prompt.Requests[0].Summary != "Set persistent configuration" ||
		prompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("set prompt = %#v", prompt.Requests)
	}
}

func TestConfigUnsetExistingEmptyTargetKeepsIt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, "")
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "unset", "SSH_PORT", "--scope", "host"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("empty unset failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if content, err := os.ReadFile(target); err != nil || len(content) != 0 {
		t.Fatalf("empty scalar target = %q, %v", content, err)
	}
	if len(prompt.Requests) != 0 {
		t.Fatalf("empty unset prompts = %#v", prompt.Requests)
	}
}

func TestConfigSetRejectsConcurrentTargetChangeAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, "SSH_PORT='2299'\n")
	prompt := &callbackPrompt{callback: func() {
		writeConfigCommandFile(t, target, "SSH_PORT='2400'\n# concurrent\n")
	}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "set", "SSH_PORT", "2300", "--scope", "host"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) {
		t.Fatalf("stale set: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if got, err := os.ReadFile(target); err != nil ||
		string(got) != "SSH_PORT='2400'\n# concurrent\n" {
		t.Fatalf("concurrent target = %q err=%v", got, err)
	}
}

func TestConfigSetRejectsMissingTargetCreatedAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "overrides", "shared", "config.env")
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	prompt := &callbackPrompt{callback: func() {
		writeConfigCommandFile(t, target, "E2E_VM_CPU=6\n")
	}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "set", "E2E_VM_CPU", "3", "--scope", "shared"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) {
		t.Fatalf("stale create: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "E2E_VM_CPU=6\n" {
		t.Fatalf("concurrent target = %q err=%v", got, err)
	}
}

func TestConfigImportRejectsTargetRemovedAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	writeConfigCommandFile(t, target, "model = \"before\"\n")
	source := filepath.Join(testkit.TempDir(t), "config.toml")
	writeConfigCommandFile(t, source, "model = \"after\"\n")
	prompt := &callbackPrompt{callback: func() {
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
	}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "import", "AGENT_codex_CONFIG", source, "--scope", "host",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) {
		t.Fatalf("stale import: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed target was recreated: %v", err)
	}
}

func TestConfigAuthoringNoOpWithAssumeYesStillSkipsWriterSafetyChecks(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, "SSH_PORT='2299'\n")
	linked := filepath.Join(testkit.TempDir(t), "linked-config.env")
	if err := os.Link(target, linked); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "set", "SSH_PORT", "2299", "--scope", "host", "--yes"},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("assume-yes no-op: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestConfigApplyConvergedSkipsPromptAndApplier(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendHashSteps(t, fake, loaded)
	appendHashSteps(t, fake, loaded)
	prompt := &testkit.Prompt{}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply"},
		Environment: environment, WorkingDir: root, Prompt: prompt, Incus: fake, Executor: fake,
		Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("converged apply: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if len(prompt.Requests) != 0 || len(applier.yards) != 0 {
		t.Fatalf("converged apply prompted=%#v applied=%#v", prompt.Requests, applier.yards)
	}
}

func TestConfigApplyAssessesDriftBeforeOneDefaultYesPrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "named", "config.env"), "SSH_PORT=2299\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "stopped", "config.env"), "SSH_PORT=2300\n")
	defaultLoaded := loadConfigCommandContext(t, root, environment, "default")
	namedLoaded := loadConfigCommandContext(t, root, environment, "named")
	stoppedLoaded := loadConfigCommandContext(t, root, environment, "stopped")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		defaultLoaded.Context.IncusProject + "/" + defaultLoaded.Context.YardInstanceName: {
			Name: defaultLoaded.Context.YardInstanceName, Project: defaultLoaded.Context.IncusProject, Status: "Running",
		},
		namedLoaded.Context.IncusProject + "/" + namedLoaded.Context.YardInstanceName: {
			Name: namedLoaded.Context.YardInstanceName, Project: namedLoaded.Context.IncusProject, Status: "Running",
		},
		stoppedLoaded.Context.IncusProject + "/" + stoppedLoaded.Context.YardInstanceName: {
			Name: stoppedLoaded.Context.YardInstanceName, Project: stoppedLoaded.Context.IncusProject, Status: "Stopped",
		},
	}}
	appendMismatchedHashSteps(t, fake, defaultLoaded, "0")
	appendHashSteps(t, fake, namedLoaded)
	appendMismatchedHashSteps(t, fake, defaultLoaded, "0")
	appendHashSteps(t, fake, namedLoaded)
	appendHashSteps(t, fake, defaultLoaded)
	prompt := &testkit.Prompt{Answers: []bool{true}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply", "--all-local"},
		Environment: environment, WorkingDir: root, Prompt: prompt, Incus: fake, Executor: fake,
		Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("mixed apply: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if strings.Join(applier.yards, ",") != "default" || len(prompt.Requests) != 1 ||
		prompt.Requests[0].Summary != "Apply Subyard file settings" || prompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("mixed apply requests=%#v yards=%#v", prompt.Requests, applier.yards)
	}
}

func TestConfigApplyDeclineLeavesApplierUntouched(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	prompt := &testkit.Prompt{Answers: []bool{false}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply"},
		Environment: environment, WorkingDir: root, Prompt: prompt, Incus: fake, Executor: fake,
		Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("declined apply: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if len(applier.yards) != 0 || len(prompt.Requests) != 1 || prompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("declined apply requests=%#v yards=%#v", prompt.Requests, applier.yards)
	}
}

// Drift that changes after confirmation is not a stale plan: the guest compares
// each file with the confirmed tokens when it writes.
func TestConfigApplyLeavesChangedDriftToTheGuestCompare(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	appendMismatchedHashSteps(t, fake, loaded, "1")
	appendHashSteps(t, fake, loaded)
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply"},
		Environment: environment, WorkingDir: root, Prompt: &callbackPrompt{},
		Incus: fake, Executor: fake, Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("changed drift: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !slices.Equal(applier.yards, []string{"default"}) || applier.consents[0] == nil || len(applier.consents[0].Files) == 0 ||
		!slices.ContainsFunc(applier.consents[0].Files, func(file ports.ConfigFileConsent) bool { return file.Token == "sha256:"+strings.Repeat("0", 64) }) {
		t.Fatalf("apply did not carry the confirmed tokens: %#v %#v", applier.yards, applier.consents)
	}
}

func TestConfigApplyRejectsDesiredChangeAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	source := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	writeConfigCommandFile(t, source, "model = \"before\"\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "config.env"),
		"AGENTS=codex\n"+
			"AGENT_codex_CONFIG='"+source+"'\n"+
			"AGENT_codex_CONFIG_DEST='.codex/config.toml'\n")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	appendMismatchedHashSteps(t, fake, loaded, "0")
	prompt := &callbackPrompt{callback: func() {
		writeConfigCommandFile(t, source, "model = \"after\"\n")
	}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Incus: fake, Executor: fake, Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) {
		t.Fatalf("stale desired state: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if len(applier.yards) != 0 {
		t.Fatalf("stale apply reached applier: %#v", applier.yards)
	}
}

func TestConfigApplySkipsDriftThatConvergedAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	appendHashSteps(t, fake, loaded)
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply"},
		Environment: environment, WorkingDir: root, Prompt: &callbackPrompt{},
		Incus: fake, Executor: fake, Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("converged-after-consent: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if len(applier.yards) != 0 {
		t.Fatalf("converged target reached applier: %#v", applier.yards)
	}
}

func TestConfigApplySkipsDriftWhenTargetStopsOrDisappearsAfterConfirmation(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(map[string]ports.InstanceInfo, string)
		state  string
	}{
		{
			name: "stopped",
			mutate: func(instances map[string]ports.InstanceInfo, key string) {
				instance := instances[key]
				instance.Status = "Stopped"
				instances[key] = instance
			},
			state: "stopped",
		},
		{
			name: "absent",
			mutate: func(instances map[string]ports.InstanceInfo, key string) {
				delete(instances, key)
			},
			state: "absent",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, environment := fixture.Root, fixture.Environment
			loaded := loadConfigCommandContext(t, root, environment, "default")
			key := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				key: {
					Name:    loaded.Context.YardInstanceName,
					Project: loaded.Context.IncusProject,
					Status:  "Running",
				},
			}}
			appendMismatchedHashSteps(t, fake, loaded, "0")
			prompt := &callbackPrompt{callback: func() {
				test.mutate(fake.Instances, key)
			}}
			applier := &recordingConfigApplier{}
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{
				RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply"},
				Environment: environment, WorkingDir: root, Prompt: prompt,
				Incus: fake, Executor: fake, Config: applier,
				Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("%s after consent: code=%d stdout=%s stderr=%s",
					test.name, code, stdout.String(), stderr.String())
			}
			if len(applier.yards) != 0 || len(prompt.requests) != 1 ||
				!strings.Contains(stdout.String(), "materialized-config: "+test.state+" after confirmation; skipped") {
				t.Fatalf("%s after consent: prompts=%#v yards=%#v stdout=%s stderr=%s",
					test.name, prompt.requests, applier.yards, stdout.String(), stderr.String())
			}
		})
	}
}

func TestConfigApplyRejectsDesiredChangeForStoppedTargetInConfirmedSet(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	stoppedSource := filepath.Join(configHome, "overrides", "stopped-codex.toml")
	writeConfigCommandFile(t, stoppedSource, "model = \"before\"\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "stopped", "config.env"),
		"SSH_PORT=2300\n"+
			"CODING_TOOL_INTEGRATIONS=codex\n"+
			"AGENT_codex_CONFIG='"+stoppedSource+"'\n"+
			"AGENT_codex_CONFIG_DEST='.codex/config.toml'\n")
	defaultLoaded := loadConfigCommandContext(t, root, environment, "default")
	stoppedLoaded := loadConfigCommandContext(t, root, environment, "stopped")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		defaultLoaded.Context.IncusProject + "/" + defaultLoaded.Context.YardInstanceName: {
			Name:    defaultLoaded.Context.YardInstanceName,
			Project: defaultLoaded.Context.IncusProject,
			Status:  "Running",
		},
		stoppedLoaded.Context.IncusProject + "/" + stoppedLoaded.Context.YardInstanceName: {
			Name:    stoppedLoaded.Context.YardInstanceName,
			Project: stoppedLoaded.Context.IncusProject,
			Status:  "Stopped",
		},
	}}
	appendMismatchedHashSteps(t, fake, defaultLoaded, "0")
	appendMismatchedHashSteps(t, fake, defaultLoaded, "0")
	appendHashSteps(t, fake, defaultLoaded)
	prompt := &callbackPrompt{callback: func() {
		writeConfigCommandFile(t, stoppedSource, "model = \"after\"\n")
	}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "apply", "--all-local"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Incus: fake, Executor: fake, Config: applier,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) ||
		!strings.Contains(stderr.String(), "yard stopped") {
		t.Fatalf("stopped desired change: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(applier.yards) != 0 {
		t.Fatalf("stale stopped target reached applier: %#v", applier.yards)
	}
}

func TestConfigApplyRejectsDesiredChangeThatConvergedAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	source := filepath.Join(configHome, "overrides", "host", "agents", "codex", "config.toml")
	after := "model = \"after\"\n"
	writeConfigCommandFile(t, source, "model = \"before\"\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "config.env"),
		"AGENTS=codex\n"+
			"AGENT_codex_CONFIG='"+source+"'\n"+
			"AGENT_codex_CONFIG_DEST='.codex/config.toml'\n")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	appendObservationSteps(t, fake, loaded, func(asset configAsset) string {
		hash, err := hashRegularFile(asset.Source)
		if asset.Source == source {
			hash, err = configmaterial.DesiredDigestFor(asset.OwnedFormat, []byte(after))
		}
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}, true)
	prompt := &callbackPrompt{callback: func() {
		writeConfigCommandFile(t, source, after)
	}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Incus: fake, Executor: fake, Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) {
		t.Fatalf("changed desired converged: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if len(applier.yards) != 0 {
		t.Fatalf("stale apply reached applier: %#v", applier.yards)
	}
}

func TestConfigApplyRejectsExpandedAllLocalSelectionAfterConfirmation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running",
		},
	}}
	appendMismatchedHashSteps(t, fake, loaded, "0")
	prompt := &callbackPrompt{callback: func() {
		writeConfigCommandFile(t, filepath.Join(configHome, "yards", "named", "config.env"),
			"SSH_PORT=2299\n")
	}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "apply", "--all-local"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Incus: fake, Executor: fake, Config: applier, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) {
		t.Fatalf("expanded selection: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if len(applier.yards) != 0 {
		t.Fatalf("expanded apply reached applier: %#v", applier.yards)
	}
}

func TestConfigApplyExecErrorFailsPreflightWithAssumeYes(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "transport", err: errors.New("transport disconnected")},
		{name: "cancellation", err: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, environment := fixture.Root, fixture.Environment
			loaded := loadConfigCommandContext(t, root, environment, "default")
			fake := &testkit.Incus{
				Instances: map[string]ports.InstanceInfo{
					loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
						Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject,
						Status: "Running",
					},
				},
				ExecSteps: []testkit.IncusExecStep{{Err: test.err}},
			}
			prompt := &testkit.Prompt{}
			applier := &recordingConfigApplier{}
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{
				RepositoryRoot: root, Program: "yard",
				Arguments:   []string{"config", "apply", "--yes"},
				Environment: environment, WorkingDir: root, Prompt: prompt,
				Incus: fake, Executor: fake, Config: applier,
				Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 1 ||
				!strings.Contains(stderr.String(), test.err.Error()) {
				t.Fatalf("exec error: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			if len(prompt.Requests) != 0 || len(applier.yards) != 0 {
				t.Fatalf("exec error prompted=%#v applied=%#v", prompt.Requests, applier.yards)
			}
		})
	}
}

func TestConfigApplyCompletedNonzeroProbeRemainsDrift(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	environment = append(environment, "CODING_TOOL_INTEGRATIONS=codex", "AGENT_codex_CONFIG_DEST=.codex/config.txt")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{
		Instances: map[string]ports.InstanceInfo{
			loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
				Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject,
				Status: "Running",
			},
		},
	}
	appendUnavailableHashSteps(t, fake, loaded)
	appendUnavailableHashSteps(t, fake, loaded)
	appendHashSteps(t, fake, loaded)
	prompt := &testkit.Prompt{}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"config", "apply", "--yes"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Incus: fake, Executor: fake, Config: applier,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("completed nonzero probe: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if len(prompt.Requests) != 0 || strings.Join(applier.yards, ",") != "default" {
		t.Fatalf("completed nonzero prompted=%#v applied=%#v", prompt.Requests, applier.yards)
	}
}

func TestConfigSyncCheckIsReadOnlyAndMutationPromptsOnce(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	environment = append(environment, "SUBYARD_HOST_ID=owner-a")
	source := filepath.Join(testkit.TempDir(t), "source")
	if err := os.MkdirAll(filepath.Join(source, "hosts", "owner-a"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"),
		"{\n  \"schemaVersion\": 1\n}\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "config.env"),
		"DEV_UID=2290\n")
	runConfigSyncGit(t, source, "init", "-q")
	runConfigSyncGit(t, source, "add", "-A")
	runConfigSyncGit(t, source,
		"-c", "user.name=Subyard Test", "-c", "user.email=test@invalid",
		"commit", "-q", "-m", "initial")

	checkPrompt := &testkit.Prompt{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", source, "--check", "--adopt"},
		Environment: environment, WorkingDir: root, Prompt: checkPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stdout.String(), "changes required") {
		t.Fatalf("config sync check: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(checkPrompt.Seen) != 0 {
		t.Fatalf("read-only check prompted: %#v", checkPrompt.Seen)
	}
	content, err := os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil || len(content) != 0 {
		t.Fatalf("read-only check changed live config: %q %v", content, err)
	}
	if _, err := os.Lstat(filepath.Join(configHome, ".sync", "manifest.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only check wrote a manifest: %v", err)
	}

	applyPrompt := &testkit.Prompt{Answers: []bool{true}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", source, "--adopt"},
		Environment: environment, WorkingDir: root, Prompt: applyPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("config sync apply: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(applyPrompt.Requests) != 1 ||
		applyPrompt.Requests[0].Summary != "Synchronize persistent configuration" ||
		applyPrompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("config sync requests=%#v", applyPrompt.Requests)
	}
	content, err = os.ReadFile(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env"))
	if err != nil || string(content) != "DEV_UID=2290\n" {
		t.Fatalf("config sync did not apply host settings: %q %v", content, err)
	}

	convergedPrompt := &testkit.Prompt{}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", source},
		Environment: environment, WorkingDir: root, Prompt: convergedPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 ||
		!strings.Contains(stdout.String(), "already converged") {
		t.Fatalf("converged config sync: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(convergedPrompt.Seen) != 0 {
		t.Fatalf("converged sync prompted: %#v", convergedPrompt.Seen)
	}

	manifestBefore, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil {
		t.Fatal(err)
	}
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"),
		"{\"schemaVersion\":1}\n")
	commitConfigSource(t, source, "reformat source manifest")
	manifestOnlyPrompt := &testkit.Prompt{Answers: []bool{false}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", source},
		Environment: environment, WorkingDir: root, Prompt: manifestOnlyPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("manifest-only decline: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(manifestOnlyPrompt.Requests) != 1 ||
		manifestOnlyPrompt.Requests[0].Summary != "Synchronize persistent configuration" ||
		manifestOnlyPrompt.Requests[0].Default != domain.ConfirmationDefaultYes ||
		!reflect.DeepEqual(manifestOnlyPrompt.Requests[0].Consequences,
			[]string{"update versioned configuration manifest metadata"}) {
		t.Fatalf("manifest-only requests=%#v", manifestOnlyPrompt.Requests)
	}
	manifestAfter, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil || !bytes.Equal(manifestAfter, manifestBefore) {
		t.Fatalf("declined manifest-only sync changed manifest: equal=%v err=%v",
			bytes.Equal(manifestAfter, manifestBefore), err)
	}
}

func TestConfigSyncCheckLeavesRecoveryPendingAndMutationRecoversFirst(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	environment = append(environment, "SUBYARD_HOST_ID=owner-a")
	transactionID := "1-dddddddddddddddd"
	transactionRoot := filepath.Join(
		configHome, ".sync", "transactions", transactionID,
	)
	if err := os.MkdirAll(transactionRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	before := []byte("DEV_UID=2291\n")
	after := []byte("DEV_UID=2999\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "config.env"), string(after))
	writeConfigCommandFile(
		t, filepath.Join(transactionRoot, "backup", "config.env"), string(before),
	)
	writeConfigCommandFile(
		t, filepath.Join(configHome, ".sync", "transaction.json"),
		fmt.Sprintf(`{
  "schemaVersion": 1,
  "id": %q,
  "phase": "applying",
  "planDigest": %q,
  "newManifestDigest": %q,
  "applied": 1,
  "entries": [{
    "path": "config.env",
    "action": "update",
    "existed": true,
    "beforeDigest": %q,
    "afterDigest": %q,
    "beforeMode": 384,
    "afterMode": 384
  }]
}
`, transactionID, strings.Repeat("a", 64), strings.Repeat("b", 64),
			fmt.Sprintf("%x", sha256.Sum256(before)), fmt.Sprintf("%x", sha256.Sum256(after))),
	)
	source := filepath.Join(testkit.TempDir(t), "source")
	if err := os.MkdirAll(filepath.Join(source, "hosts", "owner-a"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"),
		"{\n  \"schemaVersion\": 1\n}\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "config.env"),
		"DEV_UID=2291\n")
	runConfigSyncGit(t, source, "init", "-q")
	runConfigSyncGit(t, source, "add", "-A")
	runConfigSyncGit(t, source,
		"-c", "user.name=Subyard Test", "-c", "user.email=test@invalid",
		"commit", "-q", "-m", "initial")

	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "status", "--offline"},
		Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stdout.String(), "recovery: required") ||
		!strings.Contains(stdout.String(), "live: blocked") {
		t.Fatalf("pending recovery status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if _, err := os.Lstat(filepath.Join(configHome, ".sync", "transaction.json")); err != nil {
		t.Fatalf("read-only status changed pending recovery state: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", source, "--check", "--adopt"},
		Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "interrupted transaction requires recovery") {
		t.Fatalf("pending recovery check: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if _, err := os.Lstat(filepath.Join(configHome, ".sync", "transaction.json")); err != nil {
		t.Fatalf("read-only check changed pending recovery state: %v", err)
	}

	prompt := &testkit.Prompt{Answers: []bool{true}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", source, "--adopt"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("recovery-first sync: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(prompt.Requests) != 1 ||
		prompt.Requests[0].Summary != "Synchronize persistent configuration" ||
		prompt.Requests[0].Default != domain.ConfirmationDefaultYes ||
		!strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"), "add .sync/settings/config.env") {
		t.Fatalf("recovery-first sync requests=%#v", prompt.Requests)
	}
	if _, err := os.Lstat(filepath.Join(configHome, ".sync", "transaction.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful recovery left its journal: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env"))
	if err != nil || string(content) != "DEV_UID=2291\n" {
		t.Fatalf("recovery-first sync did not apply source: %q %v", content, err)
	}
	local, err := os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil || string(local) != string(before) {
		t.Fatalf("recovery-first sync lost restored local settings: %q %v", local, err)
	}
}

func TestConfigSyncAssumeYesRejectsInvalidRecoveryJournalBeforePlanning(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, "DEV_UID=2299\n")
	transactionID := "1-eeeeeeeeeeeeeeee"
	writeConfigCommandFile(
		t, filepath.Join(configHome, ".sync", "transaction.json"),
		fmt.Sprintf(`{
  "schemaVersion": 1,
  "id": %q,
  "phase": "untrusted",
  "planDigest": %q,
  "newManifestDigest": %q,
  "applied": 0,
  "entries": []
}

`, transactionID, strings.Repeat("a", 64), strings.Repeat("b", 64)),
	)
	prompt := &testkit.Prompt{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", filepath.Join(testkit.TempDir(t), "source"), "--yes"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "unknown config sync transaction phase") {
		t.Fatalf("invalid recovery: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "DEV_UID=2299\n" {
		t.Fatalf("invalid recovery changed target: %q err=%v", got, err)
	}
	if len(prompt.Requests) != 0 {
		t.Fatalf("invalid recovery prompted: %#v", prompt.Requests)
	}
	if _, err := os.Lstat(configsync.TransactionPath(configHome)); err != nil {
		t.Fatalf("invalid recovery discarded its journal: %v", err)
	}
}

func TestConfigSyncNamedStatusLeavesRecoveryPending(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target, transaction := seedConfigSyncRecoveryJournal(t, configHome)
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "named", "config.env"), "")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"-Y", "named", "config", "sync", "status", "--offline"},
		Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stdout.String(), "recovery: required") {
		t.Fatalf("named recovery status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if _, err := os.Lstat(transaction); err != nil {
		t.Fatalf("named status consumed recovery journal: %v", err)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "DEV_UID=2999\n" {
		t.Fatalf("named status recovered live target: %q err=%v", content, err)
	}
}

func TestConfigSyncReadOnlyModesDoNotRecoverUnrelatedOwnerState(t *testing.T) {
	for _, recovery := range []struct {
		name string
		path func(string, []string) string
	}{
		{
			name: "owner inventory",
			path: func(_ string, environment []string) string {
				return filepath.Join(
					environmentValue(environment, "SUBYARD_HOME"),
					"owner-inventory",
					"registration.json",
				)
			},
		},
		{
			name: "HostID rename",
			path: func(configHome string, _ []string) string {
				return configsync.HostIDRenameTransactionPath(configHome)
			},
		},
	} {
		for _, invocation := range []struct {
			name      string
			arguments []string
			wantCode  int
			wantText  string
		}{
			{
				name: "status", arguments: []string{"config", "sync", "status", "--offline"},
				wantCode: 1, wantText: "Versioned configuration sync status",
			},
			{
				name: "check", arguments: []string{"config", "sync", "--check"},
				wantCode: 2, wantText: "no checkout was provided or registered",
			},
		} {
			t.Run(recovery.name+"/"+invocation.name, func(t *testing.T) {
				fixture := newFixture(t, withCheckoutConfig())
				root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
				environment = append(environment, "SUBYARD_HOST_ID=owner-a")
				journalPath := recovery.path(configHome, environment)
				journal := []byte("{invalid-owner-recovery\n")
				writeConfigCommandFile(t, journalPath, string(journal))

				var stdout, stderr bytes.Buffer
				program := fixture.New(Options{
					RepositoryRoot: root, Program: "yard", Arguments: invocation.arguments,
					Environment: environment, WorkingDir: root, Stdout: &stdout, Stderr: &stderr,
				})
				code := program.Run(context.Background())
				output := stdout.String() + stderr.String()
				if code != invocation.wantCode || !strings.Contains(output, invocation.wantText) {
					t.Fatalf("config sync read-only mode: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
				got, err := os.ReadFile(journalPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, journal) {
					t.Fatalf("config sync read-only mode changed recovery journal: got %q, want %q", got, journal)
				}
			})
		}
	}
}

func TestConfigSyncRemoteRoutingIgnoresLocalRecoveryJournal(t *testing.T) {
	for _, test := range []struct {
		name      string
		arguments []string
	}{
		{name: "mutation", arguments: []string{"sync", "--yes"}},
		{name: "check", arguments: []string{"sync", "--check"}},
		{name: "status", arguments: []string{"sync", "status", "--offline"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
			target, transaction := seedConfigSyncRecoveryJournal(t, configHome)
			writeConfigCommandFile(t,
				filepath.Join(configHome, "yards", "remote", "config.env"),
				"YARD_TYPE=remote\nREMOTE_DEST=owner.example\nREMOTE_YARD=inner\nDEV_UID=4444\n")
			fakeBin := filepath.Join(home, "fake-bin")
			logPath := filepath.Join(home, "ssh-arguments")
			writeConfigExactSSHMock(t, fakeBin, logPath)
			t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
			environment = append(environment,
				"PATH="+os.Getenv("PATH"),
				"SUBYARD_TEST_SSH_LOG="+logPath)
			arguments := append([]string{"-Y", "remote", "config"}, test.arguments...)
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{
				RepositoryRoot: root, Program: "yard", Arguments: arguments,
				Environment: environment, WorkingDir: root,
				Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("remote %s: code=%d stdout=%s stderr=%s",
					test.name, code, stdout.String(), stderr.String())
			}
			if _, err := os.Lstat(logPath); err != nil {
				t.Fatalf("remote %s was not forwarded: %v", test.name, err)
			}
			if _, err := os.Lstat(transaction); err != nil {
				t.Fatalf("remote %s consumed local recovery journal: %v", test.name, err)
			}
			if content, err := os.ReadFile(target); err != nil || string(content) != "DEV_UID=2999\n" {
				t.Fatalf("remote %s recovered local target: %q err=%v",
					test.name, content, err)
			}
		})
	}
}

func TestConfigSourceConnectClonesRegistersAndAppliesWithOnePrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	source := configSourceGitRepository(t, "owner-a", "DEV_UID=2292\n")
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", source,
			"--host-id", "owner-a",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("source connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(prompt.Requests) != 1 ||
		prompt.Requests[0].Summary != "Connect versioned configuration source" ||
		prompt.Requests[0].Default != domain.ConfirmationDefaultYes ||
		!strings.Contains(strings.Join(prompt.Requests[0].Consequences, "\n"),
			"update versioned configuration manifest metadata") {
		t.Fatalf("source connect requests=%#v", prompt.Requests)
	}
	for _, expected := range []string{
		"[apply] config.sync.checkout: owner configuration checkout",
		"[apply] config.sync.host-id: owner host identity",
		"desired: owner-a",
		"config sync: connected " + checkout,
		"config sync: applied generation 1",
	} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("source connect omitted %q:\n%s", expected, stdout.String())
		}
	}
	content, err := os.ReadFile(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env"))
	if err != nil || string(content) != "DEV_UID=2292\n" {
		t.Fatalf("source connect did not apply host config: %q %v", content, err)
	}
	record, exists, err := configsync.ReadSourceRecord(configHome)
	if err != nil || !exists || record.Checkout != checkout {
		t.Fatalf("source record: %#v exists=%v err=%v", record, exists, err)
	}
	origin := strings.TrimSpace(configSourceGitOutput(
		t, checkout, "remote", "get-url", "origin",
	))
	if origin != source {
		t.Fatalf("cloned origin = %q, want %q", origin, source)
	}

	stdout.Reset()
	stderr.Reset()
	pathPrompt := &testkit.Prompt{}
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "path"},
		Environment: environment, WorkingDir: root, Prompt: pathPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 ||
		strings.TrimSpace(stdout.String()) != checkout {
		t.Fatalf("source path: code=%d stdout=%q stderr=%q",
			code, stdout.String(), stderr.String())
	}
	if len(pathPrompt.Requests) != 0 {
		t.Fatalf("read-only path prompted: %#v", pathPrompt.Requests)
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync"},
		Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 ||
		!strings.Contains(stdout.String(), "already converged") {
		t.Fatalf("registered source sync: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}

	idempotentPrompt := &testkit.Prompt{}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", source,
			"--host-id", "owner-a", "--checkout", checkout,
		},
		Environment: environment, WorkingDir: root, Prompt: idempotentPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 ||
		!strings.Contains(stdout.String(), "already converged") {
		t.Fatalf("idempotent connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(idempotentPrompt.Seen) != 0 {
		t.Fatalf("idempotent connect prompted: %#v", idempotentPrompt.Seen)
	}
}

func TestConfigSourceConnectOnboardsSharedOnlySource(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	source := configSharedOnlyGitRepository(t)
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", source, "--host-id", "owner-a",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("shared-only source connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(prompt.Seen) != 1 {
		t.Fatalf("shared-only source connect prompted %d times: %#v",
			len(prompt.Seen), prompt.Seen)
	}
	for _, expected := range []string{
		"[apply] config.sync.checkout: owner configuration checkout",
		"[apply] config.sync.host-id: owner host identity",
		"desired: owner-a",
		"[apply] config.sync.file.0:",
		"overrides/shared/config.env",
		"config sync: connected " + checkout,
	} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("shared-only source connect omitted %q:\n%s", expected, stdout.String())
		}
	}
	if strings.Contains(stdout.String(), "images:debian/13") {
		t.Fatalf("source connect printed a configuration value:\n%s", stdout.String())
	}
	content, err := os.ReadFile(
		filepath.Join(configHome, config.GitSettingsRelativePath, "overrides", "shared", "config.env"),
	)
	if err != nil || string(content) != "YARD_IMAGE=images:debian/13\n" {
		t.Fatalf("source connect did not apply shared settings: %q %v", content, err)
	}
	content, err = os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil || len(content) != 0 {
		t.Fatalf("shared-only connect changed unmanaged host settings: %q %v", content, err)
	}
	content, err = os.ReadFile(configsync.HostIDPath(configHome))
	if err != nil || string(content) != "owner-a\n" {
		t.Fatalf("shared-only connect did not save local host ID: %q %v", content, err)
	}
	if _, err := os.Lstat(filepath.Join(checkout, "hosts")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source connect created a hosts tree in Git checkout: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "--check"},
		Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 ||
		!strings.Contains(stdout.String(), "config sync check: converged") {
		t.Fatalf("shared-only repeated check: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
}

func TestConfigSyncTransitionsBetweenSharedOnlyAndHostOverlay(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	source := configSharedOnlyGitRepository(t)
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", source, "--host-id", "owner-a", "--yes",
		},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("initial shared-only connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}

	writeConfigCommandFile(
		t, filepath.Join(source, "hosts", "owner-a", "config.env"), "DEV_UID=2294\n",
	)
	commitConfigSource(t, source, "add owner-a overlay")
	runConfigSyncGit(t, checkout, "pull", "--ff-only")
	for _, directory := range []string{
		filepath.Join(checkout, "hosts"),
		filepath.Join(checkout, "hosts", "owner-a"),
	} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(
		filepath.Join(checkout, "hosts", "owner-a", "config.env"), 0o600,
	); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	checkPrompt := &testkit.Prompt{}
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "--check", "--adopt"},
		Environment: environment, WorkingDir: root, Prompt: checkPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stdout.String(), "config sync check: changes required") ||
		!strings.Contains(stdout.String(), "config.env") {
		t.Fatalf("host overlay check: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(checkPrompt.Seen) != 0 {
		t.Fatalf("host overlay --check prompted: %#v", checkPrompt.Seen)
	}

	declinePrompt := &testkit.Prompt{Answers: []bool{false}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "--adopt"},
		Environment: environment, WorkingDir: root, Prompt: declinePrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("declined host overlay: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	content, err := os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil || len(content) != 0 {
		t.Fatalf("declined host overlay changed live settings: %q %v", content, err)
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "--adopt"},
		Environment: environment, WorkingDir: root,
		Prompt: &testkit.Prompt{Answers: []bool{true}},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("apply host overlay: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	content, err = os.ReadFile(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env"))
	if err != nil || string(content) != "DEV_UID=2294\n" {
		t.Fatalf("host overlay was not applied: %q %v", content, err)
	}

	if err := os.RemoveAll(filepath.Join(source, "hosts", "owner-a")); err != nil {
		t.Fatal(err)
	}
	commitConfigSource(t, source, "remove owner-a overlay")
	runConfigSyncGit(t, checkout, "pull", "--ff-only")
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "--check"},
		Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stdout.String(), "delete") ||
		!strings.Contains(stdout.String(), "config.env") {
		t.Fatalf("host overlay removal check: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "--yes"},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("remove host overlay: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if _, err := os.Lstat(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env")); !errors.Is(
		err, os.ErrNotExist,
	) {
		t.Fatalf("managed host overlay survived removal: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync"},
		Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 ||
		!strings.Contains(stdout.String(), "already converged") {
		t.Fatalf("shared-only repeat sync: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
}

func TestConfigSourceConnectDeclineLeavesNoCheckoutOrRegistration(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	source := configSourceGitRepository(t, "owner-a", "DEV_UID=2293\n")
	checkout := filepath.Join(home, "declined-source")
	prompt := &testkit.Prompt{Answers: []bool{false}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", source,
			"--host-id", "owner-a", "--checkout", checkout, "--apply",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Config: applier,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("declined source connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if _, err := os.Lstat(checkout); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("declined connect left checkout: %v", err)
	}
	if _, exists, err := configsync.ReadSourceRecord(configHome); err != nil || exists {
		t.Fatalf("declined connect registered source: exists=%v err=%v", exists, err)
	}
	if len(applier.yards) != 0 {
		t.Fatalf("declined connect materialized yards: %#v", applier.yards)
	}
	stages, err := filepath.Glob(filepath.Join(home, sourceStagePrefix+"*"))
	if err != nil || len(stages) != 0 {
		t.Fatalf("declined connect left stages: %#v err=%v", stages, err)
	}
	content, err := os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil || len(content) != 0 {
		t.Fatalf("declined connect changed live config: %q %v", content, err)
	}
}

// Facts that change while the operator decides are refused in this order, and
// a refused connect registers and applies nothing.
func TestConfigSourceConnectOrdersRefusalsAfterConfirmation(t *testing.T) {
	const registration, checkout, settings = "registration", "checkout", "settings"
	for _, test := range []struct {
		cloned  bool
		changes []string
		want    string
	}{
		{false, []string{registration, checkout, settings}, "configuration source registration changed after preview"},
		{false, []string{checkout, settings}, "configuration checkout appeared after preview"},
		{false, []string{settings}, ".sync/settings/config.env changed after preview"},
		{true, []string{registration, checkout, settings}, "configuration source registration changed after preview"},
		{true, []string{checkout, settings}, "configuration checkout changed after preview"},
		{true, []string{settings}, ".sync/settings/config.env changed after preview"},
	} {
		t.Run(fmt.Sprintf("cloned=%t %s", test.cloned, strings.Join(test.changes, "+")), func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			source := configSourceGitRepository(t, "owner-a", "DEV_UID=2293\n")
			target := filepath.Join(fixture.Home, "source-checkout")
			if test.cloned {
				runConfigSyncGit(t, fixture.Home, "clone", "-q", source, target)
				if err := hardenClonedConfigSource(target); err != nil {
					t.Fatal(err)
				}
			}
			change := map[string]func(){
				registration: func() {
					if err := configsync.RegisterSourceOrigin(fixture.ConfigHome, filepath.Join(fixture.Home, "other"), source); err != nil {
						t.Fatal(err)
					}
				},
				checkout: func() { writeConfigCommandFile(t, filepath.Join(target, "late.txt"), "late\n") },
				settings: func() {
					writeConfigCommandFile(t, filepath.Join(fixture.ConfigHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2600\n")
				},
			}
			prompt := &callbackPrompt{callback: func() {
				for _, name := range test.changes {
					change[name]()
				}
			}}
			var stderr strings.Builder
			program := fixture.New(Options{Arguments: []string{"config", "sync", "connect", source, "--host-id", "owner-a", "--checkout", target},
				Prompt: prompt, Stdout: io.Discard, Stderr: &stderr})
			if code := program.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), test.want) ||
				!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) || len(prompt.requests) != 1 {
				t.Errorf("code=%d prompts=%d stderr=%s", code, len(prompt.requests), &stderr)
			}
			record, registered, err := configsync.ReadSourceRecord(fixture.ConfigHome)
			if err != nil || registered != slices.Contains(test.changes, registration) || record.Checkout == target {
				t.Errorf("registration after the refusal: %#v %t %v", record, registered, err)
			}
			if _, err := os.Lstat(filepath.Join(target, ".git")); (err == nil) != test.cloned {
				t.Errorf("checkout after the refusal: %v", err)
			}
			if _, err := os.Lstat(configsync.HostIDPath(fixture.ConfigHome)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the refused connect saved the host ID: %v", err)
			}
			if stages, err := filepath.Glob(filepath.Join(fixture.Home, sourceStagePrefix+"*")); err != nil || len(stages) != 0 {
				t.Errorf("stages left: %v %v", stages, err)
			}
		})
	}
}

// The first push is the last effect: when it fails, the source is already
// registered and applied.
func TestConfigSourceConnectPushesTheInitialCommitLast(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	f := configGitAuthoringFixture{t: t, fixture: fixture, environment: append(fixture.Environment,
		"GIT_AUTHOR_NAME=Subyard Test", "GIT_AUTHOR_EMAIL=test@invalid", "GIT_COMMITTER_NAME=Subyard Test", "GIT_COMMITTER_EMAIL=test@invalid")}
	remote := filepath.Join(testkit.TempDir(t), "empty.git")
	runConfigSyncGit(t, filepath.Dir(remote), "init", "--bare", "-q", remote)
	hook := filepath.Join(remote, "hooks", "pre-receive")
	testkit.WriteFile(t, hook, []byte("#!/bin/sh\nexit 1\n"), 0o700)
	f.run(1, "config", "sync", "connect", remote, "--host-id", "owner-a", "--init", "--yes")
	if !strings.Contains(f.stderr.String(), "checkout remains registered and ahead for a safe retry") {
		t.Errorf("failed initial push: %s", &f.stderr)
	}
	if _, registered, err := configsync.ReadSourceRecord(fixture.ConfigHome); err != nil || !registered {
		t.Errorf("registration: %t %v", registered, err)
	}
	if id, err := os.ReadFile(configsync.HostIDPath(fixture.ConfigHome)); err != nil || string(id) != "owner-a\n" {
		t.Errorf("host ID: %q %v", id, err)
	}
	if refs := configSourceGitOutput(t, remote, "for-each-ref"); refs != "" {
		t.Errorf("the refused push left %q", refs)
	}
}

func TestConfigSourceConnectRejectsEmbeddedCredentialsAndRemoteForwards(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	preconditionPrompt := &testkit.Prompt{}
	var stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect",
			"https://token@example.invalid/private.git", "--yes",
		},
		Environment: environment, WorkingDir: root, Prompt: preconditionPrompt,
		Stdout: &bytes.Buffer{}, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "credentials must not be embedded") {
		t.Fatalf("credential URL: code=%d stderr=%s", code, stderr.String())
	}
	if len(preconditionPrompt.Requests) != 0 {
		t.Fatalf("credential precondition prompted: %#v", preconditionPrompt.Requests)
	}

	writeConfigCommandFile(t,
		filepath.Join(configHome, "yards", "remote", "config.env"),
		"ACCESS_KIND=remote\nREMOTE_DEST=owner.example\nREMOTE_YARD=inner\nDEV_UID=4444\n")
	fakeBin := filepath.Join(home, "fake-bin")
	logPath := filepath.Join(home, "ssh-arguments")
	writeConfigExactSSHMock(t, fakeBin, logPath)
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
	environment = append(environment,
		"PATH="+os.Getenv("PATH"),
		"SUBYARD_TEST_SSH_LOG="+logPath)
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"-Y", "remote", "config", "sync", "connect",
			"git@example.invalid:private/config.git",
			"--host-id", "owner-b", "--yes",
		},
		Environment: environment, WorkingDir: root,
		Stdout: &bytes.Buffer{}, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("remote source forwarding: code=%d stderr=%s", code, stderr.String())
	}
	forwarded, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	output := string(forwarded)
	for _, expected := range []string{
		"rpc", "operation.plan", "operation.execute", "git@example.invalid:private/config.git", "--host-id", "owner-b",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("remote source forwarding omitted %q:\n%s", expected, output)
		}
	}
	snapshotLocal := func() map[string]config.PersistentFileSnapshot {
		t.Helper()
		files := map[string]config.PersistentFileSnapshot{}
		if err := filepath.Walk(configHome, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			files[path], err = config.ReadPersistentFileSnapshot(configHome, path)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := snapshotLocal()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"-Y", "remote", "config", "set", "DEV_UID", "2456", "--scope", "yard", "--git", "--yes"},
		Environment: environment, WorkingDir: root,
		Stdout: &bytes.Buffer{}, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("remote Git authoring: code=%d stderr=%s", code, stderr.String())
	}
	forwarded, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"rpc", "operation.plan", "operation.execute", "DEV_UID", "2456", "--scope", "yard", "--git",
	} {
		if !strings.Contains(string(forwarded), expected) {
			t.Fatalf("remote Git authoring omitted %q:\n%s", expected, forwarded)
		}
	}
	if after := snapshotLocal(); !reflect.DeepEqual(after, before) {
		t.Fatal("remote Git authoring changed controller-local configuration")
	}
}

func TestConfigSyncStatusNotConfiguredAndOldSourceCommandsAreRemoved(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	readOnlyPrompt := &testkit.Prompt{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "status", "--offline"},
		Environment: environment, WorkingDir: root, Prompt: readOnlyPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 {
		t.Fatalf("unconfigured status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	for _, expected := range []string{
		"versioned: no",
		"automation: manual",
		"registration: not configured",
		"yard config sync connect <git-url>",
	} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("unconfigured status omitted %q:\n%s", expected, stdout.String())
		}
	}
	if len(readOnlyPrompt.Requests) != 0 {
		t.Fatalf("read-only status prompted: %#v", readOnlyPrompt.Requests)
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "source", "path"},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 2 {
		t.Fatalf("removed config source command: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "help"},
		Environment: environment, WorkingDir: root, Prompt: readOnlyPrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("sync help: code=%d stderr=%s", code, stderr.String())
	}
	for _, expected := range []string{
		"config sync connect <git-url>",
		"config sync status",
		"config sync pull --apply",
		"config sync push",
		"no background pull or push",
		"runtime state never enter Git settings",
	} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("sync help omitted %q:\n%s", expected, stdout.String())
		}
	}
	if strings.Contains(stdout.String(), "config source") {
		t.Fatalf("sync help retained removed source command:\n%s", stdout.String())
	}
	if len(readOnlyPrompt.Requests) != 0 {
		t.Fatalf("read-only sync help prompted: %#v", readOnlyPrompt.Requests)
	}
}

func TestConfigSyncConnectInitCreatesInitialCommit(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, environment := fixture.Root, fixture.Home, fixture.Environment
	remote := filepath.Join(testkit.TempDir(t), "empty.git")
	runConfigSyncGit(t, filepath.Dir(remote), "init", "--bare", "-q", remote)
	environment = append(environment,
		"GIT_AUTHOR_NAME=Subyard Test",
		"GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=Subyard Test",
		"GIT_COMMITTER_EMAIL=test@invalid",
	)
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", remote,
			"--host-id", "owner-a", "--init", "--yes",
		},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("init connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	manifest := configSourceGitOutput(
		t, remote, "show", "HEAD:subyard-config.json",
	)
	if !strings.Contains(manifest, `"schemaVersion": 1`) {
		t.Fatalf("initial manifest = %q", manifest)
	}
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	upstream := strings.TrimSpace(configSourceGitOutput(
		t, checkout, "rev-parse", "--abbrev-ref", "@{upstream}",
	))
	if upstream == "" {
		t.Fatal("initialized checkout has no upstream")
	}
}

func TestConfigSyncConnectInitDeclineLeavesExistingCheckoutUnborn(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	remote := filepath.Join(testkit.TempDir(t), "empty.git")
	runConfigSyncGit(t, filepath.Dir(remote), "init", "--bare", "-q", remote)
	checkout := filepath.Join(home, "existing-empty")
	runConfigSyncGit(t, home, "clone", "-q", remote, checkout)
	if err := hardenClonedConfigSource(checkout); err != nil {
		t.Fatal(err)
	}
	environment = append(environment,
		"GIT_AUTHOR_NAME=Subyard Test",
		"GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=Subyard Test",
		"GIT_COMMITTER_EMAIL=test@invalid",
	)
	before := snapshotConfigCheckout(t, checkout)
	prompt := &testkit.Prompt{Answers: []bool{false}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", remote, "--checkout", checkout,
			"--host-id", "owner-a", "--init",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("declined existing init: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if after := snapshotConfigCheckout(t, checkout); !reflect.DeepEqual(after, before) {
		t.Fatalf("declined existing init changed checkout:\nbefore=%#v\nafter=%#v", before, after)
	}
	if _, exists, err := configsync.ReadSourceRecord(configHome); err != nil || exists {
		t.Fatalf("declined existing init registered source: exists=%v err=%v", exists, err)
	}
}

func TestConfigSyncConnectInitChangesExistingCheckoutAfterConsent(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, environment := fixture.Root, fixture.Home, fixture.Environment
	remote := filepath.Join(testkit.TempDir(t), "empty.git")
	runConfigSyncGit(t, filepath.Dir(remote), "init", "--bare", "-q", remote)
	checkout := filepath.Join(home, "existing-empty")
	runConfigSyncGit(t, home, "clone", "-q", remote, checkout)
	if err := hardenClonedConfigSource(checkout); err != nil {
		t.Fatal(err)
	}
	environment = append(environment,
		"GIT_AUTHOR_NAME=Subyard Test",
		"GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=Subyard Test",
		"GIT_COMMITTER_EMAIL=test@invalid",
	)
	before := snapshotConfigCheckout(t, checkout)
	prompt := &callbackPrompt{callback: func() {
		if during := snapshotConfigCheckout(t, checkout); !reflect.DeepEqual(during, before) {
			t.Fatalf("existing checkout changed before consent:\nbefore=%#v\nduring=%#v", before, during)
		}
	}}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", remote, "--checkout", checkout,
			"--host-id", "owner-a", "--init",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("accepted existing init: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	manifest := configSourceGitOutput(t, checkout, "show", "HEAD:subyard-config.json")
	if !strings.Contains(manifest, `"schemaVersion": 1`) {
		t.Fatalf("accepted existing init manifest = %q", manifest)
	}
}

func TestConfigSyncConnectApplyRefreshesAffectedRunningYardWithOnePrompt(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	source := filepath.Join(testkit.TempDir(t), "source")
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"),
		"{\n  \"schemaVersion\": 1\n}\n")
	relative := filepath.Join("codex", "config.toml")
	content := "model = \"test\"\n"
	writeConfigCommandFile(t,
		filepath.Join(source, "hosts", "owner-a", "overrides", "agents", relative),
		content)
	runConfigSyncGit(t, source, "init", "-q")
	commitConfigSource(t, source, "host file setting")
	writeConfigCommandFile(t,
		filepath.Join(configHome, "overrides", "host", "agents", relative),
		content, 0o600)

	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {
			Name:    loaded.Context.YardInstanceName,
			Project: loaded.Context.IncusProject,
			Status:  "Running",
		},
	}}
	appendHashSteps(t, fake, loaded)
	appendHashSteps(t, fake, loaded)
	appendHashSteps(t, fake, loaded)
	prompt := &testkit.Prompt{Answers: []bool{true}}
	applier := &recordingConfigApplier{}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", source,
			"--host-id", "owner-a", "--apply",
		},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Incus: fake, Executor: fake, Config: applier,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("connect --apply: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(prompt.Seen) != 1 {
		t.Fatalf("connect --apply prompted %d times: %#v", len(prompt.Seen), prompt.Seen)
	}
	if len(applier.yards) != 0 {
		t.Fatalf("connect --apply refreshed converged yards %#v", applier.yards)
	}
}

func TestConfigSyncPullFetchesFastForwardsAndImports(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	remote, publisher := configBareSourceRepository(
		t, "owner-a", "DEV_UID=2295\n",
	)
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", remote,
			"--host-id", "owner-a", "--yes",
		},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}

	writeConfigCommandFile(t,
		filepath.Join(publisher, "hosts", "owner-a", "config.env"),
		"DEV_UID=2296\n")
	commitConfigSource(t, publisher, "remote update")
	runConfigSyncGit(t, publisher, "push", "-q")
	checkoutBeforeDecline := strings.TrimSpace(configSourceGitOutput(
		t, checkout, "rev-parse", "HEAD",
	))
	checkoutStateBeforeDecline := snapshotConfigCheckout(t, checkout)
	declinePrompt := &testkit.Prompt{Answers: []bool{false}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "pull"},
		Environment: environment, WorkingDir: root, Prompt: declinePrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("declined pull: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(declinePrompt.Requests) != 1 ||
		declinePrompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("declined pull requests=%#v", declinePrompt.Requests)
	}
	if head := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD")); head != checkoutBeforeDecline {
		t.Fatalf("declined pull advanced checkout: before=%s after=%s",
			checkoutBeforeDecline, head)
	}
	if after := snapshotConfigCheckout(t, checkout); !reflect.DeepEqual(after, checkoutStateBeforeDecline) {
		t.Fatalf("declined pull changed registered checkout:\nbefore=%#v\nafter=%#v",
			checkoutStateBeforeDecline, after)
	}
	if content, err := os.ReadFile(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env")); err != nil ||
		strings.TrimSpace(string(content)) != "DEV_UID=2295" {
		t.Fatalf("declined pull changed live settings: %q err=%v", content, err)
	}

	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "status"},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stdout.String(), "relation: behind 1") {
		t.Fatalf("behind status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}

	prompt := &testkit.Prompt{Answers: []bool{true}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "pull"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("pull: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(prompt.Requests) != 1 ||
		prompt.Requests[0].Summary != "Pull versioned configuration" ||
		prompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("pull requests=%#v", prompt.Requests)
	}
	content, err := os.ReadFile(filepath.Join(configHome, config.GitSettingsRelativePath, "config.env"))
	if err != nil || strings.TrimSpace(string(content)) != "DEV_UID=2296" {
		t.Fatalf("pull did not import remote settings: %q %v", content, err)
	}
	head := strings.TrimSpace(configSourceGitOutput(
		t, checkout, "rev-parse", "HEAD",
	))
	upstream := strings.TrimSpace(configSourceGitOutput(
		t, checkout, "rev-parse", "@{upstream}",
	))
	if head != upstream {
		t.Fatalf("pull did not fast-forward: head=%s upstream=%s", head, upstream)
	}

	publishedYard := filepath.Join(publisher, "hosts", "owner-a", "yards", "demo", "config.env")
	localYard := filepath.Join(configHome, "yards", "demo", "config.env")
	const localInvalid = "SSH_PORT=invalid\n"
	writeConfigCommandFile(t, publishedYard, "DEV_SUDO=invalid\n")
	writeConfigCommandFile(t, localYard, localInvalid)
	commitConfigSource(t, publisher, "Publish invalid yard settings")
	runConfigSyncGit(t, publisher, "push", "-q")
	checkoutBefore := snapshotConfigCheckout(t, checkout)
	manifestBefore := mustReadConfigFixture(t, configsync.ManifestPath(configHome))
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "pull", "--yes"},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "hosts/owner-a/yards/demo/config.env:1: DEV_SUDO") ||
		!strings.Contains(stderr.String(), "yards/demo/config.env:1: SSH_PORT") {
		t.Fatalf("invalid pull: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if !reflect.DeepEqual(snapshotConfigCheckout(t, checkout), checkoutBefore) ||
		!bytes.Equal(mustReadConfigFixture(t, configsync.ManifestPath(configHome)), manifestBefore) ||
		!bytes.Equal(mustReadConfigFixture(t, filepath.Join(configHome, config.GitSettingsRelativePath, "config.env")), content) ||
		string(mustReadConfigFixture(t, localYard)) != localInvalid {
		t.Fatal("refused pull changed the checkout, cache or local settings")
	}
}

func TestConfigSyncPullPromptsForManifestOnlyApplyWithoutFastForward(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	remote, publisher := configBareSourceRepository(
		t, "owner-a", "DEV_UID=2296\n",
	)
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", remote,
			"--host-id", "owner-a", "--yes",
		},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	manifestBefore, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil {
		t.Fatal(err)
	}

	writeConfigCommandFile(t, filepath.Join(publisher, "subyard-config.json"),
		"{\"schemaVersion\":1}\n")
	commitConfigSource(t, publisher, "reformat source manifest")
	runConfigSyncGit(t, publisher, "push", "-q")
	runConfigSyncGit(t, checkout, "pull", "--ff-only", "-q")
	if err := os.Chmod(filepath.Join(checkout, "subyard-config.json"), 0o600); err != nil {
		t.Fatal(err)
	}

	prompt := &testkit.Prompt{Answers: []bool{false}}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "pull"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("manifest-only pull decline: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(prompt.Requests) != 1 ||
		prompt.Requests[0].Summary != "Pull versioned configuration" ||
		prompt.Requests[0].Default != domain.ConfirmationDefaultYes ||
		!reflect.DeepEqual(prompt.Requests[0].Consequences,
			[]string{"update versioned configuration manifest metadata"}) {
		t.Fatalf("manifest-only pull requests=%#v", prompt.Requests)
	}
	manifestAfter, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil || !bytes.Equal(manifestAfter, manifestBefore) {
		t.Fatalf("declined manifest-only pull changed manifest: equal=%v err=%v",
			bytes.Equal(manifestAfter, manifestBefore), err)
	}
}

func TestConfigSyncPullAndPushNoOpsDoNotPromptOrMutate(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	remote, _ := configBareSourceRepository(
		t, "owner-a", "DEV_UID='2297'\n",
	)
	environment = append(environment,
		"GIT_AUTHOR_NAME=Subyard Test",
		"GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=Subyard Test",
		"GIT_COMMITTER_EMAIL=test@invalid",
	)
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", remote,
			"--host-id", "owner-a", "--yes",
		},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	manifestBefore, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil {
		t.Fatal(err)
	}
	checkoutBefore := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD"))
	remoteBefore := strings.TrimSpace(configSourceGitOutput(t, remote, "rev-parse", "HEAD"))

	for _, test := range []struct {
		name      string
		arguments []string
	}{
		{name: "pull", arguments: []string{"config", "sync", "pull"}},
		{name: "push", arguments: []string{"config", "sync", "push", "-m", "No changes"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkoutStateBefore := snapshotConfigCheckout(t, checkout)
			prompt := &testkit.Prompt{}
			stdout.Reset()
			stderr.Reset()
			program := mustNew(t, Options{
				RepositoryRoot: root, Program: "yard", Arguments: test.arguments,
				Environment: environment, WorkingDir: root, Prompt: prompt,
				Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 0 ||
				!strings.Contains(stdout.String(), "already converged") {
				t.Fatalf("no-op %s: code=%d stdout=%s stderr=%s",
					test.name, code, stdout.String(), stderr.String())
			}
			if len(prompt.Requests) != 0 {
				t.Fatalf("no-op %s prompted: %#v", test.name, prompt.Requests)
			}
			manifestAfter, err := os.ReadFile(configsync.ManifestPath(configHome))
			if err != nil || !bytes.Equal(manifestAfter, manifestBefore) {
				t.Fatalf("no-op %s rewrote manifest: equal=%v err=%v",
					test.name, bytes.Equal(manifestAfter, manifestBefore), err)
			}
			if head := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD")); head != checkoutBefore {
				t.Fatalf("no-op %s changed checkout: before=%s after=%s",
					test.name, checkoutBefore, head)
			}
			if head := strings.TrimSpace(configSourceGitOutput(t, remote, "rev-parse", "HEAD")); head != remoteBefore {
				t.Fatalf("no-op %s changed upstream: before=%s after=%s",
					test.name, remoteBefore, head)
			}
			if after := snapshotConfigCheckout(t, checkout); !reflect.DeepEqual(after, checkoutStateBefore) {
				t.Fatalf("no-op %s changed registered checkout:\nbefore=%#v\nafter=%#v",
					test.name, checkoutStateBefore, after)
			}
		})
	}
}

func TestConfigSyncNoOpPreflightDoesNotRefreshRegisteredIndex(t *testing.T) {
	for _, test := range []struct {
		name             string
		arguments        func(remote, checkout string) []string
		clonesRegistered bool
	}{
		{
			name: "plain sync",
			arguments: func(_, _ string) []string {
				return []string{"config", "sync"}
			},
		},
		{
			name: "connect",
			arguments: func(remote, checkout string) []string {
				return []string{
					"config", "sync", "connect", remote,
					"--host-id", "owner-a", "--checkout", checkout,
				}
			},
		},
		{
			name:             "pull",
			clonesRegistered: true,
			arguments: func(_, _ string) []string {
				return []string{"config", "sync", "pull"}
			},
		},
		{
			name:             "push",
			clonesRegistered: true,
			arguments: func(_, _ string) []string {
				return []string{"config", "sync", "push", "-m", "No changes"}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GIT_OPTIONAL_LOCKS", "1")
			fixture := newFixture(t, withCheckoutConfig())
			root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
			remote, _ := configBareSourceRepository(
				t, "owner-a", "DEV_UID='2297'\n",
			)
			environment = append(environment,
				"GIT_AUTHOR_NAME=Subyard Test",
				"GIT_AUTHOR_EMAIL=test@invalid",
				"GIT_COMMITTER_NAME=Subyard Test",
				"GIT_COMMITTER_EMAIL=test@invalid",
				"GIT_OPTIONAL_LOCKS=1",
			)
			checkout := filepath.Join(home, ".local", "share", "subyard-config")
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{
				RepositoryRoot: root, Program: "yard",
				Arguments: []string{
					"config", "sync", "connect", remote,
					"--host-id", "owner-a", "--yes",
				},
				Environment: environment, WorkingDir: root,
				Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("connect: code=%d stdout=%s stderr=%s",
					code, stdout.String(), stderr.String())
			}
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			fakeBin := testkit.TempDir(t)
			gitLog := filepath.Join(fakeBin, "registered-checkout-git.log")
			writeConfigCommandFile(t, filepath.Join(fakeBin, "git"), `#!/bin/sh
set -eu
for argument do
	if [ "$argument" = "$SUBYARD_TEST_REGISTERED_CHECKOUT" ]; then
		printf '%s\t%s\n' "${GIT_OPTIONAL_LOCKS-unset}" "$*" >>"$SUBYARD_TEST_GIT_INSPECT_LOG"
		break
	fi
done
exec "$SUBYARD_TEST_REAL_GIT" "$@"
`, 0o700)
			pathEnv := fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")
			for key, value := range map[string]string{
				"PATH":                             pathEnv,
				"SUBYARD_TEST_REAL_GIT":            realGit,
				"SUBYARD_TEST_REGISTERED_CHECKOUT": checkout,
				"SUBYARD_TEST_GIT_INSPECT_LOG":     gitLog,
			} {
				t.Setenv(key, value)
				environment = append(environment, key+"="+value)
			}

			tracked := filepath.Join(checkout, "subyard-config.json")
			staleTime := time.Unix(978307200, 0)
			if err := os.Chtimes(tracked, staleTime, staleTime); err != nil {
				t.Fatal(err)
			}
			before := snapshotConfigCheckoutRaw(t, checkout)
			registrationBefore, err := os.ReadFile(configsync.SourceRecordPath(configHome))
			if err != nil {
				t.Fatal(err)
			}
			manifestBefore, err := os.ReadFile(configsync.ManifestPath(configHome))
			if err != nil {
				t.Fatal(err)
			}
			liveBefore, err := os.ReadFile(filepath.Join(configHome, "config.env"))
			if err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, gitLog, nil, 0o600)

			prompt := &testkit.Prompt{}
			stdout.Reset()
			stderr.Reset()
			program = fixture.New(Options{
				RepositoryRoot: root, Program: "yard",
				Arguments:   test.arguments(remote, checkout),
				Environment: environment, WorkingDir: root, Prompt: prompt,
				Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 0 {
				t.Fatalf("no-op %s: code=%d stdout=%s stderr=%s",
					test.name, code, stdout.String(), stderr.String())
			}
			if len(prompt.Requests) != 0 {
				t.Fatalf("no-op %s prompted: %#v", test.name, prompt.Requests)
			}
			gitLogBytes, err := os.ReadFile(gitLog)
			if err != nil {
				t.Fatalf("read registered-checkout Git log for %s: %v", test.name, err)
			}
			sawRegisteredClone := false
			for _, line := range strings.Split(strings.TrimSpace(string(gitLogBytes)), "\n") {
				if !strings.HasPrefix(line, "0\t") {
					t.Fatalf("no-op %s ran registered-checkout Git without GIT_OPTIONAL_LOCKS=0: %q",
						test.name, line)
				}
				if strings.Contains(line, "\tclone --quiet -- ") {
					sawRegisteredClone = true
				}
			}
			if test.clonesRegistered && !sawRegisteredClone {
				t.Fatalf("no-op %s did not audit the registered checkout as a clone source:\n%s",
					test.name, gitLogBytes)
			}
			if after := snapshotConfigCheckoutRaw(t, checkout); !reflect.DeepEqual(after, before) {
				t.Fatalf("no-op %s changed registered checkout:\nbefore=%#v\nafter=%#v",
					test.name, before, after)
			}
			for path, expected := range map[string][]byte{
				configsync.SourceRecordPath(configHome): registrationBefore,
				configsync.ManifestPath(configHome):     manifestBefore,
				filepath.Join(configHome, "config.env"): liveBefore,
			} {
				actual, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(actual, expected) {
					t.Fatalf("no-op %s changed %s: equal=%v err=%v",
						test.name, path, bytes.Equal(actual, expected), err)
				}
			}
		})
	}
}

func TestConfigGitCandidateDeadlineOwnership(t *testing.T) {
	testkit.UseHostTempDir(t)
	for _, test := range []struct {
		name, delayedCommand string
		budget               time.Duration
		cancelCaller         bool
		wantCode             int
	}{
		{name: "foreground", delayedCommand: "fetch", budget: 60 * time.Second},
		{name: "caller cancellation", delayedCommand: "fetch", cancelCaller: true, wantCode: 1},
		{name: "bounded status preparation", delayedCommand: "clone", budget: 30 * time.Second, wantCode: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Fixture repositories and isolated candidates must stay outside the workspace.

			f := newConfigGitAuthoringFixture(t)
			checkout := filepath.Join(f.home, ".local", "share", "subyard-config")
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := testkit.TempDir(t)
			candidateRoot := testkit.TempDir(t)
			fifo := filepath.Join(bin, "delay")
			commandLog := filepath.Join(bin, "commands")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			// A shell builtin waits without a descendant retaining Git's output pipes
			// after CommandContext kills the wrapper on caller cancellation.
			writeConfigCommandFile(t, filepath.Join(bin, "git"), `#!/bin/bash
set -eu
if { [[ "$1" = clone && "$SUBYARD_TEST_DELAY_COMMAND" = clone ]] ||
     [[ "$1" = -C && "$2" = *".subyard-config-git-candidate-"* && "$3" = "$SUBYARD_TEST_DELAY_COMMAND" ]]; }; then
    exec 3<>"$SUBYARD_TEST_DELAY_FIFO"
    printf '%s\n' "$*" >>"$SUBYARD_TEST_DELAY_LOG"
    read -r -t 16 <&3 || :
fi
exec "$SUBYARD_TEST_REAL_GIT" "$@"
`, 0o700)
			for key, value := range map[string]string{
				"PATH":                       bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"TMPDIR":                     candidateRoot,
				"SUBYARD_TEST_REAL_GIT":      realGit,
				"SUBYARD_TEST_DELAY_COMMAND": test.delayedCommand,
				"SUBYARD_TEST_DELAY_LOG":     commandLog,
				"SUBYARD_TEST_DELAY_FIFO":    fifo,
			} {
				t.Setenv(key, value)
				f.environment = append(f.environment, key+"="+value)
			}
			before := snapshotConfigCheckoutRaw(t, checkout)
			remoteBefore := configSourceGitOutput(t, f.remote, "for-each-ref", "--format=%(refname):%(objectname)")
			protected := map[string]configCheckoutPathSnapshot{}
			for _, path := range []string{configsync.SourceRecordPath(f.configHome), configsync.ManifestPath(f.configHome), filepath.Join(f.configHome, "config.env"), filepath.Join(f.configHome, config.GitSettingsRelativePath, "config.env")} {
				content, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				protected[path] = configCheckoutPathSnapshot{mode: info.Mode(), content: string(content)}
			}
			arguments := []string{"config", "sync", "push", "--yes"}
			if test.delayedCommand == "clone" {
				arguments = []string{"config", "sync", "status"}
			}
			f.stdout.Reset()
			f.stderr.Reset()
			program := mustNew(t, Options{RepositoryRoot: f.root, Program: "yard", Arguments: arguments,
				Environment: f.environment, WorkingDir: f.root, Stdout: &f.stdout, Stderr: &f.stderr})
			started := time.Now()
			var code int
			if test.cancelCaller {
				// Stream the fetch marker so cancellation happens after the local clone.
				if err := syscall.Mkfifo(commandLog, 0o600); err != nil {
					t.Fatal(err)
				}
				ready, err := os.OpenFile(commandLog, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan int, 1)
				go func() {
					code := program.Run(ctx)
					// Unblock the reader if the CLI returned before reaching the fetch.
					_ = ready.Close()
					result <- code
				}()
				var marker [1]byte
				_, err = io.ReadFull(ready, marker[:])
				cancel()
				code = <-result
				if err != nil {
					t.Errorf("candidate fetch did not start: %v", err)
				}
				if !strings.Contains(f.stderr.String(), "fetch isolated Git candidate: signal: killed") {
					t.Error("caller cancellation did not stop the candidate fetch")
				}
			} else {
				ctx, cancel := context.WithTimeout(t.Context(), test.budget)
				defer cancel()
				code = program.Run(ctx)
			}
			elapsed := time.Since(started)
			t.Logf("code=%d elapsed=%s stdout=%s stderr=%s", code, elapsed, f.stdout.String(), f.stderr.String())
			if code != test.wantCode {
				t.Errorf("exit=%d want=%d", code, test.wantCode)
			}
			if test.name == "foreground" && elapsed < 16*time.Second {
				t.Error("foreground did not wait for the delayed real Git fetch")
			}
			limit := 18 * time.Second
			if test.name == "foreground" {
				limit = 36 * time.Second
			}
			if !test.cancelCaller && elapsed > limit {
				t.Errorf("operation exceeded deadline allowance: %s > %s", elapsed, limit)
			}
			if test.delayedCommand == "clone" && elapsed < 15*time.Second {
				t.Error("status failed before its refresh budget elapsed")
			}
			if test.delayedCommand == "clone" && !strings.Contains(f.stdout.String(), "fetch: failed") {
				t.Error("status did not report its bounded refresh failure")
			}
			if !test.cancelCaller {
				if log, err := os.ReadFile(commandLog); err != nil || len(log) == 0 {
					t.Errorf("delayed Git command did not run: %v", err)
				}
			}
			if after := snapshotConfigCheckoutRaw(t, checkout); !reflect.DeepEqual(before, after) {
				t.Error("candidate operation changed the registered checkout")
			}
			if after := configSourceGitOutput(t, f.remote, "for-each-ref", "--format=%(refname):%(objectname)"); after != remoteBefore {
				t.Error("candidate operation changed remote refs")
			}
			for path, expected := range protected {
				content, readErr := os.ReadFile(path)
				info, statErr := os.Stat(path)
				if readErr != nil || statErr != nil || string(content) != expected.content || info.Mode() != expected.mode {
					t.Errorf("candidate operation changed protected file %s", path)
				}
			}
			if entries, err := os.ReadDir(candidateRoot); err != nil || len(entries) != 0 {
				t.Errorf("candidate cleanup left entries: %v, %v", entries, err)
			}
		})
	}
}

func TestConfigSyncOnlineStatusFetchesWithoutMutatingRegisteredCheckout(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	remote, publisher := configBareSourceRepository(
		t, "owner-a", "DEV_UID=2297\n",
	)
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments: []string{
			"config", "sync", "connect", remote,
			"--host-id", "owner-a", "--yes",
		},
		Environment: environment, WorkingDir: root,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}

	writeConfigCommandFile(t,
		filepath.Join(publisher, "hosts", "owner-a", "config.env"),
		"DEV_UID=2298\n")
	commitConfigSource(t, publisher, "remote status update")
	runConfigSyncGit(t, publisher, "push", "-q")

	before := snapshotConfigCheckoutRaw(t, checkout)
	registrationBefore, err := os.ReadFile(configsync.SourceRecordPath(configHome))
	if err != nil {
		t.Fatal(err)
	}
	manifestBefore, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil {
		t.Fatal(err)
	}
	liveBefore, err := os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil {
		t.Fatal(err)
	}

	prompt := &testkit.Prompt{}
	stdout.Reset()
	stderr.Reset()
	program = fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "sync", "status"},
		Environment: environment, WorkingDir: root, Prompt: prompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 1 ||
		!strings.Contains(stdout.String(), "fetch: fresh") ||
		!strings.Contains(stdout.String(), "relation: behind 1") {
		t.Fatalf("online status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(prompt.Requests) != 0 {
		t.Fatalf("online status prompted: %#v", prompt.Requests)
	}
	if after := snapshotConfigCheckoutRaw(t, checkout); !reflect.DeepEqual(after, before) {
		t.Fatalf("online status changed registered checkout:\nbefore=%#v\nafter=%#v",
			before, after)
	}
	for path, expected := range map[string][]byte{
		configsync.SourceRecordPath(configHome): registrationBefore,
		configsync.ManifestPath(configHome):     manifestBefore,
		filepath.Join(configHome, "config.env"): liveBefore,
	} {
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(actual, expected) {
			t.Fatalf("online status changed %s: equal=%v err=%v",
				path, bytes.Equal(actual, expected), err)
		}
	}
}

func TestConfigReadsRefuseExpansionsInUserLayers(t *testing.T) {
	for _, relative := range []string{
		"overrides/shared/config.env", "config.env", "yards/neighbor/config.env", "yards/neighbor.env",
		".sync/settings/overrides/shared/config.env", ".sync/settings/config.env", ".sync/settings/yards/neighbor/config.env",
	} {
		t.Run(relative, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, home, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			path := filepath.Join(home, relative)
			const original = "# existing configuration\nGIT_USER_EMAIL=\"${GIT_USER_NAME:=original}@example.invalid\"\n"
			writeConfigCommandFile(t, path, original)
			if !strings.Contains(relative, "yards/") {
				writeConfigCommandFile(t, filepath.Join(home, "yards/neighbor/config.env"), "# selected yard\n")
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"config", "show", "GIT_USER_EMAIL"},
				{"config", "set", "GIT_USER_NAME", "Jane", "--scope", "yard", "--yes"},
				{"config", "set", "GIT_USER_NAME", "Jane", "SSH_PORT", "BAD_PORT_MARKER", "--scope", "yard", "--yes"},
			} {
				var output bytes.Buffer
				code := runAliasRepairFixture(t, Options{RepositoryRoot: root, Environment: environment,
					Arguments: append([]string{"-Y", "neighbor"}, args...), Stdout: io.Discard, Stderr: &output})
				if code != 2 || !strings.Contains(output.String(), relative+":2: GIT_USER_EMAIL") ||
					!strings.Contains(output.String(), "Replace the parameter expansion or setting reference with its value") ||
					strings.Contains(output.String(), "original") {
					t.Fatalf("%v: exit=%d output=%s", args, code, &output)
				}
				if slices.Contains(args, "BAD_PORT_MARKER") &&
					(!strings.Contains(output.String(), "SSH_PORT (scalar settings): invalid port value") ||
						strings.Contains(output.String(), "BAD_PORT_MARKER")) {
					t.Fatalf("batch diagnostics lost the invalid argument or exposed its value: %s", &output)
				}
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) || string(mustReadConfigFixture(t, path)) != original {
				t.Fatal("refused read or write changed the settings file")
			}
		})
	}
}

func TestConfigHostAuthoringCollectsIndependentSourceRefusals(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	host := filepath.Join(home, "config.env")
	neighbor := filepath.Join(home, "yards/neighbor/config.env")
	const hostContent = "GIT_USER_EMAIL=$INVALID_HOST_REFERENCE\nDEV_SUDO=invalid\n"
	const yardContent = "GIT_USER_NAME=$INVALID_YARD_REFERENCE\n"
	writeConfigCommandFile(t, host, hostContent)
	writeConfigCommandFile(t, neighbor, yardContent)
	for _, invocation := range []struct {
		args []string
		code int
		want []string
	}{
		{[]string{"config", "validate"}, 1, []string{"config.env:1: GIT_USER_EMAIL", "config.env:2: DEV_SUDO"}},
		{[]string{"config", "set", "GIT_USER_NAME", "Jane", "--scope", "host", "--yes"}, 2, []string{"config.env:1: GIT_USER_EMAIL", "config.env:2: DEV_SUDO", "yards/neighbor/config.env:1: GIT_USER_NAME"}},
		{[]string{"config", "set", "SSH_PORT", "--scope", "host", "--yes"}, 2, []string{"config.env:1: GIT_USER_EMAIL", "config.env:2: DEV_SUDO", "expects SETTING VALUE pairs"}},
		{[]string{"config", "set", "SSH_PORT", "2298", "--scope", "host", "--scope", "yard", "--yes"}, 2, []string{"config.env:1: GIT_USER_EMAIL", "config.env:2: DEV_SUDO", "--scope may be specified only once"}},
		{[]string{"config", "import", "SSH_PORT", "input", "--scope", "host", "--yes"}, 2, []string{"config.env:1: GIT_USER_EMAIL", "config.env:2: DEV_SUDO", "yards/neighbor/config.env:1: GIT_USER_NAME", "config import: configuration: SSH_PORT (scalar settings): setting is local-only"}},
	} {
		var output bytes.Buffer
		code := runAliasRepairFixture(t, Options{RepositoryRoot: root, Environment: environment, Arguments: invocation.args, Stdout: &output, Stderr: &output})
		if code != invocation.code {
			t.Fatalf("%v: exit=%d %s", invocation.args, code, &output)
		}
		for _, want := range invocation.want {
			if !strings.Contains(output.String(), want) {
				t.Fatalf("%v: missing %q in %s", invocation.args, want, &output)
			}
		}
	}
	if string(mustReadConfigFixture(t, host)) != hostContent || string(mustReadConfigFixture(t, neighbor)) != yardContent {
		t.Fatal("refused edit changed settings")
	}
}

// Argument refusals keep the command diagnostic when the selected yard load fails.
func TestConfigAuthoringReportsArgumentRefusalsBesideYardLoadRefusal(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	yardFile := filepath.Join(home, "yards/default/config.env")
	const yardContent = "GIT_USER_NAME=$INVALID_YARD_REFERENCE\n"
	writeConfigCommandFile(t, yardFile, yardContent)
	const sourceNext = "yard: Next: correct the named configuration source, then run config validate"
	for _, invocation := range []struct {
		args          []string
		refusal, next string
	}{
		{[]string{"config", "set", "SSH_PORT", "--scope", "yard", "--yes"}, "config set: expects SETTING VALUE pairs", ""},
		{[]string{"config", "set", "SSH_PORT", "2200", "--scope", "yard", "--scope", "yard", "--yes"}, "config set: --scope may be specified only once", ""},
		{[]string{"config", "import", "SSH_PORT", "input", "--scope", "yard", "--yes"},
			"config import: configuration: SSH_PORT (scalar settings): setting is local-only and cannot be imported from versioned configuration",
			"yard: Next: use a supported value for the named setting"},
	} {
		var output bytes.Buffer
		code := runAliasRepairFixture(t, Options{RepositoryRoot: root, Environment: environment, Arguments: invocation.args, Stdout: &output, Stderr: &output})
		lines := strings.Split(strings.TrimSpace(output.String()), "\n")
		want := []string{"yard: " + invocation.refusal}
		if invocation.next != "" {
			want = append(want, invocation.next)
		}
		want = append(want, "yard: yard default, config inspection: yards/default/config.env:1: GIT_USER_NAME (local scalar settings): "+
			"settings files accept only literal values. Replace the parameter expansion or setting reference with its value", sourceNext)
		if code != 2 || !slices.Equal(lines, want) {
			t.Fatalf("%v: exit=%d\n%s\nwant:\n%s", invocation.args, code, &output, strings.Join(want, "\n"))
		}
	}
	if string(mustReadConfigFixture(t, yardFile)) != yardContent {
		t.Fatal("refused edit changed settings")
	}
}

func TestConfigSetPreservesFlatYardRegistration(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	source, home, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	root := source
	flat := filepath.Join(home, "yards/neighbor.env")
	overlay := filepath.Join(root, "private/yards/neighbor.env")
	const ignored = "SSH_PORT=2399\nGIT_USER_EMAIL=$IGNORED_CHECKOUT_SETTING\n"
	writeConfigCommandFile(t, overlay, ignored)
	const prefix = "# existing registration\r\nSSH_PORT=2298\r\n"
	writeConfigCommandFile(t, flat, prefix+"GIT_USER_NAME=Jane\r\n", 0o640)
	run := func(args ...string) {
		t.Helper()
		var output bytes.Buffer
		if code := runAliasRepairFixture(t, Options{RepositoryRoot: root, Environment: environment,
			Arguments: append([]string{"-Y", "neighbor", "config", "set", "--scope", "yard", "--local", "--yes"}, args...),
			Stdout:    io.Discard, Stderr: &output}); code != 0 {
			t.Fatalf("exit=%d %s", code, &output)
		}
	}
	run("GIT_USER_NAME", "O'Connor")
	if got := string(mustReadConfigFixture(t, flat)); got != prefix+"GIT_USER_NAME='O'\\''Connor'\r\n" {
		t.Fatalf("single edit changed unrelated records: %q", got)
	}
	run("GIT_USER_NAME", "O'Connor", "GIT_USER_EMAIL", "new@example.invalid")
	if got := string(mustReadConfigFixture(t, flat)); got != prefix+"GIT_USER_NAME='O'\\''Connor'\r\nGIT_USER_EMAIL='new@example.invalid'\r\n" {
		t.Fatalf("batch changed unrelated records: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(home, "yards/neighbor/config.env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested registration shadows the flat one: %v", err)
	}
	if content := string(mustReadConfigFixture(t, overlay)); content != ignored {
		t.Fatalf("yard edit changed checkout overlay: %q", content)
	}
	loaded := loadConfigCommandContext(t, root, environment, "neighbor")
	if loaded.Context.SSHPort != 2298 || loaded.Environment["GIT_USER_NAME"] != "O'Connor" {
		t.Fatal("flat registration lost its effective settings")
	}
}

func TestConfigSetAndSyncPushCommitPersistentHostSettings(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	remote, publisher := configBareSourceRepository(
		t, "owner-a", "DEV_UID=2297\nDEV_SUDO=yes\n",
	)
	environment = append(environment,
		"GIT_AUTHOR_NAME=Subyard Test",
		"GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=Subyard Test",
		"GIT_COMMITTER_EMAIL=test@invalid",
	)
	var stdout, stderr bytes.Buffer
	run := func(arguments ...string) int {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		program := fixture.New(Options{
			RepositoryRoot: root, Program: "yard",
			Arguments: arguments, Environment: environment, WorkingDir: root,
			Stdout: &stdout, Stderr: &stderr,
		})
		return program.Run(context.Background())
	}
	if code := run(
		"config", "sync", "connect", remote,
		"--host-id", "owner-a", "--yes",
	); code != 0 {
		t.Fatalf("connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if code := run(
		"config", "set", "DEV_UID", "2298", "--scope", "host", "--yes",
	); code != 0 {
		t.Fatalf("config set: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if code := run(
		"config", "set", "E2E_VM_CPU", "3", "--scope", "shared", "--yes",
	); code != 0 {
		t.Fatalf("config set shared: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	checkout := filepath.Join(home, ".local", "share", "subyard-config")
	checkoutBeforeDecline := strings.TrimSpace(configSourceGitOutput(
		t, checkout, "rev-parse", "HEAD",
	))
	remoteBeforeDecline := strings.TrimSpace(configSourceGitOutput(
		t, remote, "rev-parse", "HEAD",
	))
	manifestBeforeDecline, err := os.ReadFile(configsync.ManifestPath(configHome))
	if err != nil {
		t.Fatal(err)
	}
	checkoutStateBeforeDecline := snapshotConfigCheckout(t, checkout)
	declinePrompt := &testkit.Prompt{Answers: []bool{false}}
	stdout.Reset()
	stderr.Reset()
	declineProgram := fixture.New(Options{
		RepositoryRoot: root, Program: "yard",
		Arguments:   []string{"config", "set", "DEV_UID", "2298", "--scope", "host", "--git"},
		Environment: environment, WorkingDir: root, Prompt: declinePrompt,
		Stdout: &stdout, Stderr: &stderr,
	})
	if code := declineProgram.Run(context.Background()); code != 1 ||
		!strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("declined push: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if len(declinePrompt.Requests) != 1 ||
		declinePrompt.Requests[0].Summary != "Push versioned configuration" ||
		declinePrompt.Requests[0].Default != domain.ConfirmationDefaultYes {
		t.Fatalf("declined push requests=%#v", declinePrompt.Requests)
	}
	if head := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD")); head != checkoutBeforeDecline {
		t.Fatalf("declined push advanced checkout: before=%s after=%s",
			checkoutBeforeDecline, head)
	}
	if after := snapshotConfigCheckout(t, checkout); !reflect.DeepEqual(after, checkoutStateBeforeDecline) {
		t.Fatalf("declined push changed registered checkout:\nbefore=%#v\nafter=%#v",
			checkoutStateBeforeDecline, after)
	}
	if head := strings.TrimSpace(configSourceGitOutput(t, remote, "rev-parse", "HEAD")); head != remoteBeforeDecline {
		t.Fatalf("declined push advanced upstream: before=%s after=%s",
			remoteBeforeDecline, head)
	}
	if manifestAfterDecline, err := os.ReadFile(configsync.ManifestPath(configHome)); err != nil ||
		!bytes.Equal(manifestAfterDecline, manifestBeforeDecline) {
		t.Fatalf("declined push applied preview: equal=%v err=%v",
			bytes.Equal(manifestAfterDecline, manifestBeforeDecline), err)
	}
	writeConfigCommandFile(t,
		filepath.Join(configHome, "projects", "must-not-export"), "runtime\n")
	writeConfigCommandFile(t,
		filepath.Join(configHome, "secrets", "must-not-export"), "credential\n")
	if code := run(
		"config", "set", "DEV_UID", "2298", "--scope", "host", "--git", "--yes",
	); code != 0 {
		t.Fatalf("config push: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	versioned := configSourceGitOutput(
		t, remote, "show", "HEAD:hosts/owner-a/config.env",
	)
	if strings.TrimSpace(versioned) != "DEV_UID='2298'\nDEV_SUDO=yes" {
		t.Fatalf("pushed host config = %q", versioned)
	}
	name, email := "O'Connor $HOME \\ \" #", "new@example.invalid"
	if code := run("config", "set", "GIT_USER_NAME", name, "GIT_USER_EMAIL", email, "--scope", "host", "--git", "--yes"); code != 0 {
		t.Fatalf("multi-pair set: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	versioned = configSourceGitOutput(t, remote, "show", "HEAD:hosts/owner-a/config.env")
	assignments, err := config.ParsePersistentAssignments("config.env", []byte(versioned))
	values := make(map[string]string, len(assignments))
	for _, assignment := range assignments {
		values[assignment.Name] = assignment.Value
	}
	if err != nil || values["GIT_USER_NAME"] != name || values["GIT_USER_EMAIL"] != email || values["DEV_UID"] != "2298" {
		t.Fatalf("multi-pair set persisted %q, %v", values, err)
	}
	treeBeforeShared := configSourceGitOutput(t, remote, "ls-tree", "-r", "--name-only", "HEAD")
	if strings.Contains(treeBeforeShared, "shared/config.env") {
		t.Fatalf("selected host write exported shared local settings: %s", treeBeforeShared)
	}
	if code := run("config", "set", "E2E_VM_CPU", "3", "--scope", "shared", "--git", "--yes"); code != 0 {
		t.Fatalf("selected shared write: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	shared := configSourceGitOutput(t, remote, "show", "HEAD:shared/config.env")
	if strings.TrimSpace(shared) != "E2E_VM_CPU='3'" {
		t.Fatalf("pushed shared config = %q", shared)
	}
	tree := configSourceGitOutput(t, remote, "ls-tree", "-r", "--name-only", "HEAD")
	if strings.Contains(tree, "must-not-export") ||
		strings.Contains(tree, "projects/") || strings.Contains(tree, "secrets/") {
		t.Fatalf("push exported runtime or secret paths:\n%s", tree)
	}
	status := strings.TrimSpace(configSourceGitOutput(
		t, checkout, "status", "--short",
	))
	if status != "" {
		t.Fatalf("push left dirty checkout: %s", status)
	}
	if code := run("config", "sync", "status", "--offline"); code != 0 {
		t.Fatalf("post-push status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	// A clean working tree can still have another owner's unpublished commit.
	pending := filepath.Join(checkout, "hosts/owner-b/config.env")
	const pendingContent = "GIT_USER_NAME='Owner B'\n"
	writeConfigCommandFile(t, pending, pendingContent)
	if code := run("config", "set", "GIT_USER_NAME", "Jane", "--scope", "shared", "--git", "--yes"); code == 0 || !strings.Contains(stderr.String(), "checkout is dirty") {
		t.Fatalf("accepted unpublished file: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if got := string(mustReadConfigFixture(t, pending)); got != pendingContent {
		t.Fatalf("unpublished file changed: %q", got)
	}
	runConfigSyncGit(t, checkout, "add", "--", "hosts/owner-b/config.env")
	runConfigSyncGit(t, checkout, "-c", "user.name=Subyard Test", "-c", "user.email=test@invalid", "commit", "-m", "Save unrelated owner settings")
	localBefore := snapshotConfigCheckout(t, checkout)
	upstreamBefore := configSourceGitOutput(t, remote, "rev-parse", "HEAD")
	cacheBefore := mustReadConfigFixture(t, configsync.ManifestPath(configHome))
	for _, edit := range [][]string{
		{"config", "set", "GIT_USER_NAME", "Jane", "--scope", "shared", "--git", "--yes"},
		{"config", "unset", "E2E_VM_CPU", "--scope", "shared", "--git", "--yes"},
	} {
		if code := run(edit...); code == 0 || !strings.Contains(stderr.String(), "checkout contains unpublished commits") {
			t.Fatalf("accepted unpublished commit: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
		}
		if upstream := configSourceGitOutput(t, remote, "rev-parse", "HEAD"); upstream != upstreamBefore ||
			!reflect.DeepEqual(snapshotConfigCheckout(t, checkout), localBefore) ||
			!bytes.Equal(mustReadConfigFixture(t, configsync.ManifestPath(configHome)), cacheBefore) {
			t.Fatal("refused edit changed the checkout, upstream or cache")
		}
	}
	runConfigSyncGit(t, publisher, "pull", "-q", "--ff-only")
	writeConfigCommandFile(t, filepath.Join(publisher, "shared/config.env"), "GIT_USER_NAME='Upstream'\n")
	commitConfigSource(t, publisher, "Advance upstream independently")
	runConfigSyncGit(t, publisher, "push", "-q")
	upstreamBefore = configSourceGitOutput(t, remote, "rev-parse", "HEAD")
	if code := run("config", "set", "GIT_USER_NAME", "Jane", "--scope", "shared", "--git", "--yes"); code != 1 ||
		!strings.Contains(stderr.String(), "upstream is diverged") ||
		!strings.Contains(stderr.String(), "reconcile the branch with git") ||
		strings.Contains(stderr.String(), "config sync pull") {
		t.Fatalf("diverged checkout: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if configSourceGitOutput(t, remote, "rev-parse", "HEAD") != upstreamBefore ||
		!reflect.DeepEqual(snapshotConfigCheckout(t, checkout), localBefore) ||
		!bytes.Equal(mustReadConfigFixture(t, configsync.ManifestPath(configHome)), cacheBefore) {
		t.Fatal("diverged refusal changed the checkout, upstream or cache")
	}
	gone := remote + ".temporarily-unavailable"
	if err := os.Rename(remote, gone); err != nil {
		t.Fatal(err)
	}
	if code := run("config", "sync", "status"); code != 1 ||
		!strings.Contains(stdout.String(), "fetch: failed") ||
		!strings.Contains(stdout.String(), "head:") {
		t.Fatalf("fetch failure status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if err := os.Rename(gone, remote); err != nil {
		t.Fatal(err)
	}
	runConfigSyncGit(t, checkout, "remote", "set-url", "origin",
		filepath.Join(testkit.TempDir(t), "changed.git"))
	if code := run("config", "sync", "status", "--offline"); code != 1 ||
		!strings.Contains(stdout.String(), "remote identity changed") {
		t.Fatalf("changed origin status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
}

func TestConfigGitStatusParsingAndURLRedaction(t *testing.T) {
	state := configGitState{}
	parseConfigGitPorcelain(&state, []byte(
		"M  hosts/owner/config.env\x00"+
			" M shared/config.env\x00"+
			"?? scratch\x00"+
			"UU hosts/owner/conflict\x00",
	))
	if state.Worktree != "conflicted" || state.Staged != 2 ||
		state.Unstaged != 2 || state.Untracked != 1 || state.Conflicts != 1 {
		t.Fatalf("parsed Git state: %#v", state)
	}
	for input, expected := range map[string]string{
		"https://user:secret@example.invalid/private.git?token=secret#fragment": "https://example.invalid/private.git",
		"ssh://git@example.invalid/private.git":                                 "ssh://git@example.invalid/private.git",
		"git@example.invalid:private/config.git":                                "git@example.invalid:private/config.git",
	} {
		if actual := sanitizeConfigGitURL(input); actual != expected {
			t.Fatalf("sanitize %q = %q, want %q", input, actual, expected)
		}
	}
}

func TestConfigSyncPushRejectsConcurrentRemoteAdvanceWithoutForce(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	remote, publisher := configBareSourceRepository(
		t, "owner-a", "DEV_UID=2301\n",
	)
	environment = append(environment,
		"GIT_AUTHOR_NAME=Subyard Test",
		"GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=Subyard Test",
		"GIT_COMMITTER_EMAIL=test@invalid",
	)
	run := func(options Options) int {
		t.Helper()
		options.RepositoryRoot = root
		options.Program = "yard"
		options.Environment = environment
		options.WorkingDir = root
		program, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		return program.Run(context.Background())
	}
	var stdout, stderr bytes.Buffer
	if code := run(Options{
		Arguments: []string{
			"config", "sync", "connect", remote,
			"--host-id", "owner-a", "--yes",
		},
		Stdout: &stdout, Stderr: &stderr,
	}); code != 0 {
		t.Fatalf("connect: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(Options{
		Arguments: []string{
			"config", "set", "DEV_UID", "2302", "--scope", "host", "--yes",
		},
		Stdout: &stdout, Stderr: &stderr,
	}); code != 0 {
		t.Fatalf("set: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	record, exists, err := configsync.ReadSourceRecord(configHome)
	if err != nil || !exists {
		t.Fatalf("read source record: record=%#v exists=%v err=%v", record, exists, err)
	}
	checkout := record.Checkout
	beforePush := snapshotConfigCheckout(t, checkout)
	prompt := &callbackPrompt{callback: func() {
		writeConfigCommandFile(t,
			filepath.Join(publisher, "shared", "config.env"),
			"YARD_IMAGE=images:debian/13\n")
		commitConfigSource(t, publisher, "concurrent remote change")
		runConfigSyncGit(t, publisher, "push", "-q")
	}}
	stdout.Reset()
	stderr.Reset()
	if code := run(Options{
		Arguments: []string{
			"config", "set", "DEV_UID", "2302", "--scope", "host", "--git",
		},
		Prompt: prompt, Stdout: &stdout, Stderr: &stderr,
	}); code != 1 ||
		!strings.Contains(stderr.String(), "upstream changed after preview") {
		t.Fatalf("concurrent push: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
	afterPush := snapshotConfigCheckout(t, checkout)
	if afterPush.head != beforePush.head || afterPush.index != beforePush.index ||
		afterPush.status != beforePush.status {
		t.Fatalf("stale push changed registered checkout before rejection:\nbefore=%#v\nafter=%#v",
			beforePush, afterPush)
	}
	if len(prompt.requests) != 1 ||
		prompt.requests[0].Summary != "Push versioned configuration" ||
		prompt.requests[0].Default != domain.ConfirmationDefaultYes ||
		!strings.Contains(strings.Join(prompt.requests[0].Consequences, "\n"),
			"update versioned configuration manifest metadata") ||
		!strings.Contains(strings.Join(prompt.requests[0].Consequences, "\n"),
			"DEV_UID takes effect after yard init of default; until then a running yard keeps the old value") {
		t.Fatalf("concurrent push requests=%#v", prompt.requests)
	}
	versioned := configSourceGitOutput(
		t, remote, "show", "HEAD:hosts/owner-a/config.env",
	)
	if strings.TrimSpace(versioned) != "DEV_UID=2301" {
		t.Fatalf("failed push changed remote host config: %q", versioned)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(Options{
		Arguments: []string{"config", "sync", "status"},
		Stdout:    &stdout, Stderr: &stderr,
	}); code != 1 || !strings.Contains(stdout.String(), "relation: behind 1") {
		t.Fatalf("post-rejection status: code=%d stdout=%s stderr=%s",
			code, stdout.String(), stderr.String())
	}
}

type callbackPrompt struct {
	callback func()
	requests []domain.ConfirmationRequest
}

func (prompt *callbackPrompt) Confirm(
	_ context.Context,
	request domain.ConfirmationRequest,
) (bool, error) {
	prompt.requests = append(prompt.requests, request)
	if prompt.callback != nil {
		prompt.callback()
	}
	return true, nil
}

type recordingConfigApplier struct {
	yards    []string
	consents []*ports.ConfigConsent
}

func (applier *recordingConfigApplier) ApplyConfig(_ context.Context, yard string, consent *ports.ConfigConsent) error {
	applier.yards = append(applier.yards, yard)
	applier.consents = append(applier.consents, consent)
	return nil
}

func writeConfigCommandFile(t *testing.T, path, contents string, modes ...os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	mode := os.FileMode(0o600)
	if len(modes) != 0 {
		mode = modes[0]
	}
	testkit.WriteFile(t, path, []byte(contents), mode)
}

func writeConfigAuthoringEditor(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(testkit.TempDir(t), "editor")
	writeConfigCommandFile(t, path, "#!/bin/sh\nset -eu\n"+body, 0o700)
	return path
}

func loadConfigCommandContext(t *testing.T, root string, environment []string, yard string) config.Loaded {
	t.Helper()
	values := map[string]string{}
	for _, assignment := range environment {
		name, value, _ := strings.Cut(assignment, "=")
		values[name] = value
	}
	loaded, err := config.Load(config.LoadOptions{
		RepositoryRoot: root, OperatorHome: values["SUBYARD_OPERATOR_HOME"],
		YardName: yard, Environment: values,
	})
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

func appendHashSteps(t *testing.T, fake *testkit.Incus, loaded config.Loaded) {
	t.Helper()
	appendObservationSteps(t, fake, loaded, func(asset configAsset) string {
		source := config.MaterializedAsset{Source: asset.Source, ApprovalSources: asset.ApprovalSources}
		payload, err := source.ReadContent(loaded.ProspectiveFiles.ReadAsset)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(payload))
	}, true)
}

// appendObservationSteps scripts one assessment of loaded: the structured
// observation of each owned asset, then one observation of the raw assets,
// each holding digest.
func appendObservationSteps(t *testing.T, fake *testkit.Incus, loaded config.Loaded, digest func(configAsset) string, converged bool) {
	t.Helper()
	assets, err := effectiveConfigAssets(loaded)
	if err != nil {
		t.Fatal(err)
	}
	command := []string{"python3", "-B", "-c", configmaterial.CompareWriteProgram(), "observe", "/home/" + loaded.Context.DevUser}
	tokens := map[string]string{}
	for _, asset := range assets {
		token := testkit.HashToken(digest(asset))
		if asset.OwnedFormat == "" {
			command, tokens[asset.Destination] = append(command, asset.Destination), token
			continue
		}
		fake.ExecSteps = append(fake.ExecSteps, testkit.IncusExecStep{Result: ports.InstanceExecResult{
			Stdout: []byte(fmt.Sprintf(`{"converged":%t,"fingerprint":%q,"raw":%q}`, converged, cmp.Or(digest(asset), strings.Repeat("f", 64)), token)),
		}})
	}
	if len(command) > 6 {
		observation, _ := testkit.GuestTokenObservation(command, func(destination string) string { return tokens[destination] })
		fake.ExecSteps = append(fake.ExecSteps, testkit.IncusExecStep{Result: ports.InstanceExecResult{Stdout: observation}})
	}
}

func appendMismatchedHashSteps(
	t *testing.T,
	fake *testkit.Incus,
	loaded config.Loaded,
	digit string,
) {
	t.Helper()
	appendObservationSteps(t, fake, loaded, func(configAsset) string { return strings.Repeat(digit, 64) }, false)
}

// appendUnavailableHashSteps scripts an assessment that finds no guest file.
func appendUnavailableHashSteps(
	t *testing.T,
	fake *testkit.Incus,
	loaded config.Loaded,
) {
	t.Helper()
	appendObservationSteps(t, fake, loaded, func(configAsset) string { return "" }, false)
}

func runConfigSyncGit(t *testing.T, directory string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
	}
}

func configSourceGitRepository(
	t *testing.T,
	hostID string,
	hostConfig string,
) string {
	t.Helper()
	source := filepath.Join(testkit.TempDir(t), "source")
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"),
		"{\n  \"schemaVersion\": 1\n}\n")
	writeConfigCommandFile(t,
		filepath.Join(source, "hosts", hostID, "config.env"), hostConfig)
	runConfigSyncGit(t, source, "init", "-q")
	runConfigSyncGit(t, source, "add", "-A")
	runConfigSyncGit(t, source,
		"-c", "user.name=Subyard Test", "-c", "user.email=test@invalid",
		"commit", "-q", "-m", "initial")
	return source
}

func configSharedOnlyGitRepository(t *testing.T) string {
	t.Helper()
	source := filepath.Join(testkit.TempDir(t), "source")
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"),
		"{\n  \"schemaVersion\": 1\n}\n")
	writeConfigCommandFile(t, filepath.Join(source, "shared", "config.env"),
		"YARD_IMAGE=images:debian/13\n")
	runConfigSyncGit(t, source, "init", "-q")
	commitConfigSource(t, source, "shared only")
	return source
}

func configBareSourceRepository(
	t *testing.T,
	hostID string,
	hostConfig string,
) (string, string) {
	t.Helper()
	root := testkit.TempDir(t)
	remote := filepath.Join(root, "remote.git")
	publisher := filepath.Join(root, "publisher")
	if err := os.MkdirAll(publisher, 0o700); err != nil {
		t.Fatal(err)
	}
	runConfigSyncGit(t, root, "init", "--bare", "-q", remote)
	runConfigSyncGit(t, publisher, "init", "-q", "-b", "main")
	writeConfigCommandFile(t, filepath.Join(publisher, "subyard-config.json"),
		"{\n  \"schemaVersion\": 1\n}\n")
	writeConfigCommandFile(t,
		filepath.Join(publisher, "hosts", hostID, "config.env"), hostConfig)
	runConfigSyncGit(t, publisher, "add", "-A")
	runConfigSyncGit(t, publisher,
		"-c", "user.name=Subyard Test", "-c", "user.email=test@invalid",
		"commit", "-q", "-m", "initial")
	runConfigSyncGit(t, publisher, "remote", "add", "origin", remote)
	runConfigSyncGit(t, publisher, "push", "-q", "-u", "origin", "main")
	runConfigSyncGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")
	return remote, publisher
}

func commitConfigSource(t *testing.T, source, message string) {
	t.Helper()
	runConfigSyncGit(t, source, "add", "-A")
	runConfigSyncGit(t, source,
		"-c", "user.name=Subyard Test", "-c", "user.email=test@invalid",
		"commit", "-q", "-m", message)
}

func configSourceGitOutput(
	t *testing.T,
	directory string,
	arguments ...string,
) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
	}
	return string(output)
}

type configCheckoutSnapshot struct {
	head      string
	index     string
	refs      string
	fetchHead string
	status    string
}

type configCheckoutRawSnapshot struct {
	head      string
	index     string
	refs      string
	fetchHead string
	worktree  map[string]configCheckoutPathSnapshot
}

type configCheckoutPathSnapshot struct {
	mode    os.FileMode
	content string
}

func snapshotConfigCheckoutRaw(t *testing.T, checkout string) configCheckoutRawSnapshot {
	t.Helper()
	read := func(path string) string {
		content, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return "<absent>"
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	digest := func(path string) string {
		content, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return "<absent>"
		}
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(content))
	}
	worktree := map[string]configCheckoutPathSnapshot{}
	err := filepath.Walk(checkout, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == filepath.Join(checkout, ".git") {
			return filepath.SkipDir
		}
		relative, err := filepath.Rel(checkout, path)
		if err != nil {
			return err
		}
		snapshot := configCheckoutPathSnapshot{mode: info.Mode()}
		if info.Mode()&os.ModeSymlink != 0 {
			snapshot.content, err = os.Readlink(path)
		} else if info.Mode().IsRegular() {
			var content []byte
			content, err = os.ReadFile(path)
			snapshot.content = string(content)
		}
		if err != nil {
			return err
		}
		worktree[relative] = snapshot
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return configCheckoutRawSnapshot{
		head:      read(filepath.Join(checkout, ".git", "HEAD")),
		index:     digest(filepath.Join(checkout, ".git", "index")),
		refs:      configSourceGitOutput(t, checkout, "for-each-ref", "--format=%(refname):%(objectname)"),
		fetchHead: read(filepath.Join(checkout, ".git", "FETCH_HEAD")),
		worktree:  worktree,
	}
}

func snapshotConfigCheckout(t *testing.T, checkout string) configCheckoutSnapshot {
	t.Helper()
	read := func(path string) string {
		content, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return "<absent>"
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	status := configSourceGitOutput(t, checkout, "status", "--porcelain=v1", "--untracked-files=all")
	return configCheckoutSnapshot{
		head:      read(filepath.Join(checkout, ".git", "HEAD")),
		index:     read(filepath.Join(checkout, ".git", "index")),
		refs:      configSourceGitOutput(t, checkout, "for-each-ref", "--format=%(refname):%(objectname)"),
		fetchHead: read(filepath.Join(checkout, ".git", "FETCH_HEAD")),
		status:    status,
	}
}

func seedConfigSyncRecoveryJournal(t *testing.T, configHome string) (string, string) {
	t.Helper()
	transactionID := "1-ffffffffffffffff"
	transactionRoot := filepath.Join(configHome, ".sync", "transactions", transactionID)
	if err := os.MkdirAll(transactionRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	before := []byte("DEV_UID=2291\n")
	after := []byte("DEV_UID=2999\n")
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, string(after))
	writeConfigCommandFile(t, filepath.Join(transactionRoot, "backup", "config.env"), string(before))
	transaction := configsync.TransactionPath(configHome)
	writeConfigCommandFile(t, transaction, fmt.Sprintf(`{
  "schemaVersion": 1,
  "id": %q,
  "phase": "applying",
  "planDigest": %q,
  "newManifestDigest": %q,
  "applied": 1,
  "entries": [{
    "path": "config.env",
    "action": "update",
    "existed": true,
    "beforeDigest": %q,
    "afterDigest": %q,
    "beforeMode": 384,
    "afterMode": 384
  }]
}
`, transactionID, strings.Repeat("a", 64), strings.Repeat("b", 64),
		fmt.Sprintf("%x", sha256.Sum256(before)), fmt.Sprintf("%x", sha256.Sum256(after))))
	return target, transaction
}

func TestConfigAssessmentUsesOwnedFormatForImportedSources(t *testing.T) {
	for _, test := range []struct {
		name, agent, destination, payload, formatted string
	}{
		{name: "JSON", agent: "claude", destination: ".claude/settings.json", payload: `{"permissions":{"allow":["Read"]}}`, formatted: "{\n  \"permissions\": {\"allow\": [\"Read\"]}\n}\n"},
		{name: "TOML", agent: "codex", destination: ".codex/config.toml", payload: "model = \"gpt-5\"\n", formatted: "model=\"gpt-5\"\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
			root, environment := fixture.Root, fixture.Environment
			loaded := loadConfigCommandContext(t, root, environment, "default")
			source := filepath.Join(testkit.TempDir(t), "imported-without-extension")
			writeConfigCommandFile(t, source, test.payload)
			loaded.Environment["CODING_TOOL_INTEGRATIONS"] = test.agent
			loaded.Environment["AGENT_"+test.agent+"_CONFIG"] = source
			loaded.Environment["AGENT_"+test.agent+"_CONFIG_DEST"] = test.destination
			loaded.Environment["AGENT_"+test.agent+"_RULES"] = ""
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {Status: "Running"},
			}, GuestTokens: map[string]string{}}
			program := fixture.New(Options{RepositoryRoot: root, Environment: environment, Incus: fake, Executor: fake})
			assess := func(converged bool, fingerprint string) configTargetAssessment {
				t.Helper()
				fake.ExecSteps = append(fake.ExecSteps, testkit.IncusExecStep{Result: ports.InstanceExecResult{
					Stdout: []byte(fmt.Sprintf(`{"converged":%t,"fingerprint":%q,"raw":"absent"}`, converged, strings.Repeat(fingerprint, 64))),
				}})
				result, err := program.assessConfigTarget(context.Background(), configTarget{Name: "default", Loaded: loaded}, true)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			first := assess(true, "a")
			if first.Changed || first.State != "converged" {
				t.Fatalf("owned %s reported drift: %#v", test.name, first)
			}
			request := fake.ExecCalls[0].Request
			if request.Command[0] != "python3" || request.User != 0 || len(request.Stdin) == 0 {
				t.Fatal("structured observer must read root-owned baseline using typed stdin payload")
			}
			// Source formatting is not semantic drift or a stale-confirmation event.
			writeConfigCommandFile(t, source, test.formatted)
			formatted := assess(true, "a")
			if test.name == "JSON" && (first.DesiredFingerprint != formatted.DesiredFingerprint || first.MaterializedFingerprint != formatted.MaterializedFingerprint) {
				t.Fatal("formatting changed JSON fingerprints")
			}
			if test.name == "TOML" && first.DesiredFingerprint == formatted.DesiredFingerprint {
				t.Fatal("TOML template byte change did not update desired fingerprint")
			}
			drift := assess(false, "b")
			if !drift.Changed || drift.State != "drift" || first.MaterializedFingerprint == drift.MaterializedFingerprint {
				t.Fatal("managed projection or baseline drift was ignored")
			}
		})
	}
}

func TestConfigSelectionRejectsInvalidAndForbiddenRequestsBeforeConsent(t *testing.T) {
	for _, test := range []struct {
		name, value, scope string
		allowed            bool
	}{
		{"unknown root", "missing-integration", "yard", false},
		{"duplicate root", "codex codex", "yard", false},
		{"forbidden yard request", "codex", "yard", false},
		{"inherited host request", "codex", "host", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			yard := filepath.Join(configHome, "yards/lab/config.env")
			original := "YARD_TEMPLATE=test-vms\nCODING_TOOL_INTEGRATIONS=''\n"
			writeConfigCommandFile(t, yard, original)
			prompt := &testkit.Prompt{Answers: []bool{true}}
			var stderr bytes.Buffer
			program := fixture.New(Options{RepositoryRoot: root, Program: "yard", Environment: environment, Arguments: []string{"-Y", "lab", "config", "set", "CODING_TOOL_INTEGRATIONS", test.value, "--scope", test.scope}, Prompt: prompt, Stderr: &stderr})
			code := program.Run(context.Background())
			if test.allowed {
				if code != 0 || len(prompt.Requests) != 1 {
					t.Fatalf("inherited request rejected: code=%d %s", code, stderr.String())
				}
			} else if code == 0 || len(prompt.Requests) != 0 {
				t.Fatalf("forbidden request reached consent/write: code=%d prompts=%v %s", code, prompt.Requests, stderr.String())
			}
			content, err := os.ReadFile(yard)
			if err != nil || string(content) != original {
				t.Fatalf("yard request changed: %q %v", content, err)
			}
		})
	}
}

func TestConfigYardAuthoringWaitsForIntegrationLock(t *testing.T) {
	for _, fileSetting := range []bool{false, true} {
		t.Run(fmt.Sprint(fileSetting), func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			target := filepath.Join(configHome, "yards/default/config.env")
			writeConfigCommandFile(t, target, "CODING_TOOL_INTEGRATIONS=''\n")
			arguments := []string{"config", "set", "SSH_PORT", "2237", "--scope", "yard", "--yes"}
			if fileSetting {
				source := filepath.Join(testkit.TempDir(t), "rules")
				writeConfigCommandFile(t, source, "new rules\n")
				target = filepath.Join(configHome, "yards/default/overrides/agents/codex/rules/repo.rules")
				arguments = []string{"config", "import", "AGENT_codex_RULES", source, "--scope", "yard", "--yes"}
			}
			program := fixture.New(Options{RepositoryRoot: root, Program: "yard", Environment: environment, Arguments: arguments})
			loaded := loadConfigCommandContext(t, root, environment, "default")
			unlock, err := lockIntegrationYard(context.Background(), loaded)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			before, err := readConfigAuthoringTarget(target)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if code := program.Run(ctx); code == 0 {
				t.Fatal("config write bypassed integration lock")
			}
			after, err := readConfigAuthoringTarget(target)
			if err != nil || !sameConfigAuthoringSnapshot(before, after) {
				t.Fatalf("locked target changed: %v", err)
			}
		})
	}
}

func TestConfigTemplateTransitionChecksDestinationRoleBeforeConsent(t *testing.T) {
	for _, test := range []struct {
		name, initial, action, template string
		allowed                         bool
	}{
		{"explicit tools forbidden", "CODING_TOOL_INTEGRATIONS=codex\n", "set", "test-vms", false},
		{"empty allowed", "CODING_TOOL_INTEGRATIONS=''\n", "set", "test-vms", true},
		{"inherited suppressed", "SSH_PORT=2236\n", "set", "test-vms", true},
		{"unset releases policy", "YARD_TEMPLATE=test-vms\nCODING_TOOL_INTEGRATIONS=''\n", "unset", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			target := filepath.Join(configHome, "yards/ordinary/config.env")
			writeConfigCommandFile(t, target, test.initial)
			args := []string{"-Y", "ordinary", "config", test.action, "YARD_TEMPLATE"}
			if test.action == "set" {
				args = append(args, test.template)
			}
			args = append(args, "--scope", "yard")
			prompt := &testkit.Prompt{Answers: []bool{true}}
			var stderr bytes.Buffer
			program := fixture.New(Options{RepositoryRoot: root, Program: "yard", Environment: environment, Arguments: args, Prompt: prompt, Stderr: &stderr})
			code := program.Run(context.Background())
			if test.allowed {
				if code != 0 || len(prompt.Requests) != 1 {
					t.Fatalf("valid transition rejected: code=%d %s", code, stderr.String())
				}
				reloaded := loadConfigCommandContext(t, root, environment, "ordinary")
				if reloaded.Integrations.AllowsCodingTools != (test.action == "unset") {
					t.Fatalf("wrong destination role: %#v", reloaded.Integrations)
				}
			} else {
				if code == 0 || len(prompt.Requests) != 0 || !strings.Contains(stderr.String(), "clear the yard's CODING_TOOL_INTEGRATIONS") {
					t.Fatalf("forbidden transition reached consent: code=%d prompts=%v %s", code, prompt.Requests, stderr.String())
				}
				content, err := os.ReadFile(target)
				if err != nil || string(content) != test.initial {
					t.Fatalf("forbidden transition wrote settings: %q %v", content, err)
				}
			}
		})
	}
}

func TestConfigUnsetRemovesIgnoredProfileOnlyAssignments(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	host := filepath.Join(configHome, "config.env")
	settings, err := os.ReadFile(host)
	if err != nil {
		t.Fatal(err)
	}
	writeConfigCommandFile(t, host, string(settings)+"YARD_DEVICES=fuse\nYARD_CAPS=nesting\n")
	run := func(arguments ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		program := fixture.New(Options{
			RepositoryRoot: root, Program: "yard", Arguments: arguments,
			Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{},
			Stdout: &stdout, Stderr: &stderr,
		})
		return program.Run(context.Background()), stdout.String() + stderr.String()
	}
	if code, output := run("config", "show"); code != 0 || !strings.Contains(output, "YARD_CAPS in "+host+":") || !strings.Contains(output, "YARD_DEVICES in "+host+":") {
		t.Fatalf("config show hid ignored profile-only assignments: code=%d %s", code, output)
	}
	// Showing one setting discloses only its own ignored assignments.
	if code, output := run("config", "show", "YARD_DEVICES"); code != 0 || !strings.Contains(output, "ignored: YARD_DEVICES in "+host+":") ||
		!strings.Contains(output, "config unset YARD_DEVICES --scope host --local") || strings.Contains(output, "YARD_CAPS in") {
		t.Fatalf("config show YARD_DEVICES hid its ignored assignment: code=%d %s", code, output)
	}
	if code, output := run("config", "set", "YARD_MOUNTS", "cache:/srv/cache:rw:0755", "--scope", "yard", "--local", "--yes"); code == 0 ||
		!strings.Contains(output, "YARD_MOUNTS is declared only by environment profiles") {
		t.Fatalf("config set assigned a profile-only setting: code=%d %s", code, output)
	}
	for _, name := range []string{"YARD_DEVICES", "YARD_CAPS"} {
		if code, output := run("config", "unset", name, "--scope", "host", "--local", "--yes"); code != 0 {
			t.Fatalf("unset %s failed: code=%d %s", name, code, output)
		}
	}
	// Removing the last assignment of an otherwise empty file removes the file.
	if after, err := os.ReadFile(host); !bytes.Equal(after, settings) || err != nil && !(errors.Is(err, os.ErrNotExist) && len(settings) == 0) {
		t.Fatalf("unset left %q, want %q: %v", after, settings, err)
	}
	if code, output := run("config", "show"); code != 0 || strings.Contains(output, "environment profiles declare") {
		t.Fatalf("observation remained after unset: code=%d %s", code, output)
	}
}

// Settings files written by a newer release keep loading: authoring a known
// setting beside an unknown one keeps its line byte for byte, read-only
// commands report it as configuration state without its value, and
// authoring an unknown name still refuses.
func TestConfigCommandsKeepSettingsOfNewerReleases(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, "# kept\nFUTURE_SETTING='private value'\nSSH_PORT='2299'\nCODING_TOOL_INTEGRATIONS='futuretool'\n")
	run := func(arguments ...string) (int, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		program := fixture.New(Options{
			RepositoryRoot: root, Program: "yard", Arguments: arguments,
			Environment: environment, WorkingDir: root, Prompt: &testkit.Prompt{}, Config: &recordingConfigApplier{},
			Stdout: &stdout, Stderr: &stderr,
		})
		return program.Run(context.Background()), stdout.String(), stderr.String()
	}
	setting := "ignored: FUTURE_SETTING in " + target + ":2 is not a setting of this release and is ignored; a newer release may use it"
	integration := "ignored: CODING_TOOL_INTEGRATIONS in " + target + ":4 selects an integration this release does not ship; it is ignored"
	for _, arguments := range [][]string{{"config", "show"}, {"config", "validate"}} {
		code, stdout, stderr := run(arguments...)
		if code != 0 || !strings.Contains(stdout, setting) || !strings.Contains(stdout, integration) || strings.Contains(stdout+stderr, "private value") || strings.Contains(stdout+stderr, "futuretool") {
			t.Fatalf("%v: code=%d stdout=%s stderr=%s", arguments, code, stdout, stderr)
		}
	}
	code, stdout, _ := run("config", "validate", "--json")
	var report struct {
		Configurations []struct {
			Valid   bool     `json:"valid"`
			Ignored []string `json:"ignored"`
		} `json:"configurations"`
	}
	if code != 0 || json.Unmarshal([]byte(stdout), &report) != nil || len(report.Configurations) != 1 || !report.Configurations[0].Valid ||
		!slices.Contains(report.Configurations[0].Ignored, strings.TrimPrefix(setting, "ignored: ")) {
		t.Fatalf("validate --json: code=%d %s", code, stdout)
	}
	if code, stdout, stderr := run("config", "set", "SSH_PORT", "2300", "--scope", "host", "--yes"); code != 0 {
		t.Fatalf("set beside unknown settings: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if code, stdout, stderr := run("config", "unset", "SSH_PORT", "--scope", "host", "--yes"); code != 0 {
		t.Fatalf("unset beside unknown settings: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	content, err := os.ReadFile(target)
	if err != nil || string(content) != "# kept\nFUTURE_SETTING='private value'\nCODING_TOOL_INTEGRATIONS='futuretool'\n" {
		t.Fatalf("authoring changed unknown lines: %q %v", content, err)
	}
	for _, arguments := range [][]string{
		{"config", "set", "FUTURE_SETTING", "1", "--scope", "host", "--yes"},
		{"config", "set", "CODING_TOOL_INTEGRATIONS", "futuretool", "--scope", "host", "--yes"},
	} {
		if code, stdout, stderr := run(arguments...); code == 0 {
			t.Fatalf("%v accepted an unknown name: stdout=%s stderr=%s", arguments, stdout, stderr)
		}
	}
}
