package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/testkit"
)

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
				{"enable", "ENVIRONMENT_PROFILES_REMOVE=''\n"}, // the default applies again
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
		_, cli, _, _, _, output := newScopedProfileFixture(t, content)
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
	if text := list("ENVIRONMENT_PROFILES_REMOVE=fixture\n"); strings.Contains(text, unset) || !strings.Contains(text, "removed by ENVIRONMENT_PROFILES_REMOVE (yard scope") || !strings.Contains(text, "reason=excluded-by-removal") {
		t.Fatalf("list does not explain the removal:\n%s", text)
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
		{"disable", "ENVIRONMENT_PROFILES_REMOVE='fixture'\n"}, {"enable", "ENVIRONMENT_PROFILES_REMOVE=''\n"},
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
}

func TestProvisionActivationRecordsTheRequestedLevel(t *testing.T) {
	for scope, relative := range map[config.SettingScope]string{config.ScopeHost: "config.env", config.ScopeShared: "overrides/shared/config.env"} {
		t.Run(string(scope), func(t *testing.T) {
			fixture := newFixture(t, withWorkingDir(""))
			for _, name := range []string{"sample", "earlier"} {
				writeProvisionProfile(t, fixture.Root, name)
			}
			target := filepath.Join(fixture.Root, "state", relative)
			writeProfileTestFile(t, target, []byte("ENVIRONMENT_PROFILES_ADD='earlier'\n"), 0600)
			program := fixture.New(Options{InitPlatform: newInitPlatformFixture()})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			bootstrap, err := program.prepareProfileBootstrap(context.Background(), loaded, "sample", "provision", nil, scope)
			if err != nil {
				t.Fatal(err)
			}
			if err := bootstrap.apply(context.Background(), program); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(target)
			if err != nil || string(content) != "ENVIRONMENT_PROFILES_ADD='earlier sample'\n" {
				t.Fatalf("%s settings = %q, %v", scope, content, err)
			}
			yard, err := os.ReadFile(filepath.Join(fixture.Root, "state/yards/default/config.env"))
			if err == nil && strings.Contains(string(yard), "ENVIRONMENT_PROFILES") || err != nil && !os.IsNotExist(err) {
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
}
