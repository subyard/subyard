package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

type configSSHFixture struct {
	*configGitAuthoringFixture
	publisher, log, ssh string
}

type configSSHEvent struct {
	kind, host, detail string
}

func newConfigSSHFixture(t *testing.T, extra ...string) *configSSHFixture {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	return newConfigSSHFixtureFrom(t, root, environment, extra...)
}

func newConfigSSHFixtureFrom(t *testing.T, root string, environment []string, extra ...string) *configSSHFixture {
	t.Helper()
	var home, configHome string
	for _, entry := range environment {
		if value, found := strings.CutPrefix(entry, "HOME="); found {
			home = value
		}
		if value, found := strings.CutPrefix(entry, "SUBYARD_CONFIG_HOME="); found {
			configHome = value
		}
	}
	remote, publisher := configBareSourceRepository(t, "owner-a", "# Preserve source records\nDEV_UID=2297\nDEV_SUDO=no\n")
	bin, ssh, log := testkit.WriteFakeSSH(t)
	environment = append(environment, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SUBYARD_TEST_SSH_LOG="+log, testkit.SSHWatchdogRace,
		"GIT_AUTHOR_NAME=Subyard Test", "GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=Subyard Test", "GIT_COMMITTER_EMAIL=test@invalid")
	f := &configSSHFixture{configGitAuthoringFixture: &configGitAuthoringFixture{t: t, root: root, home: home,
		configHome: configHome, remote: remote, environment: environment}, publisher: publisher, log: log, ssh: ssh}
	f.run(0, "config", "sync", "connect", "ssh://config.invalid"+remote, "--host-id", "owner-a", "--yes")
	f.environment = append(f.environment, extra...)
	f.events()
	return f
}

// events returns and resets the transport events since the last call.
func (f *configSSHFixture) events() []configSSHEvent {
	f.t.Helper()
	content, err := os.ReadFile(f.log)
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	if err := os.Remove(f.log); err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return parseConfigSSHEvents(string(content))
}

func parseConfigSSHEvents(content string) []configSSHEvent {
	var events []configSSHEvent
	for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 {
			event := configSSHEvent{kind: fields[0], host: fields[1]}
			if len(fields) == 3 {
				event.detail = fields[2]
			}
			events = append(events, event)
		}
	}
	return events
}

// connections drops configuration probes, which open no connection.
func connections(events []configSSHEvent) []configSSHEvent {
	return slices.DeleteFunc(slices.Clone(events), func(event configSSHEvent) bool { return event.kind == "probe" })
}

// assertShared requires one authentication, reuse for every later connection,
// and a closed master whose private directory no longer exists.
func (f *configSSHFixture) assertShared(label string, count int) {
	f.t.Helper()
	events := connections(f.events())
	var kinds []string
	for _, event := range events {
		kinds = append(kinds, event.kind)
	}
	want := []string{"auth"}
	for range count - 1 {
		want = append(want, "reuse")
	}
	want = append(want, "exit")
	if !slices.Equal(kinds, want) {
		f.t.Fatalf("%s: SSH events %v, want %v", label, kinds, want)
	}
	control := events[0].detail
	for _, event := range events {
		host := "config.invalid"
		if event.kind == "exit" {
			host = "subyard-config-git"
		}
		if event.host != host || event.detail != control || !strings.HasPrefix(filepath.Base(filepath.Dir(control)), "sy-git-ssh-") {
			f.t.Fatalf("%s: unexpected SSH event %#v", label, event)
		}
	}
	if _, err := os.Lstat(filepath.Dir(control)); !os.IsNotExist(err) {
		f.t.Fatalf("%s: private control directory remains: %v", label, err)
	}
	if live := testkit.SSHMasters(f.t, f.log); len(live) != 0 {
		f.t.Fatalf("%s: masters still running: %v", label, live)
	}
}

// assertUnshared requires separate authentications without a Subyard master.
func (f *configSSHFixture) assertUnshared(label string, count int) {
	f.t.Helper()
	events := connections(f.events())
	if len(events) != count {
		f.t.Fatalf("%s: SSH events %#v, want %d unshared connections", label, events, count)
	}
	for _, event := range events {
		if event.kind != "auth" || event.detail != "" {
			f.t.Fatalf("%s: Subyard changed the operator's SSH selection: %#v", label, events)
		}
	}
}

func (f *configSSHFixture) commitCount() string {
	return strings.TrimSpace(configSourceGitOutput(f.t, f.remote, "rev-list", "--count", "HEAD"))
}

func (f *configSSHFixture) runWithPrompt(prompt *callbackPrompt, arguments ...string) (int, string) {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	program := mustNew(f.t, Options{RepositoryRoot: f.root, Program: "yard", Prompt: prompt, Environment: f.environment,
		WorkingDir: f.root, Stdout: &stdout, Stderr: &stderr, Arguments: arguments})
	return program.Run(context.Background()), stdout.String() + stderr.String()
}

func (f *configSSHFixture) publishRemoteChange(content string) {
	f.t.Helper()
	runConfigSyncGit(f.t, f.publisher, "pull", "-q", "--rebase")
	writeConfigCommandFile(f.t, filepath.Join(f.publisher, "shared", "config.env"), content)
	commitConfigSource(f.t, f.publisher, "remote change")
	runConfigSyncGit(f.t, f.publisher, "push", "-q")
}

func TestConfigGitSSHAuthenticatesOncePerCommand(t *testing.T) {
	f := newConfigSSHFixture(t)
	before := f.commitCount()
	f.run(0, "config", "set", "GIT_USER_NAME", "Subyard Operator", "GIT_USER_EMAIL", "operator@example.invalid",
		"--scope", "shared", "--git", "--yes")
	// Plan fetch, the post-consent upstream recheck, and push.
	f.assertShared("config set --git", 3)
	if after := f.commitCount(); after != "2" || before != "1" {
		t.Fatalf("commits before=%s after=%s, want one new commit", before, after)
	}
	versioned := configSourceGitOutput(t, f.remote, "show", "HEAD:shared/config.env")
	if versioned != "GIT_USER_NAME='Subyard Operator'\nGIT_USER_EMAIL='operator@example.invalid'\n" {
		t.Fatalf("shared settings: %q", versioned)
	}
	message := strings.TrimSpace(configSourceGitOutput(t, f.remote, "log", "-1", "--format=%s"))
	if message != "set GIT_USER_NAME, GIT_USER_EMAIL in shared settings" {
		t.Fatalf("commit message: %q", message)
	}
	f.assertSetting("GIT_USER_EMAIL", "operator@example.invalid")

	// A converged pull fetches once to plan and makes no further request.
	f.run(0, "config", "sync", "pull", "--yes")
	f.assertShared("converged config sync pull", 1)

	f.publishRemoteChange("GIT_USER_NAME='Remote Operator'\n")
	f.run(0, "config", "sync", "pull", "--yes")
	f.assertShared("changing config sync pull", 2)
	f.assertSetting("GIT_USER_NAME", "Remote Operator")
}

func TestConfigGitSSHKeepsStaleUpstreamGuardAndClosesOnFailure(t *testing.T) {
	f := newConfigSSHFixture(t)
	prompt := &callbackPrompt{callback: func() { f.publishRemoteChange("E2E_VM_CPU=3\n") }}
	code, output := f.runWithPrompt(prompt, "config", "set", "DEV_UID", "2302", "--scope", "host", "--git")
	if code != 1 || !strings.Contains(output, "operation plan is stale: upstream changed after preview") {
		t.Fatalf("concurrent remote change: code=%d output=%s", code, output)
	}
	f.assertShared("rejected config set --git", 2)
	if versioned := configSourceGitOutput(t, f.remote, "show", "HEAD:hosts/owner-a/config.env"); strings.Contains(versioned, "2302") {
		t.Fatalf("rejected change was pushed: %q", versioned)
	}
}

func TestConfigGitSSHKeepsStaleRemoteURLGuard(t *testing.T) {
	f := newConfigSSHFixture(t)
	checkout := filepath.Join(f.home, ".local", "share", "subyard-config")
	prompt := &callbackPrompt{callback: func() {
		runConfigSyncGit(t, checkout, "remote", "set-url", "origin", "ssh://other.invalid"+f.remote)
	}}
	code, output := f.runWithPrompt(prompt, "config", "set", "DEV_UID", "2302", "--scope", "host", "--git")
	if code != 1 || !strings.Contains(output, "operation plan is stale: registered upstream changed after preview") {
		t.Fatalf("remote URL change: code=%d output=%s", code, output)
	}
	f.assertShared("rejected config set --git", 1)
}

type configGitPorts struct {
	NativePorts
	git ports.ConfigGit
}

func (native configGitPorts) Settings() settings.Native { return settings.Native{Git: native.git} }

// sharedRemotes keeps the remotes whose SSH connection a command would share.
type sharedRemotes struct {
	ports.ConfigGit
	remotes []ports.GitRemote
}

func (git *sharedRemotes) Share(_ context.Context, _ string, _ map[string]string, _ io.Writer, remotes []ports.GitRemote) ports.GitConnection {
	git.remotes = remotes
	return nil
}

func useConfigGit(t *testing.T, git ports.ConfigGit) {
	previous := defaultNativePorts
	defaultNativePorts = configGitPorts{previous, git}
	t.Cleanup(func() { defaultNativePorts = previous })
}

func TestConfigGitSSHTerminatesOnlyItsMasterThatDoesNotExit(t *testing.T) {
	useConfigGit(t, hostruntime.ConfigGit{ExitWait: time.Second})
	f := newConfigSSHFixture(t, "SUBYARD_TEST_SSH_STALL_EXIT=1")
	var decoys []*exec.Cmd
	prompt := &callbackPrompt{callback: func() {
		content, err := os.ReadFile(f.log)
		if err != nil {
			t.Fatal(err)
		}
		events := connections(parseConfigSSHEvents(string(content)))
		decoys = testkit.StartSSHDecoys(t, filepath.Dir(events[0].detail))
	}}
	if code, output := f.runWithPrompt(prompt, "config", "set", "GIT_USER_NAME", "Subyard Operator", "--scope", "shared", "--git"); code != 0 {
		t.Fatalf("config set --git: code=%d output=%s", code, output)
	}
	f.assertShared("stalled master exit", 3)
	testkit.AssertSSHDecoysRunning(t, decoys)
}

func TestConfigGitCommandsBoundDescendantOutput(t *testing.T) {
	useConfigGit(t, hostruntime.ConfigGit{WaitDelay: 300 * time.Millisecond})
	f := newConfigSSHFixture(t, "SUBYARD_TEST_SSH_HOLD_STDERR=1")
	t.Cleanup(func() {
		content, _ := os.ReadFile(f.log + ".holders")
		for _, field := range strings.Fields(string(content)) {
			var pid int
			if _, err := fmt.Sscan(field, &pid); err == nil {
				cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
				if bytes.Equal(cmdline, []byte("sleep\x0020\x00")) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
	start := time.Now()
	f.run(0, "config", "sync", "pull", "--yes")
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("a descendant holding standard error delayed the command for %v", elapsed)
	}
	if holders, err := os.ReadFile(f.log + ".holders"); err != nil || len(holders) == 0 {
		t.Fatalf("the fixture started no descendant: %v", err)
	}
}

func TestConfigGitSSHKeepsOperatorServerAlive(t *testing.T) {
	for _, test := range []struct {
		extra []string
		want  string
	}{{nil, "15\n"}, {[]string{"SUBYARD_TEST_SSH_ALIVE=30"}, "\n"}} {
		f := newConfigSSHFixture(t, test.extra...)
		f.run(0, "config", "sync", "pull", "--yes")
		f.assertShared("config sync pull", 1)
		if alive, err := os.ReadFile(f.log + ".alive"); err != nil || string(alive) != test.want {
			t.Fatalf("%v: master ServerAliveInterval %q, %v; want %q", test.extra, alive, err, test.want)
		}
	}
}

func TestConfigGitSSHRespectsOperatorSSHChoice(t *testing.T) {
	for _, test := range []struct {
		name  string
		extra func(*configSSHFixture) []string
	}{
		{"environment command", func(f *configSSHFixture) []string { return []string{"GIT_SSH_COMMAND=" + f.ssh} }},
		{"Git configuration", func(*configSSHFixture) []string {
			return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.sshCommand", "GIT_CONFIG_VALUE_0=ssh"}
		}},
		{"OpenSSH master", func(*configSSHFixture) []string { return []string{"SUBYARD_TEST_SSH_CONTROLMASTER=auto"} }},
		{"OpenSSH control path", func(*configSSHFixture) []string {
			return []string{"SUBYARD_TEST_SSH_CONTROLPATH=~/.ssh/control-%C"}
		}},
		{"OpenSSH push command master", func(*configSSHFixture) []string {
			return []string{"SUBYARD_TEST_SSH_MATCH_COMMAND=git-receive-pack", "SUBYARD_TEST_SSH_MATCH_CONTROLMASTER=auto"}
		}},
		{"OpenSSH push command identity", func(*configSSHFixture) []string {
			return []string{"SUBYARD_TEST_SSH_MATCH_COMMAND=git-receive-pack", "SUBYARD_TEST_SSH_MATCH_IDENTITY=~/.ssh/deploy"}
		}},
		// A configured program changes the remote command OpenSSH matches.
		{"Git upload program", func(*configSSHFixture) []string {
			return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=remote.origin.uploadpack", "GIT_CONFIG_VALUE_0=git-upload-pack"}
		}},
		{"Git receive program", func(*configSSHFixture) []string {
			return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=remote.origin.receivepack", "GIT_CONFIG_VALUE_0=git-receive-pack"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newConfigSSHFixture(t)
			f.environment = append(f.environment, test.extra(f)...)
			f.run(0, "config", "set", "GIT_USER_NAME", "Subyard Operator", "--scope", "shared", "--git", "--yes")
			f.assertUnshared("config set --git", 3)
		})
	}
}

func TestConfigGitSSHProbesAsGitInvokesEachCommand(t *testing.T) {
	// A push-only Match command block does not affect a pull, which runs only
	// git-upload-pack, so the pull still shares its connection.
	f := newConfigSSHFixture(t, "SUBYARD_TEST_SSH_MATCH_COMMAND=git-receive-pack", "SUBYARD_TEST_SSH_MATCH_CONTROLMASTER=auto")
	f.publishRemoteChange("GIT_USER_NAME='Remote Operator'\n")
	f.run(0, "config", "sync", "pull", "--yes")
	content, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	if probes := slices.DeleteFunc(parseConfigSSHEvents(string(content)), func(event configSSHEvent) bool { return event.kind != "probe" }); !slices.Equal(probes,
		[]configSSHEvent{{"probe", "config.invalid", "git-upload-pack"}}) {
		t.Fatalf("pull probes: %#v", probes)
	}
	f.assertShared("config sync pull", 2)
}

func TestConfigGitSSHUsesEffectiveRemoteURL(t *testing.T) {
	f := newConfigSSHFixture(t)
	f.environment = append(f.environment, "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url.ssh://rewritten.invalid/.insteadOf", "GIT_CONFIG_VALUE_0=ssh://config.invalid/")
	// The registration identity check refuses a rewritten upstream before any
	// connection; the sharing decision already probes the rewritten host.
	f.run(1, "config", "sync", "pull", "--yes")
	if events := f.events(); !slices.Equal(events, []configSSHEvent{{"probe", "rewritten.invalid", "git-upload-pack"}}) {
		t.Fatalf("rewritten upstream: %#v", events)
	}

	checkout := filepath.Join(testkit.SocketDir(t), "checkout")
	runConfigSyncGit(t, filepath.Dir(checkout), "init", "-q", "-b", "main", checkout)
	runConfigSyncGit(t, checkout, "remote", "add", "origin", "https://alias.invalid/config.git")
	runConfigSyncGit(t, checkout, "config", "branch.main.remote", "origin")
	runConfigSyncGit(t, checkout, "config", "branch.main.merge", "refs/heads/main")
	runConfigSyncGit(t, checkout, "fetch", "-q", f.remote, "main")
	runConfigSyncGit(t, checkout, "reset", "-q", "--hard", "FETCH_HEAD")
	runConfigSyncGit(t, checkout, "update-ref", "refs/remotes/origin/main", "HEAD")
	shared := &sharedRemotes{ConfigGit: hostruntime.ConfigGit{}}
	useConfigGit(t, shared)
	loaded := config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{ConfigHome: filepath.Join(filepath.Dir(checkout), "config")}}}
	if err := configsync.RegisterSourceOrigin(loaded.Context.Paths.ConfigHome, checkout, ""); err != nil {
		t.Fatal(err)
	}
	program := mustNew(t, Options{RepositoryRoot: f.root, Program: "yard", Environment: append(slices.Clone(f.environment),
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=url.ssh://fetch.invalid/.insteadOf", "GIT_CONFIG_VALUE_0=https://alias.invalid/",
		"GIT_CONFIG_KEY_1=url.git@push.invalid:.pushInsteadOf", "GIT_CONFIG_VALUE_1=https://alias.invalid/"),
		WorkingDir: f.root, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	program.settingsService().ShareRegisteredGit(context.Background(), loaded, true)
	if remotes := shared.remotes; !slices.Equal(remotes, []ports.GitRemote{
		{URL: "ssh://fetch.invalid/config.git", Program: "git-upload-pack"}, {URL: "git@push.invalid:config.git", Program: "git-receive-pack"},
	}) {
		t.Fatalf("effective remotes %#v", remotes)
	}

	runConfigSyncGit(t, checkout, "config", "remote.origin.pushurl", "git@push.invalid:/srv/private config.git")
	program.settingsService().ShareRegisteredGit(context.Background(), loaded, true)
	if remotes := shared.remotes; len(remotes) != 2 || remotes[1] != (ports.GitRemote{URL: "git@push.invalid:/srv/private config.git", Program: "git-receive-pack"}) {
		t.Fatalf("push URL with a space: %#v", remotes)
	}
}

func TestConfigSetSeveralGitPairsReportsEveryRefusal(t *testing.T) {
	f := newConfigSSHFixture(t)
	f.run(2, "config", "set", "GIT_USER_NAME", "One", "GIT_USER_EMAIL", "--scope", "shared", "--git")
	if !strings.Contains(f.stderr.String(), "expects SETTING VALUE pairs") {
		t.Fatalf("odd arguments: %s", f.stderr.String())
	}
	f.run(2, "config", "set", "UNKNOWN_SETTING", "1", "SSH_PORT", "2222", "GIT_USER_NAME", "One", "GIT_USER_NAME", "Two",
		"--scope", "shared", "--git", "--yes")
	for _, refusal := range []string{"UNKNOWN_SETTING", "SSH_PORT", "GIT_USER_NAME and GIT_USER_NAME assign the same setting"} {
		if !strings.Contains(f.stderr.String(), refusal) {
			t.Fatalf("missing refusal %q: %s", refusal, f.stderr.String())
		}
	}
	f.run(2, "config", "set", "DEV_UID", "2297", "DEV_UID", "invalid", "--scope", "host", "--git", "--yes")
	if !strings.Contains(f.stderr.String(), "DEV_UID and DEV_UID assign the same setting") ||
		!strings.Contains(f.stderr.String(), "DEV_UID (scalar settings): invalid integer value") {
		t.Fatalf("duplicate and invalid value: %s", f.stderr.String())
	}
	if events := f.events(); len(events) != 0 {
		t.Fatalf("refused pairs contacted the remote: %#v", events)
	}
}

// Profile-only settings are refused in every pair of a multi-setting Git set,
// all reported together in the stable refusal order, and refused for a local set. An unset still
// removes a persisted one from the versioned source.
func TestConfigSetSeveralPairsRefusesProfileOnlySettings(t *testing.T) {
	f := newConfigSSHFixture(t)
	f.run(2, "config", "set", "YARD_DEVICES", "kvm", "--scope", "host", "--local", "--yes")
	if !strings.Contains(f.stderr.String(), "YARD_DEVICES is declared only by environment profiles") {
		t.Fatalf("local profile-only set: %s", f.stderr.String())
	}
	f.run(2, "config", "set", "YARD_DEVICES", "kvm", "GIT_USER_NAME", "One", "YARD_CAPS", "fuse", "--scope", "shared", "--git", "--yes")
	output := f.stderr.String()
	devices := strings.Index(output, "YARD_DEVICES is declared only by environment profiles")
	caps := strings.Index(output, "YARD_CAPS is declared only by environment profiles")
	if caps < 0 || devices < caps || strings.Contains(output, "GIT_USER_NAME:") {
		t.Fatalf("multi-setting profile-only refusals: %s", output)
	}
	if events := f.events(); len(events) != 0 {
		t.Fatalf("refused pairs contacted the remote: %#v", events)
	}

	f.publishRemoteChange("GIT_USER_NAME='Remote Operator'\nYARD_DEVICES=kvm\n")
	f.run(0, "config", "sync", "pull", "--yes")
	f.run(0, "config", "unset", "YARD_DEVICES", "--scope", "shared", "--git", "--yes")
	if versioned := configSourceGitOutput(t, f.remote, "show", "HEAD:shared/config.env"); versioned != "GIT_USER_NAME='Remote Operator'\n" {
		t.Fatalf("git unset of a profile-only setting left %q", versioned)
	}
}

// withSyntheticYardTemplate replaces the shipped configuration directory with
// an exact-mode copy whose only yard template is a synthetic one that forbids
// coding tools.
func withSyntheticYardTemplate(t *testing.T, root string, environment []string) {
	t.Helper()
	configDir := ""
	for _, entry := range environment {
		if value, found := strings.CutPrefix(entry, "SUBYARD_CONFIG_DIR="); found {
			configDir = value
		}
	}
	if err := os.Remove(configDir); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "config")
	profiles := filepath.Join(source, "yards", "profiles")
	err := filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != profiles && strings.HasPrefix(path, profiles+string(filepath.Separator)) {
			return nil
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(configDir, relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if err := os.Mkdir(target, 0o700); err != nil {
				return err
			}
			return os.Chmod(target, info.Mode().Perm())
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		testkit.WriteFile(t, target, content, info.Mode().Perm())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(configDir, "yards", "profiles", "no-tools.env"), []byte("ALLOWS_CODING_TOOLS=false\n"), 0o644)
}

func TestConfigSetSeveralPairsValidatesCombinedTarget(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root := fixture.Root
	environment := withPreparedYardTemplate(t, fixture)
	f := newConfigSSHFixtureFrom(t, root, environment)
	f.run(0, "config", "set", "YARD_TEMPLATE", "no-tools", "--scope", "yard", "--git", "--yes")
	// The current template forbids coding tools; the combined target clears it.
	f.run(0, "config", "set", "YARD_TEMPLATE", "", "CODING_TOOL_INTEGRATIONS", "codex", "--scope", "yard", "--git", "--yes")
	versioned := configSourceGitOutput(t, f.remote, "show", "HEAD:hosts/owner-a/yards/default/config.env")
	if !strings.Contains(versioned, "YARD_TEMPLATE=''") || !strings.Contains(versioned, "CODING_TOOL_INTEGRATIONS='codex'") {
		t.Fatalf("combined yard settings: %q", versioned)
	}
	// The reverse combination is refused by the new template, before any connection.
	f.events()
	f.run(2, "config", "set", "YARD_TEMPLATE", "no-tools", "CODING_TOOL_INTEGRATIONS", "codex", "--scope", "yard", "--git", "--yes")
	if !strings.Contains(f.stderr.String(), "yard role forbids non-empty CODING_TOOL_INTEGRATIONS") {
		t.Fatalf("combined refusal: %s", f.stderr.String())
	}
	if events := f.events(); len(events) != 0 {
		t.Fatalf("refused pairs contacted the remote: %#v", events)
	}
}

func TestConfigSetGitBatchRefusesNonliteralSource(t *testing.T) {
	f := newConfigSSHFixture(t)
	checkout := filepath.Join(f.home, ".local/share/subyard-config")
	const relative = "shared/config.env"
	const original = "# existing source\nGIT_USER_EMAIL=\"${GIT_USER_NAME:=original}@example.invalid\"\n"
	writeConfigCommandFile(t, filepath.Join(checkout, relative), original)
	commitConfigSource(t, checkout, "Existing nonliteral configuration")
	runConfigSyncGit(t, checkout, "push", "--quiet", f.remote, "HEAD")
	head := f.commitCount()
	localHead := configSourceGitOutput(t, checkout, "rev-parse", "HEAD")
	f.run(1, "config", "set", "GIT_USER_NAME", "Janet", "GIT_USER_EMAIL", "new@example.invalid", "--scope", "shared", "--git", "--yes")
	output := f.stderr.String()
	if !strings.Contains(output, relative+":2: GIT_USER_EMAIL") || !strings.Contains(output, "only literal values") || strings.Contains(output, "original") {
		t.Fatalf("Git authoring lost the source refusal: %s", output)
	}
	if f.commitCount() != head || configSourceGitOutput(t, checkout, "rev-parse", "HEAD") != localHead ||
		string(mustReadConfigFixture(t, filepath.Join(checkout, relative))) != original {
		t.Fatal("refused Git edit changed the source or published a commit")
	}
}
