package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

type profileRuntimeFixture struct {
	installed  bool
	fail       bool
	recordFail bool
	applied    []string
	recorded   []string
	root       string // what its services need root for
	binding    string // identifies what a plan would apply
}
type profileRuntimeSelection struct {
	fixture  *profileRuntimeFixture
	selected bool
}

func (runtime profileRuntimeSelection) ProfileServiceConverged(context.Context, string) (bool, error) {
	return runtime.fixture.installed == runtime.selected, nil
}
func (runtime profileRuntimeSelection) ProfileServiceBinding(context.Context, string) (string, error) {
	return runtime.fixture.binding, nil
}
func (runtime profileRuntimeSelection) ApplyProfileService(_ context.Context, name string, _ []ports.TeardownArtifact) error {
	runtime.fixture.applied = append(runtime.fixture.applied, name)
	if runtime.fixture.fail {
		return errors.New("fixture apply failure")
	}
	runtime.fixture.installed = runtime.selected
	return nil
}

func (runtime profileRuntimeSelection) ProfileServiceRoot(context.Context, string, bool) string {
	return runtime.fixture.root
}

func (runtime profileRuntimeSelection) RecordAppliedProfile(_ context.Context, name string, selected bool) error {
	if runtime.fixture.recordFail {
		return errors.New("fixture record failure")
	}
	runtime.fixture.recorded = append(runtime.fixture.recorded, fmt.Sprintf("%s=%t", name, selected))
	return nil
}

type profileDiagnosticRuntime struct {
	profileRuntimeSelection
	observation  ports.ReconcileStageObservation
	checks       int
	observations int
}

func (runtime *profileDiagnosticRuntime) ProfileServiceObservation(context.Context, string) (ports.ReconcileStageObservation, error) {
	runtime.observations++
	return runtime.observation, nil
}

func (runtime *profileDiagnosticRuntime) ProfileServiceConverged(ctx context.Context, name string) (bool, error) {
	runtime.checks++
	return runtime.profileRuntimeSelection.ProfileServiceConverged(ctx, name)
}

func TestScopedProfileStatusDiagnosticIsHumanOnly(t *testing.T) {
	for _, reason := range []string{"boot-dependency-unloaded", "private-canary"} {
		t.Run(reason, func(t *testing.T) {
			_, cli, _, fixture, _, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=fixture\n")
			runtime := &profileDiagnosticRuntime{profileRuntimeSelection: profileRuntimeSelection{fixture, true}, observation: ports.ReconcileStageObservation{Owner: "fixture", NativeExit: 1, Reason: reason}}
			cli.options.ProfileRuntime = func(config.Loaded) profiles.Runtime { return runtime }
			for _, asJSON := range []bool{false, true} {
				output.Reset()
				arguments := []string{"status", "fixture"}
				if asJSON {
					arguments = append(arguments, "--json")
				}
				prepared, err := prepareScopedProfile(t, cli, arguments...)
				if err != nil {
					t.Fatal(err)
				}
				code := cli.runPreparedCommand(context.Background(), prepared, true)
				prepared.Close()
				if code != 0 {
					t.Fatalf("status exit=%d: %s", code, output)
				}
				if asJSON {
					if output.String() != "{\"yard\":\"default\",\"id\":\"fixture\",\"enabled\":true,\"configured\":true,\"runtime\":\"pending\",\"ready\":false}\n" {
						t.Fatalf("status JSON changed: %s", output)
					}
				} else if reason == "boot-dependency-unloaded" && !strings.HasSuffix(output.String(), "diagnostic: boot-dependency-unloaded\n") {
					t.Fatalf("human diagnostic absent: %s", output)
				}
				if strings.Contains(output.String(), "private-canary") {
					t.Fatal("unvalidated diagnostic rendered")
				}
			}
			if runtime.observations != 2 || runtime.checks != 0 {
				t.Fatalf("status repeated its check: observations=%d fallback=%d", runtime.observations, runtime.checks)
			}
		})
	}
}

func TestScopedProfileStatusShowsDeclaredAdvisoryOfConvergedProfile(t *testing.T) {
	_, cli, _, fixture, _, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=fixture\n")
	runtime := &profileDiagnosticRuntime{profileRuntimeSelection: profileRuntimeSelection{fixture, true}, observation: ports.ReconcileStageObservation{Converged: true,
		Advisories: []ports.ProfileAdvisory{{Owner: "fixture", Code: "storage-capacity"}, {Owner: "other", Code: "storage-capacity"}, {Owner: "fixture", Code: "private-canary"}}}}
	cli.options.ProfileRuntime = func(config.Loaded) profiles.Runtime { return runtime }
	for _, asJSON := range []bool{false, true} {
		output.Reset()
		arguments := []string{"status", "fixture"}
		if asJSON {
			arguments = append(arguments, "--json")
		}
		prepared, err := prepareScopedProfile(t, cli, arguments...)
		if err != nil {
			t.Fatal(err)
		}
		code := cli.runPreparedCommand(context.Background(), prepared, true)
		prepared.Close()
		want := "runtime: ready\nready: true\nwarning: storage-capacity: inside the yard run cleanup --older-than 60d\n"
		if asJSON {
			want = `"runtime":"ready","ready":true,"warnings":["storage-capacity: inside the yard run cleanup --older-than 60d"]}` + "\n"
		}
		if code != 0 || !strings.HasSuffix(output.String(), want) || strings.Contains(output.String(), "private-canary") {
			t.Fatalf("status exit=%d: %s", code, output)
		}
	}
}

func newScopedProfileFixture(t *testing.T, selection string) (*cliFixture, *CLI, *testkit.Incus, *profileRuntimeFixture, string, *bytes.Buffer) {
	t.Helper()
	cliFixture := newFixture(t)
	root, environment := cliFixture.Root, cliFixture.Environment
	manifest := filepath.Join(root, "config", "commands.registry")
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, manifest, string(data)+"profile||@profile||deny|mutate|dynamic|public|lifecycle|profile|profile <command> <id>|profiles|--json --yes --help|enable disable setup status\n", 0600)
	writeProfileTestFile(t, filepath.Join(root, "config", "profiles", "fixture", "profile.json"), []byte(`{"schema_version":1,"default_yards":["default"],"owner_service":"owner.sh","advisories":{"storage-capacity":"inside the yard run cleanup --older-than 60d"},"managed_paths":[{"root":"data","path":"profile-fixture/{yard}"}]}`), 0600)
	writeProfileTestFile(t, filepath.Join(root, "config", "profiles", "fixture", "owner.sh"), []byte("#!/bin/sh\nexit 0\n"), 0700)
	path := filepath.Join(root, "state", "yards", "default", "config.env")
	writeProfileTestFile(t, path, []byte(selection), 0600)
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	runtime := &profileRuntimeFixture{}
	platform := newInitPlatformFixture()
	var output bytes.Buffer
	cli := cliFixture.New(Options{RepositoryRoot: root, Environment: environment, Incus: incus, InitPlatform: platform, Stdin: strings.NewReader(""), Stdout: &output, Stderr: &output, ProfileRuntime: func(loaded config.Loaded) profiles.Runtime {
		selected := strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])
		_, explicit := loaded.Environment["ENVIRONMENT_PROFILES"]
		return profileRuntimeSelection{runtime, !explicit || slices.Contains(selected, "fixture")}
	}})
	return cliFixture, cli, incus, runtime, path, &output
}

func prepareScopedProfile(t *testing.T, cli *CLI, arguments ...string) (*preparedCommand, error) {
	t.Helper()
	cli.env = maps.Clone(cli.baseEnv)
	loaded, err := cli.loadContext("default")
	if err != nil {
		return nil, err
	}
	definition, _ := cli.manifest.Lookup("profile")
	return admitPreparedFixture(cli).prepareCommand(context.Background(), prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments, ExplicitYard: true, InteractiveSetup: true})
}

func TestScopedProfileEnableDisablePreservesNeighborsAndSkipsInit(t *testing.T) {
	for _, selection := range []string{
		"ENVIRONMENT_PROFILES='neighbor'\n",
		"YARD_PROFILES='neighbor'\n",
		"export YARD_PROFILES='neighbor\n'\n",
		"YARD_PROFILES='neighbor'\nENVIRONMENT_PROFILES='neighbor'\n",
		"ENVIRONMENT_PROFILES='neighbor'\nYARD_PROFILES='neighbor'\n",
	} {
		t.Run(selection, func(t *testing.T) {
			_, cli, _, runtime, path, output := newScopedProfileFixture(t, "# keep this comment\n"+selection+"SSH_PORT=2222\n")
			for _, verb := range []string{"enable", "enable", "disable", "disable", "enable"} {
				prepared, err := prepareScopedProfile(t, cli, verb, "fixture")
				if err != nil {
					t.Fatal(err)
				}
				code := cli.runPreparedCommand(context.Background(), prepared, true)
				prepared.Close()
				if code != 0 {
					t.Fatalf("%s exit=%d: %s", verb, code, output)
				}
			}
			data, _ := os.ReadFile(path)
			if string(data) != "# keep this comment\nENVIRONMENT_PROFILES='neighbor fixture'\nSSH_PORT=2222\n" {
				t.Fatalf("selection lost: %s", data)
			}
			if strings.Join(runtime.applied, " ") != "fixture fixture fixture" {
				t.Fatalf("scoped apply=%v", runtime.applied)
			}
			// Every converged operation records its own profile, including no-op repeats.
			if strings.Join(runtime.recorded, " ") != "fixture=true fixture=true fixture=false fixture=false fixture=true" {
				t.Fatalf("applied selection records=%v", runtime.recorded)
			}
			if platform := cli.options.InitPlatform.(*initPlatformFixture); len(platform.applied) != 0 {
				t.Fatalf("entered init: %+v", platform)
			}
			prepared, err := prepareScopedProfile(t, cli, "status", "fixture", "--json")
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			if code := cli.runPreparedCommand(context.Background(), prepared, true); code != 0 || !strings.Contains(output.String(), `"ready":true`) {
				t.Fatalf("status=%d %s", code, output)
			}
		})
	}
}

func TestScopedProfileDisabledGuardRejectsEnableBeforeWrite(t *testing.T) {
	for _, policy := range []string{`"disabled_when":{"SSH_PORT":"2222"}`, `"disabled":true`} {
		for _, selection := range []string{"", "fixture"} {
			t.Run(policy+"/selection="+selection, func(t *testing.T) {
				_, cli, _, runtime, path, _ := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES="+selection+"\nSSH_PORT=2222\n")
				writeProfileTestFile(t, filepath.Join(cli.options.RepositoryRoot, "config", "profiles", "fixture", "profile.json"), []byte(`{"schema_version":1,"owner_service":"owner.sh",`+policy+`}`), 0600)
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := prepareScopedProfile(t, cli, "enable", "fixture"); err == nil || !strings.Contains(err.Error(), "disabled") {
					t.Fatalf("enable accepted a disabled profile or lost its diagnostic: %v", err)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) || len(runtime.applied) != 0 {
					t.Fatalf("rejected enable mutated the yard: err=%v apply=%v", err, runtime.applied)
				}
			})
		}
	}
}

func TestScopedProfileRejectsExpansionsBeforeApply(t *testing.T) {
	for _, test := range []struct {
		initial, verb string
	}{
		{"YARD_PROFILES=neighbor\n: ${YARD_PROFILES:=neighbor}\n", "enable"},
		{"ENVIRONMENT_PROFILES=fixture\n: ${ENVIRONMENT_PROFILES:=fixture}\n", "disable"},
		{"YARD_PROFILES=fixture\nENVIRONMENT_PROFILES=fixture\n: ${ENVIRONMENT_PROFILES:=fixture}\n", "disable"},
	} {
		t.Run(test.verb, func(t *testing.T) {
			initial := test.initial
			_, cli, _, runtime, path, _ := newScopedProfileFixture(t, initial)
			runtime.installed = test.verb == "disable"
			if _, err := prepareScopedProfile(t, cli, test.verb, "fixture"); err == nil || !strings.Contains(err.Error(), "only literal values") {
				t.Fatalf("conditional alias accepted: %v", err)
			}
			content, err := os.ReadFile(path)
			if err != nil || string(content) != initial || len(runtime.applied) != 0 {
				t.Fatalf("rejected preparation changed state: content=%q apply=%v err=%v", content, runtime.applied, err)
			}
			if platform := cli.options.InitPlatform.(*initPlatformFixture); len(platform.applied) != 0 {
				t.Fatalf("rejected preparation applied init stages: %+v", platform)
			}
		})
	}
}

func TestScopedProfileStoppedAndOverrideRejectBeforeWrite(t *testing.T) {
	for _, condition := range []string{"stopped", "missing", "override", "unmanaged", "uninitialized", "wrong-yard", "inherited-ownership"} {
		t.Run(condition, func(t *testing.T) {
			_, cli, incus, runtime, path, _ := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=neighbor\n")
			if condition == "missing" {
				delete(incus.Instances, "subyard/yard")
			}
			if condition == "stopped" {
				instance := incus.Instances["subyard/yard"]
				instance.Status = "Stopped"
				incus.Instances["subyard/yard"] = instance
			}
			if condition == "override" {
				cli.baseEnv["ENVIRONMENT_PROFILES"] = "neighbor"
				cli.env["ENVIRONMENT_PROFILES"] = "neighbor"
			}
			instance := incus.Instances["subyard/yard"]
			switch condition {
			case "unmanaged":
				delete(instance.Config, "user.subyard.managed")
			case "uninitialized":
				delete(instance.Config, "user.subyard.initialized")
			case "wrong-yard":
				instance.Config["user.subyard.name"] = "other"
			case "inherited-ownership":
				instance.LocalConfig = map[string]string{}
			}
			if condition != "missing" {
				incus.Instances["subyard/yard"] = instance
			}
			before, _ := os.ReadFile(path)
			if _, err := prepareScopedProfile(t, cli, "enable", "fixture"); err == nil {
				t.Fatal("precondition accepted")
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) || len(runtime.applied) != 0 {
				t.Fatal("changed target before rejection")
			}
		})
	}
}

// An external source that apply could not fetch stays drift for status but passes the post-apply check.
type profilePostApplyRuntime struct{ profileRuntimeSelection }

func (profilePostApplyRuntime) ProfileServiceConverged(context.Context, string) (bool, error) {
	return false, nil
}
func (runtime profilePostApplyRuntime) ProfileServicePostApplyConverged(ctx context.Context, name string) (bool, error) {
	return runtime.profileRuntimeSelection.ProfileServiceConverged(ctx, name)
}

func TestScopedProfileEnableUsesPostApplyCheck(t *testing.T) {
	_, cli, _, fixture, _, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=neighbor\n")
	cli.options.ProfileRuntime = func(config.Loaded) profiles.Runtime {
		return profilePostApplyRuntime{profileRuntimeSelection{fixture, true}}
	}
	prepared, err := prepareScopedProfile(t, cli, "enable", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code != 0 || strings.Join(fixture.applied, " ") != "fixture" {
		t.Fatalf("enable=%d applied=%v %s", code, fixture.applied, output)
	}
}

// The owner scripts run in the background of the terminal and cannot ask themselves.
func TestScopedProfileAsksForRootOnceBeforeItsRuntimeStarts(t *testing.T) {
	_, cli, _, runtime, path, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=neighbor\n")
	bin := testkit.TempDir(t)
	log := filepath.Join(bin, "log")
	writeCLIFile(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho \"$*\" >> "+log+"\n[ \"$1\" = -v ] && : > "+bin+"/cached\n[ -e "+bin+"/cached ]\n", 0o700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cli.effectiveUID = func() int { return 1000 }
	cli.operatorTerminal = func() bool { return true }
	enable := func() int {
		prepared, err := prepareScopedProfile(t, cli, "enable", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Close()
		return cli.runPreparedCommand(context.Background(), prepared, true)
	}
	runtime.root = "change profile services on the host"
	for range 2 { // The second one has nothing to do.
		if code := enable(); code != 0 || strings.Join(runtime.applied, " ") != "fixture" {
			t.Fatalf("enable=%d applied=%v %s", code, runtime.applied, output)
		}
		if calls, _ := os.ReadFile(log); string(calls) != "-n true\n-v\n-n true\n" {
			t.Fatalf("authorization calls = %q", calls)
		}
	}

	// A refused password changes nothing.
	writeCLIFile(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexit 1\n", 0o700)
	runtime.installed, runtime.applied = false, nil
	before, _ := os.ReadFile(path)
	if code := enable(); code == 0 || len(runtime.applied) != 0 {
		t.Fatalf("enable=%d applied=%v", code, runtime.applied)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("selection = %q", after)
	}

	// Services that need no root do not ask.
	runtime.root = ""
	if code := enable(); code != 0 || len(runtime.applied) != 1 {
		t.Fatalf("enable without root work=%d applied=%v %s", code, runtime.applied, output)
	}
}

func TestScopedProfileFailureRetainsSelectionAndRetryRepairs(t *testing.T) {
	_, cli, _, runtime, path, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=neighbor\n")
	runtime.fail = true
	prepared, err := prepareScopedProfile(t, cli, "enable", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code == 0 {
		t.Fatal("failed apply succeeded")
	}
	prepared.Close()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "neighbor fixture") || !strings.Contains(output.String(), "runtime remains pending") {
		t.Fatal("desired selection not retained")
	}
	runtime.fail = false
	prepared, err = prepareScopedProfile(t, cli, "enable", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code != 0 || !runtime.installed {
		t.Fatalf("retry=%d %s", code, output)
	}
}

func TestScopedProfileStaleAndDeclinePreserveSelection(t *testing.T) {
	refusals := map[string]string{
		"runtime-after-prepare":    "operation plan is stale: profile runtime assessment changed",
		"connection-after-prepare": "operation plan is stale: profile connection changed",
	}
	for _, condition := range []string{"stale", "decline", "stopped-after-prepare", "replaced-after-prepare", "runtime-after-prepare", "connection-after-prepare"} {
		t.Run(condition, func(t *testing.T) {
			_, cli, incus, runtime, path, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=neighbor\n")
			key := ""
			if condition == "connection-after-prepare" {
				cli, incus, path, output = scopedProfileSetupFixture(t)
				runtime = cli.options.ProfileRuntime(config.Loaded{}).(profileRuntimeSelection).fixture
				home := filepath.Dir(filepath.Dir(filepath.Dir(path)))
				key = filepath.Join(home, "generated", "fixture", "key.pem")
				writeProfileSetupPEM(t, key)
				writeCLIFile(t, filepath.Join(home, "fixture.json"), `{"account_id":"42","installation_id":987}`, 0600)
			}
			cli.options.Prompt = &testkit.Prompt{Answers: []bool{false}}
			prepared, err := prepareScopedProfile(t, cli, "enable", "fixture")
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			if condition == "stale" {
				writeCLIFile(t, path, "ENVIRONMENT_PROFILES=other\n", 0600)
			}
			if condition == "stopped-after-prepare" {
				instance := incus.Instances["subyard/yard"]
				instance.Status = "Stopped"
				incus.Instances["subyard/yard"] = instance
			}
			if condition == "replaced-after-prepare" {
				instance := incus.Instances["subyard/yard"]
				instance.Config["volatile.uuid"] = "replacement"
				incus.Instances["subyard/yard"] = instance
			}
			if condition == "runtime-after-prepare" {
				runtime.binding = "changed"
			}
			if condition == "connection-after-prepare" {
				writeProfileSetupPEM(t, key) // The rotated credential is valid too.
			}
			before, _ := os.ReadFile(path)
			if code := cli.runPreparedCommand(context.Background(), prepared, condition != "decline"); code == 0 {
				t.Fatal("unapproved or stale apply succeeded")
			}
			if !strings.Contains(output.String(), refusals[condition]) {
				t.Fatalf("refusal is not %q: %s", refusals[condition], output)
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) || len(runtime.applied) != 0 {
				t.Fatal("rejected plan mutated target")
			}
		})
	}
}

func TestScopedProfileImplicitNoOpKeepsDefaults(t *testing.T) {
	_, cli, _, runtime, path, output := newScopedProfileFixture(t, "SSH_PORT=2222\n")
	runtime.installed = true
	before, _ := os.ReadFile(path)
	prepared, err := prepareScopedProfile(t, cli, "enable", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code != 0 {
		t.Fatalf("implicit noop=%d %s", code, output)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("no-op replaced implicit defaults")
	}
}

func TestScopedProfileDisableRejectsArtifactReplacement(t *testing.T) {
	_, cli, _, runtime, path, _ := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES='neighbor fixture'\n")
	runtime.installed = true
	artifact := filepath.Join(cli.options.RepositoryRoot, "data", "profile-fixture", "default")
	writeProfileTestFile(t, artifact, []byte("original"), 0600)
	prepared, err := prepareScopedProfile(t, cli, "disable", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	writeCLIFile(t, artifact, "replacement", 0600)
	before, _ := os.ReadFile(path)
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code == 0 {
		t.Fatal("accepted replacement artifact")
	}
	after, _ := os.ReadFile(path)
	data, _ := os.ReadFile(artifact)
	if !bytes.Equal(before, after) || string(data) != "replacement" || len(runtime.applied) != 0 {
		t.Fatal("stale disable changed target")
	}
}

// Setup is owner-local and must not require a running yard or inspect init stages
// when the existing protected connection can be reused.
func scopedProfileSetupFixture(t *testing.T) (*CLI, *testkit.Incus, string, *bytes.Buffer) {
	t.Helper()
	cliFixture, cli, incus, _, path, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES=neighbor\n")
	writeProfileSetupDeclaration(t, cli.options.RepositoryRoot)
	declaration := filepath.Join(cli.options.RepositoryRoot, "config", "profiles", "fixture", "profile.json")
	data, _ := os.ReadFile(declaration)
	writeCLIFile(t, declaration, strings.Replace(string(data), `"schema_version":1,`, `"schema_version":1,"owner_service":"owner.sh",`, 1), 0600)
	cli = cliFixture.New(cli.options)
	cli.promptInputTerminal = func() bool { return true }
	return cli, incus, path, output
}

func TestScopedProfileSetupSkipsYardAndInit(t *testing.T) {
	cli, incus, path, output := scopedProfileSetupFixture(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	writeProfileSetupPEM(t, filepath.Join(root, "generated", "fixture", "key.pem"))
	writeCLIFile(t, filepath.Join(root, "fixture.json"), `{"account_id":"42","installation_id":987}`, 0600)
	delete(incus.Instances, "subyard/yard")
	before, _ := os.ReadFile(path)
	prepared, err := prepareScopedProfile(t, cli, "setup", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code != 0 {
		t.Fatalf("setup=%d %s", code, output)
	}
	platform := cli.options.InitPlatform.(*initPlatformFixture)
	if len(platform.applied) != 0 {
		t.Fatalf("setup applied %v", platform.applied)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("connection setup selected profile")
	}
}

func TestScopedProfileSetupPromptDeclineAndCredentialOnlyApply(t *testing.T) {
	for _, condition := range []string{"skip", "decline", "invalid-pem", "reuse-pem", "yes"} {
		t.Run(condition, func(t *testing.T) {
			cli, _, path, output := scopedProfileSetupFixture(t)
			root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
			source := filepath.Join(testkit.TempDir(t), "download.pem")
			writeCLIFile(t, source, "invalid PEM: preparation must only inspect metadata", 0644)
			input := "42\n987\n" + source + "\n"
			if condition == "skip" {
				input = "\n"
			}
			if condition == "reuse-pem" {
				writeProfileSetupPEM(t, filepath.Join(root, "generated", "fixture", "key.pem"))
				input = "42\n987\n"
			}
			cli.options.Stdin = strings.NewReader(input)
			cli.options.Prompt = &testkit.Prompt{Answers: []bool{condition != "decline"}}
			args := []string{"setup", "fixture"}
			if condition == "yes" {
				args = append(args, "--yes")
			}
			prepared, err := prepareScopedProfile(t, cli, args...)
			if condition == "skip" || condition == "yes" {
				if err == nil {
					t.Fatal("missing setup was accepted")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer prepared.Close()
				code := cli.runPreparedCommand(context.Background(), prepared, false)
				if condition == "reuse-pem" && code != 0 {
					t.Fatalf("setup failed: %s", output)
				}
				if condition != "reuse-pem" && code == 0 {
					t.Fatal("invalid or declined setup succeeded")
				}
			}
			info, _ := os.Stat(source)
			if condition != "invalid-pem" && info.Mode().Perm() != 0644 {
				t.Fatal("source protected before consent")
			}
			platform := cli.options.InitPlatform.(*initPlatformFixture)
			if condition == "invalid-pem" {
				// If initialization was already converged, no stage is applied.
				for _, stage := range platform.applied {
					if stage != ports.ReconcileStageKeys {
						t.Fatalf("broad init: %v", platform.applied)
					}
				}
			} else if len(platform.applied) != 0 {
				t.Fatalf("unexpected init stages: %v", platform.applied)
			}
			data, _ := os.ReadFile(path)
			if strings.Contains(string(data), "fixture") {
				t.Fatal("setup changed yard selection")
			}
		})
	}
}

// The key ledger of a setup asks before its stage starts.
func TestScopedProfileSetupAsksBeforeItsKeysNeedRoot(t *testing.T) {
	cli, _, _, output := scopedProfileSetupFixture(t)
	source := filepath.Join(testkit.TempDir(t), "download.pem")
	writeProfileSetupPEM(t, source)
	cli.options.Stdin = strings.NewReader("42\n987\n" + source + "\n")
	cli.options.Prompt = &testkit.Prompt{Answers: []bool{true}}
	platform := rootPlatformFixture{newInitPlatformFixture(), map[ports.ReconcileStageID]string{ports.ReconcileStageKeys: "keep a timer running"}}
	platform.converged[ports.ReconcileStageKeys] = false
	cli.options.InitPlatform = platform
	refuseRootPassword(t, testkit.TempDir(t))
	prepared, err := prepareScopedProfile(t, asRootless(cli, true), "setup", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if code := cli.runPreparedCommand(context.Background(), prepared, false); code == 0 || len(platform.applied) != 0 ||
		!strings.Contains(output.String(), "needs root to keep a timer running") {
		t.Fatalf("setup=%d applied=%v %s", code, platform.applied, output)
	}
}

func TestScopedProfileFirstEditPreservesDeclaredDefaultPeers(t *testing.T) {
	_, cli, _, _, path, output := newScopedProfileFixture(t, "SSH_PORT=2222\n")
	peer := filepath.Join(cli.options.RepositoryRoot, "config/profiles/peer")
	if err := os.MkdirAll(peer, 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(peer, "profile.json"), []byte(`{"schema_version":1,"default_yards":["default"]}`), 0644)
	// Refresh immutable descriptors for this synthetic fixture before loading.
	var err error
	cli.catalog, err = config.LoadCatalog(cli.options.RepositoryRoot)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareScopedProfile(t, cli, "disable", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code != 0 {
		t.Fatalf("disable=%d %s", code, output)
	}
	cli.env = maps.Clone(cli.baseEnv)
	loaded, err := cli.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.EnvironmentProfiles.Present || loaded.Environment["ENVIRONMENT_PROFILES"] != "peer" {
		t.Fatalf("first edit lost default peer: %#v", loaded.EnvironmentProfiles)
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "SSH_PORT=2222\nENVIRONMENT_PROFILES_REMOVE='fixture'\n" {
		t.Fatalf("authored selection=%q %v", content, err)
	}
}

// A converged runtime whose applied selection could not be recorded fails the
// operation; the saved selection stays and a retry records it.
func TestScopedProfileRecordFailureRetainsSelectionAndRetryRecords(t *testing.T) {
	_, cli, _, runtime, path, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES='neighbor'\n")
	runtime.recordFail = true
	run := func() int {
		prepared, err := prepareScopedProfile(t, cli, "enable", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Close()
		return cli.runPreparedCommand(context.Background(), prepared, true)
	}
	if code := run(); code == 0 || !strings.Contains(output.String(), "record applied selection, retry profile enable fixture") {
		t.Fatalf("record failure exit=%d: %s", code, output)
	}
	if data, _ := os.ReadFile(path); string(data) != "ENVIRONMENT_PROFILES='neighbor fixture'\n" || !runtime.installed {
		t.Fatalf("record failure lost applied work: %s installed=%v", data, runtime.installed)
	}
	runtime.recordFail = false
	if code := run(); code != 0 || strings.Join(runtime.recorded, " ") != "fixture=true" || strings.Join(runtime.applied, " ") != "fixture" {
		t.Fatalf("retry exit=%d records=%v applied=%v: %s", code, runtime.recorded, runtime.applied, output)
	}
}

// Removed profiles keep only authored selection management; no guest ownership is inferred.
func TestRemovedProfileStatusDisableAndStaleConsent(t *testing.T) {
	for _, change := range []string{"none", "settings", "declaration"} {
		t.Run(change, func(t *testing.T) {
			_, cli, _, runtime, path, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES='removed-profile neighbor'\nREMOVED_PORT=none\n")
			declaration := filepath.Join(cli.options.RepositoryRoot, "config/retired-components.json")
			writeCLIFile(t, declaration, `{"schema_version":1,"components":[{"kind":"profile","id":"removed-profile","settings":["REMOVED_PORT"]}]}`, 0644)
			var err error
			cli.catalog, err = config.LoadCatalog(cli.options.RepositoryRoot)
			if err != nil {
				t.Fatal(err)
			}
			cli.baseEnv["REMOVED_PORT"] = "retained"
			for _, environment := range []map[string]string{cli.settingsService().SourceEnvironment(), cli.freshMigrationEnvironment(cli.baseEnv, cli.options.RepositoryRoot)} {
				if _, ok := environment["REMOVED_PORT"]; ok {
					t.Fatal("removed setting forwarded as an unrelated process input")
				}
			}
			cli.options.ProfileRuntime = func(config.Loaded) profiles.Runtime { t.Fatal("removed owner was inspected"); return nil }
			for _, structured := range []bool{false, true} {
				output.Reset()
				args := []string{"status", "removed-profile"}
				if structured {
					args = append(args, "--json")
				}
				prepared, err := prepareScopedProfile(t, cli, args...)
				if err != nil {
					t.Fatal(err)
				}
				code := cli.runPreparedCommand(context.Background(), prepared, true)
				prepared.Close()
				if code != 0 {
					t.Fatalf("status failed: %d %s", code, output)
				}
				if structured {
					if output.String() != "{\"yard\":\"default\",\"id\":\"removed-profile\",\"enabled\":false,\"configured\":false,\"runtime\":\"unavailable\",\"ready\":false}\n" {
						t.Fatalf("status falsely claims cleanup: %s", output)
					}
				} else if !strings.Contains(output.String(), "runtime: unavailable\nready: false") {
					t.Fatalf("missing retained-state status: %s", output)
				}
			}
			for _, verb := range []string{"enable", "setup"} {
				if _, err := prepareScopedProfile(t, cli, verb, "removed-profile"); err == nil {
					t.Fatalf("removed profile gained %s authority", verb)
				}
			}
			prepared, err := prepareScopedProfile(t, cli, "disable", "removed-profile")
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			before := mustReadConfigFixture(t, path)
			switch change {
			case "settings":
				writeCLIFile(t, path, string(before)+"SSH_PORT=2229\n", 0600)
			case "declaration":
				writeCLIFile(t, declaration, `{"schema_version":1,"components":[]}`, 0644)
			}
			current := mustReadConfigFixture(t, path)
			code := cli.runPreparedCommand(context.Background(), prepared, true)
			if change == "none" {
				if code != 0 || !strings.Contains(string(mustReadConfigFixture(t, path)), "ENVIRONMENT_PROFILES='neighbor'") {
					t.Fatalf("disable failed: %d %s", code, output)
				}
			} else if code == 0 || !bytes.Equal(current, mustReadConfigFixture(t, path)) {
				t.Fatalf("stale consent changed selection: %d %s", code, output)
			}
			if runtime.installed || len(runtime.applied) != 0 || len(runtime.recorded) != 0 {
				t.Fatal("removed owner acquired runtime authority")
			}
		})
	}
}

func TestRemovedProfileEnableRefusesBeforeEffects(t *testing.T) {
	for _, id := range []string{"removed-profile", "unknown-profile"} {
		t.Run(id, func(t *testing.T) {
			_, cli, incus, _, path, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES='removed-profile neighbor'\n")
			writeCLIFile(t, filepath.Join(cli.options.RepositoryRoot, "config/retired-components.json"), `{"schema_version":1,"components":[{"kind":"profile","id":"removed-profile"}]}`, 0644)
			var err error
			cli.catalog, err = config.LoadCatalog(cli.options.RepositoryRoot)
			if err != nil {
				t.Fatal(err)
			}
			cli.options.ProfileRuntime = func(config.Loaded) profiles.Runtime {
				t.Fatal("refused enable called the profile runtime")
				return nil
			}
			before := mustReadConfigFixture(t, path)
			want := `profile "removed-profile" was removed and cannot be enabled`
			wantExit := 1
			if id == "unknown-profile" {
				want = `profile "unknown-profile" does not declare a scoped owner service`
				wantExit = 2
			}
			prepared, err := prepareScopedProfile(t, cli, "enable", id)
			if prepared != nil {
				prepared.Close()
			}
			if err == nil || err.Error() != want {
				t.Fatalf("enable error=%v, want %q", err, want)
			}
			cli.options.Arguments = []string{"profile", "enable", id, "--yes"}
			if code := cli.Run(context.Background()); code != wantExit || !strings.Contains(output.String(), want) {
				t.Fatalf("enable code=%d output=%s", code, output)
			}
			if !bytes.Equal(before, mustReadConfigFixture(t, path)) || len(incus.ExecCalls) != 0 {
				t.Fatal("refused enable changed selection or executed a guest command")
			}
		})
	}
}
