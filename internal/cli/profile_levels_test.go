package cli

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

// plannedProfileList plans the yard's profiles without writing settings.
func plannedProfileList(loaded config.Loaded, profiles []string) (config.Loaded, error) {
	for _, list := range []struct {
		names  []string
		enable bool
	}{{loaded.EnvironmentProfiles.Effective, false}, {profiles, true}} {
		for _, name := range list.names {
			edit, err := loaded.PlanProfileEdit(config.ScopeYard, false, name, list.enable)
			if err != nil {
				return config.Loaded{}, err
			}
			loaded = edit.Loaded
		}
	}
	return loaded, nil
}

// profileLevelFiles reads the three local settings files by scope.
func profileLevelFiles(t *testing.T, yardFile string) map[string]string {
	t.Helper()
	home := filepath.Dir(filepath.Dir(filepath.Dir(yardFile)))
	contents := map[string]string{}
	for scope, path := range map[string]string{"yard": yardFile, "host": filepath.Join(home, "config.env"),
		"shared": filepath.Join(home, "overrides", "shared", "config.env")} {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		contents[scope] = string(data)
	}
	return contents
}

func TestScopedProfileEditsExactlyTheRequestedLevel(t *testing.T) {
	for _, scope := range []string{"yard", "host", "shared"} {
		t.Run(scope, func(t *testing.T) {
			_, cli, _, runtime, path, output := newScopedProfileFixture(t, "# keep\nSSH_PORT=2222\n")
			before := profileLevelFiles(t, path)
			for _, step := range []struct{ verb, want string }{
				{"disable", "ENVIRONMENT_PROFILES_REMOVE='fixture'\n"},
				{"enable", ""}, // the default applies again
			} {
				prepared, err := prepareScopedProfile(t, cli, step.verb, "fixture", "--scope", scope)
				if err != nil {
					t.Fatal(err)
				}
				code := cli.runPreparedCommand(context.Background(), prepared, true)
				prepared.Close()
				if code != 0 {
					t.Fatalf("%s=%d %s", step.verb, code, output)
				}
				after := profileLevelFiles(t, path)
				for name, content := range after {
					want := before[name]
					if name == scope {
						want += step.want
					}
					if content != want {
						t.Fatalf("%s at %s scope left %s settings %q, want %q", step.verb, scope, name, content, want)
					}
				}
			}
			if strings.Join(runtime.recorded, " ") != "fixture=false fixture=true" {
				t.Fatalf("runtime records=%v", runtime.recorded)
			}
		})
	}
}

// A change that a higher level hides, or that Git cannot store, is refused
// before settings or the runtime change.
func TestScopedProfileRefusesAHiddenChangeBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		arguments     []string
		refusal       string
	}{
		{"own list", "ENVIRONMENT_PROFILES='neighbor'\n", []string{"enable", "fixture", "--scope", "shared"}, "config unset ENVIRONMENT_PROFILES --scope yard --local"},
		{"higher removal", "ENVIRONMENT_PROFILES_REMOVE='fixture'\n", []string{"enable", "fixture", "--scope", "host"}, "ENVIRONMENT_PROFILES_REMOVE"},
		{"no Git source", "SSH_PORT=2222\n", []string{"disable", "fixture", "--scope", "shared", "--git"}, "source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cli, _, runtime, path, _ := newScopedProfileFixture(t, tc.content)
			before := profileLevelFiles(t, path)
			prepared, err := prepareScopedProfile(t, cli, tc.arguments...)
			if err == nil {
				prepared.Close()
				t.Fatal("hidden change was accepted")
			}
			if !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("refusal = %v, want %q", err, tc.refusal)
			}
			for scope, content := range profileLevelFiles(t, path) {
				if content != before[scope] {
					t.Fatalf("refusal wrote %s settings %q", scope, content)
				}
			}
			if len(runtime.applied) != 0 {
				t.Fatalf("refusal applied %v", runtime.applied)
			}
		})
	}
}

func TestScopedProfileListExplainsLevelsAndTheHidingList(t *testing.T) {
	list := func(content string) string {
		fixture, cli, _, _, _, output := newScopedProfileFixture(t, content)
		writeProvisionProfile(t, fixture.Root, "extra")
		prepared, err := prepareScopedProfile(t, cli, "list")
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Close()
		if code := cli.runPreparedCommand(context.Background(), prepared, true); code != 0 {
			t.Fatalf("list=%d %s", code, output)
		}
		return output.String()
	}
	const unset = "yard -Y default config unset ENVIRONMENT_PROFILES --scope yard --local"
	if text := list("ENVIRONMENT_PROFILES=''\n"); !strings.Contains(text, unset) || !strings.Contains(text, "not in ENVIRONMENT_PROFILES (yard scope") || !strings.Contains(text, "overrides: profile default") {
		t.Fatalf("list does not explain the hiding list:\n%s", text)
	}
	const save = "yard -Y default config set ENVIRONMENT_PROFILES_ADD 'extra' --scope yard --local"
	if text := list("ENVIRONMENT_PROFILES='extra'\n"); !strings.Contains(text, save+"\n      "+unset+"\n") {
		t.Fatalf("list does not save the profile that only the list names:\n%s", text)
	}
	if text := list("ENVIRONMENT_PROFILES_REMOVE=fixture\n"); strings.Contains(text, unset) || !strings.Contains(text, "removed by ENVIRONMENT_PROFILES_REMOVE (yard scope") || !strings.Contains(text, "reason=excluded-by-removal") {
		t.Fatalf("list does not explain the removal:\n%s", text)
	}
}

// An edited full list keeps hiding the lower levels; one operation says so once.
func TestProfileCommandNamesTheKeptListOnce(t *testing.T) {
	_, cli, _, _, _, output := newScopedProfileFixture(t, "ENVIRONMENT_PROFILES='fixture'\n")
	prompt := &testkit.Prompt{Answers: []bool{true}}
	cli.options.Prompt = prompt
	prepared, err := prepareScopedProfile(t, cli, "disable", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if code := cli.runPreparedCommand(context.Background(), prepared, false); code != 0 || len(prompt.Requests) != 1 {
		t.Fatalf("disable=%d prompts=%d %s", code, len(prompt.Requests), output)
	}
	if text := strings.Join(prompt.Requests[0].Consequences, "\n") + output.String(); strings.Count(text, "stays a full list") != 1 {
		t.Fatalf("notice is not shown once:\n%s", text)
	}
}

func TestScopedProfileGitEditIsPushedAndApplied(t *testing.T) {
	fixture, cli, _, runtime, path, output := newScopedProfileFixture(t, "SSH_PORT=2222\n")
	remote, _ := configBareSourceRepository(t, "owner-a", "")
	identity := []string{"GIT_AUTHOR_NAME=Subyard Test", "GIT_AUTHOR_EMAIL=test@invalid", "GIT_COMMITTER_NAME=Subyard Test", "GIT_COMMITTER_EMAIL=test@invalid"}
	for _, assignment := range identity {
		name, value, _ := strings.Cut(assignment, "=")
		cli.baseEnv[name] = value
	}
	source := configGitAuthoringFixture{t: t, fixture: fixture, environment: append(fixture.Environment, identity...)}
	manifest := filepath.Join(fixture.Root, "config", "commands.registry")
	registry, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(registry), "\nconfig|") {
		shipped, err := os.ReadFile(filepath.Join("..", "..", "config", "commands.registry"))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(shipped), "\n") {
			if strings.HasPrefix(line, "config|") {
				writeCLIFile(t, manifest, string(registry)+line+"\n", 0600)
			}
		}
	}
	source.run(0, "config", "sync", "connect", remote, "--host-id", "owner-a", "--checkout", filepath.Join(testkit.TempDir(t), "checkout"), "--yes")
	before := profileLevelFiles(t, path)
	for _, step := range []struct{ verb, want string }{
		{"disable", "ENVIRONMENT_PROFILES_REMOVE='fixture'\n"}, {"enable", ""},
	} {
		prepared, err := prepareScopedProfile(t, cli, step.verb, "fixture", "--scope", "shared", "--git")
		if err != nil {
			t.Fatal(err)
		}
		code := cli.runPreparedCommand(context.Background(), prepared, true)
		prepared.Close()
		if code != 0 {
			t.Fatalf("%s=%d %s", step.verb, code, output)
		}
		if got := configSourceGitOutput(t, remote, "show", "HEAD:shared/config.env"); got != step.want {
			t.Fatalf("pushed settings = %q", got)
		}
	}
	if after := profileLevelFiles(t, path); after["yard"] != before["yard"] || after["shared"] != before["shared"] {
		t.Fatalf("Git edit changed local settings: %q", after)
	}
	if strings.Join(runtime.recorded, " ") != "fixture=false fixture=true" {
		t.Fatalf("runtime records=%v", runtime.recorded)
	}
	// Local settings that change during the push stop the change before its runtime.
	prepared, err := prepareScopedProfile(t, cli, "disable", "fixture", "--scope", "shared", "--git")
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	testkit.WriteFile(t, filepath.Join(remote, "hooks", "pre-receive"), []byte("#!/bin/sh\nprintf 'LIMITS_CPU=3\\n' > "+shellquote.Word(path)+"\n"), 0o700)
	applied := len(runtime.applied)
	if code := cli.runPreparedCommand(context.Background(), prepared, true); code == 0 || len(runtime.applied) != applied ||
		!strings.Contains(output.String(), "profile configuration changed during apply; inspect status and retry") {
		t.Fatalf("changed candidate: exit=%d applied=%v %s", code, runtime.applied, output)
	}
}

func TestProvisionActivationRecordsTheRequestedLevel(t *testing.T) {
	for scope, relative := range map[config.SettingScope]string{config.ScopeHost: "config.env", config.ScopeShared: "overrides/shared/config.env", config.ScopeYard: "yards/default/config.env"} {
		t.Run(string(scope), func(t *testing.T) {
			fixture := newFixture(t, withWorkingDir(""))
			// Init writes this legacy selection to the yard file under its present name.
			yardFile := filepath.Join(fixture.Root, "state/yards/default/config.env")
			writeProfileTestFile(t, yardFile, []byte("AGENTS=''\n"), 0600)
			for _, name := range []string{"sample", "earlier"} {
				writeProvisionProfile(t, fixture.Root, name)
			}
			target := filepath.Join(fixture.Root, "state", relative)
			before, _ := os.ReadFile(target)
			writeProfileTestFile(t, target, append(before, "ENVIRONMENT_PROFILES_ADD='earlier'\n"...), 0600)
			program := fixture.New(Options{InitPlatform: newInitPlatformFixture()})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			bootstrap, err := program.setup().PrepareBootstrap(context.Background(), loaded, "sample", "provision", nil, scope)
			if err != nil {
				t.Fatal(err)
			}
			if err := bootstrap.Apply(context.Background(), program.setup()); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(target)
			if err != nil || !strings.Contains(string(content), "ENVIRONMENT_PROFILES_ADD='earlier sample'\n") {
				t.Fatalf("%s settings = %q, %v", scope, content, err)
			}
			yard, err := os.ReadFile(yardFile)
			if err != nil || !strings.Contains(string(yard), "CODING_TOOL_INTEGRATIONS=''") || strings.Contains(string(yard), "ENVIRONMENT_PROFILES") != (scope == config.ScopeYard) {
				t.Fatalf("yard settings = %q, %v", yard, err)
			}
		})
	}
}

// One host selects a profile for every machine; another leaves it out.
func TestConfigSyncAnnouncesSharedProfiles(t *testing.T) {
	author := newConfigGitAuthoringFixture(t)
	fixture := newFixture(t, withCheckoutConfig())
	peer := configGitAuthoringFixture{t: t, fixture: fixture, root: fixture.Root, environment: fixture.Environment}
	for _, root := range []string{author.root, fixture.Root} {
		writeProvisionProfile(t, root, "sample")
	}
	peer.run(0, "config", "sync", "connect", author.remote, "--host-id", "owner-b", "--yes")
	author.run(0, "config", "set", config.ProfileAddSetting, "sample", "--scope", "shared", "--git", "--yes")
	peer.run(0, "config", "sync", "pull", "--yes")
	if text := peer.stdout.String(); !strings.Contains(text, "newly selected profiles in yard default: sample; not installed yet") {
		t.Fatalf("pull does not announce the profile:\n%s", text)
	}
	selected := func(want bool) {
		t.Helper()
		loaded := loadConfigCommandContext(t, fixture.Root, fixture.Environment, "default")
		if got := strings.Contains(" "+loaded.Environment[config.ProfileListSetting]+" ", " sample "); got != want {
			t.Fatalf("sample selected=%t in %q", got, loaded.Environment[config.ProfileListSetting])
		}
	}
	selected(true)
	peer.run(0, "config", "set", config.ProfileRemoveSetting, "sample", "--scope", "host", "--local", "--yes")
	selected(false)
	peer.run(0, "config", "unset", config.ProfileRemoveSetting, "--scope", "host", "--local", "--yes")

	// Shared additions reach only yard default, also in a sync run for another yard.
	writeProfileTestFile(t, filepath.Join(fixture.ConfigHome, "yards/named/config.env"), []byte("SSH_PORT=2345\n"), 0600)
	author.run(0, "config", "unset", config.ProfileAddSetting, "--scope", "shared", "--git", "--yes")
	peer.run(0, "-Y", "named", "config", "sync", "pull", "--yes")
	selected(false)
	text := peer.stdout.String()
	if !strings.Contains(text, "no longer selected profiles in yard default: sample\n") || !strings.Contains(text, "  yard init: yard -Y default init\n") || strings.Contains(text, "yard init: yard -Y named init") {
		t.Fatalf("pull for another yard does not announce the affected one:\n%s", text)
	}
}

// A shared or host addition that yard default cannot take is no refusal when
// it is saved; the yard's own addition is.
func TestConfigSetRefusesProfilePlacementOnlyForTheYardItself(t *testing.T) {
	for scope, want := range map[string]int{"shared": 0, "host": 0, "yard": 1} {
		fixture := newFixture(t, withCheckoutConfig())
		writeProvisionProfile(t, fixture.Root, "service")
		writeProfileTestFile(t, filepath.Join(fixture.Root, "config/profiles/service/profile.conf"), []byte("PROVISION_SCOPE=dedicated\n"), 0600)
		// The yard's own addition is the last one, so the batch checks the others apart from it.
		writeProvisionProfile(t, fixture.Root, "sample")
		writeProfileTestFile(t, filepath.Join(fixture.ConfigHome, "yards/default/config.env"), []byte("ENVIRONMENT_PROFILES_ADD=sample\n"), 0600)
		result := fixture.Run(Options{}, "config", "set", config.ProfileAddSetting, "service", config.ProfileRemoveSetting, "sample", "--scope", scope, "--local", "--yes")
		if result.Code != want || want != 0 && !strings.Contains(result.Stderr, "service") {
			t.Errorf("%s addition = %d, want %d: %s", scope, result.Code, want, result.Stderr)
		}
	}
}

func TestProvisionCommandRecordsTheRequestedLevel(t *testing.T) {
	fixture := newFixture(t)
	writeProvisionProfile(t, fixture.Root, "sample")
	yardFile := filepath.Join(fixture.Root, "state/yards/default/config.env")
	writeProfileTestFile(t, yardFile, []byte("SSH_PORT=2345\n"), 0600)
	platform := convergedProvisionInit(t, fixture.Root)
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	before := profileLevelFiles(t, yardFile)
	options := Options{Incus: incus, InitPlatform: platform, AdapterRunner: &profileInstallFixture{t: t, platform: platform}}
	if result := fixture.Run(options, "provision", "sample", "--git", "--yes"); result.Code == 0 || !strings.Contains(result.Stderr, "config set ENVIRONMENT_PROFILES_ADD with --git") {
		t.Fatalf("provision --git = %d %s", result.Code, result.Stderr)
	}
	if after := profileLevelFiles(t, yardFile); !maps.Equal(after, before) {
		t.Fatalf("refusal wrote settings %q", after)
	}
	if result := fixture.Run(options, "provision", "sample", "--scope", "shared", "--yes"); result.Code != 0 {
		t.Fatalf("provision = %d %s", result.Code, result.Stderr)
	}
	before["shared"] = "ENVIRONMENT_PROFILES_ADD='sample'\n"
	if after := profileLevelFiles(t, yardFile); !maps.Equal(after, before) {
		t.Fatalf("settings = %q, want %q", after, before)
	}
}

// Init may publish only the selection that the operator approved.
func TestProvisionEndpointRefusesAnotherEffectiveSelection(t *testing.T) {
	for _, drift := range []bool{false, true} {
		program, loaded, path, _ := provisionEndpointFixture(t)
		root := program.options.RepositoryRoot
		writeProvisionProfile(t, root, "other")
		program.options.InitPlatform = convergedProvisionInit(t, root)
		writeCLIFile(t, path, "YARD_KIND=vm\nRESOURCE_RELAY_PORT=42000\n", 0o600)
		program.env = maps.Clone(program.baseEnv)
		loaded, err := program.loadContext(loaded.Context.YardName)
		if err != nil {
			t.Fatal(err)
		}
		bootstrap, err := program.setup().PrepareBootstrap(context.Background(), loaded, "sample", "provision", nil, config.ScopeYard)
		if err != nil {
			t.Fatal(err)
		}
		plan, _, err := program.profileService().PrepareProvisionEndpoint(bootstrap.Loaded, []string{"sample"}, program.provisionEndpointAddresses, nil)
		if err != nil || plan == nil {
			t.Fatalf("endpoint plan=%v err=%v", plan, err)
		}
		if err := bootstrap.Apply(context.Background(), program.setup()); err != nil {
			t.Fatal(err)
		}
		if drift {
			writeCLIFile(t, filepath.Join(root, "state", "config.env"), "ENVIRONMENT_PROFILES=other\n", 0o600)
		}
		if err := program.setup().AcceptBootstrap(plan, bootstrap); errors.Is(err, domain.ErrPlanStale) != drift || !drift && err != nil {
			t.Fatalf("drift=%t: %v", drift, err)
		}
	}
}

// While the release gate is closed, only an edit of the yard's local settings
// is a repair. No level here refuses the edit for another reason.
func TestClosedGateKeepsWiderProfileEditsOut(t *testing.T) {
	for _, flags := range [][]string{nil, {"--scope", "host"}, {"--scope", "shared"}, {"--git"}} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			harness := newRepairHarnessWith(t, func(scenario yardFailureScenario, _ string) { observeFailing(t, scenario, "default", true) })
			path := filepath.Join(harness.scenario.request.ConfigHome, "yards/default/config.env")
			writeProfileTestFile(t, path, []byte("ENVIRONMENT_PROFILES_ADD='sample'\n"), 0600)
			writeProfileTestFile(t, filepath.Join(harness.scenario.request.ConfigHome, "overrides/shared/config.env"), []byte("ENVIRONMENT_PROFILES_ADD='owned'\n"), 0600)
			before := profileLevelFiles(t, path)
			code, output := harness.run(t, func() {}, append([]string{"profile", "disable", "owned"}, flags...)...)
			changed := !maps.Equal(profileLevelFiles(t, path), before)
			if repair := flags == nil; (code == 0) != repair || changed != repair || strings.Contains(output, "release gate: ") == repair {
				t.Fatalf("code=%d changed=%t\n%s", code, changed, output)
			}
		})
	}
}

// An interrupted activation repairs only the yard's local selection.
func TestInterruptedActivationKeepsWiderProfileEditsOut(t *testing.T) {
	for _, flags := range [][]string{{"--scope", "host"}, {"--scope", "shared"}, {"--git"}} {
		_, root, home, _, environment := newActivationSelectionRepairFixture(t, activationProfileRepairAssets())
		path := filepath.Join(home, "yards/default/config.env")
		writeProfileTestFile(t, path, []byte("SSH_PORT=2222\n"), 0600)
		writeProfileTestFile(t, filepath.Join(home, "overrides/shared/config.env"), []byte("ENVIRONMENT_PROFILES_ADD='fixture-neighbor'\n"), 0600)
		before := profileLevelFiles(t, path)
		var output bytes.Buffer
		arguments := append([]string{"profile", "disable", "fixture-neighbor", "--yes"}, flags...)
		code := runAliasRepairFixture(t, Options{RepositoryRoot: root, Environment: environment, Arguments: arguments, Stdout: &output, Stderr: &output})
		if code == 0 || !strings.Contains(output.String(), "release gate: ") || !maps.Equal(profileLevelFiles(t, path), before) {
			t.Fatalf("%v: code=%d settings=%q\n%s", flags, code, profileLevelFiles(t, path), &output)
		}
	}
}

// The printed commands may carry a name that only a newer release knows.
func TestListRemovalCommandsAcceptAnUnknownName(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	path := filepath.Join(fixture.ConfigHome, "yards/default/config.env")
	writeProfileTestFile(t, path, []byte("ENVIRONMENT_PROFILES='newer'\n"), 0600)
	_, commands := loadConfigCommandContext(t, fixture.Root, fixture.Environment, "default").ProfileListRemoval()
	for _, command := range commands {
		arguments := strings.Fields(strings.ReplaceAll(command, "'", ""))[1:]
		if result := fixture.Run(Options{}, append(arguments, "--yes")...); result.Code != 0 {
			t.Fatalf("%q = %d %s", command, result.Code, result.Stderr)
		}
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "ENVIRONMENT_PROFILES_ADD='newer'\n" {
		t.Fatalf("settings = %q, %v", content, err)
	}
}

func TestGitAuthoringMessageNamesEachAction(t *testing.T) {
	request := func(action, name string) settings.Request {
		return settings.Request{Action: action, Name: name, Scope: config.ScopeShared}
	}
	for want, requests := range map[string][]settings.Request{
		"set A, B in shared settings":       {request("set", "A"), request("set", "B")},
		"unset A, set B in shared settings": {request("unset", "A"), request("set", "B")},
	} {
		if got := settings.GitAuthoringMessage(requests); got != want {
			t.Errorf("message = %q, want %q", got, want)
		}
	}
}

func TestOwnerQueriesExplainProfileLevels(t *testing.T) {
	fixture, _, _, _ := newOwnerQueryFixture(t)
	yardFile := filepath.Join(fixture.Root, "state/yards/default/config.env")
	shared := filepath.Join(fixture.Root, "state", config.GitSettingsRelativePath, "overrides/shared/config.env")
	profiles := func(git, yard string) (map[string][2]string, *rpcHandler) {
		writeProfileTestFile(t, shared, []byte(git), 0600)
		writeProfileTestFile(t, yardFile, []byte(yard), 0600)
		program := fixture.New(Options{Incus: lifecycleIncus(), AdapterRunner: &testkit.ScriptedAdapter{}})
		loaded, err := program.loadContext("default")
		if err != nil {
			t.Fatal(err)
		}
		handler := &rpcHandler{cli: program, loaded: loaded}
		list, err := handler.profileList(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		reasons := map[string][2]string{}
		for _, entry := range list.Profiles {
			reasons[entry.Name] = [2]string{entry.Reason, entry.SourceGroup}
		}
		return reasons, handler
	}
	got, handler := profiles("ENVIRONMENT_PROFILES_ADD='legacy'\n", "ENVIRONMENT_PROFILES_ADD='resource-only'\nENVIRONMENT_PROFILES_REMOVE='selected'\n")
	for name, want := range map[string][2]string{"legacy": {"Git-fallback", "Git settings"}, "resource-only": {"explicit-selection", "local overrides"}, "selected": {"excluded-by-removal", "local overrides"}} {
		if got[name] != want {
			t.Errorf("profile %s = %q, want %q", name, got[name], want)
		}
	}
	settings, err := handler.settingsList()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, setting := range settings.Settings {
		if setting.Value != nil {
			values[setting.Name] = *setting.Value
		}
	}
	if values[config.ProfileAddSetting] != "legacy resource-only" || values[config.ProfileRemoveSetting] != "selected" {
		t.Errorf("combined settings = %q, %q", values[config.ProfileAddSetting], values[config.ProfileRemoveSetting])
	}
	if got, _ := profiles("", "ENVIRONMENT_PROFILES_ADD='legacy'\n"); got["selected"][0] != "declared-default" || got["resource-only"][0] != "selection-absent" {
		t.Errorf("reasons beside an addition = %q", got)
	}
}
