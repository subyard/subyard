package hostruntime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newConfigGitRemote serves one repository over the fake SSH client.
func newConfigGitRemote(t *testing.T) (remote string, environment map[string]string, log string) {
	t.Helper()
	bin, _, log := testkit.WriteFakeSSH(t)
	root := testkit.TempDir(t)
	repository := filepath.Join(root, "remote")
	for _, arguments := range [][]string{{"init", "-q", "-b", "main", repository},
		{"-C", repository, "-c", "user.name=Subyard Test", "-c", "user.email=test@invalid", "commit", "-q", "--allow-empty", "-m", "initial"}} {
		if output, err := exec.Command("git", arguments...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", arguments, err, output)
		}
	}
	return "ssh://config.invalid" + repository, map[string]string{"HOME": root, "SUBYARD_TEST_SSH_LOG": log, "GORACE": "atexit_sleep_ms=0",
		"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH")}, log
}

func shareConfigGit(t *testing.T, git ConfigGit, environment map[string]string, remote string) *configGitSSHSession {
	t.Helper()
	connection, _ := git.Share(context.Background(), "/", environment, nil, []settings.GitRemote{{URL: remote, Program: "git-upload-pack"}}).(*configGitSSHSession)
	if connection == nil {
		t.Fatal("no shared session")
	}
	return connection
}

func lsRemote(t *testing.T, git ConfigGit, environment map[string]string, connection *configGitSSHSession, remote string) {
	t.Helper()
	if _, stderr, err := git.Run(context.Background(), settings.GitCommand{Directory: "/", Arguments: []string{"ls-remote", remote},
		Environment: environment, Connection: connection}); err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
}

func TestConfigGitSSHTerminatesMasterAfterWatchdogLoss(t *testing.T) {
	remote, environment, log := newConfigGitRemote(t)
	git := ConfigGit{}
	connection := shareConfigGit(t, git, environment, remote)
	lsRemote(t, git, environment, connection, remote)
	if live := testkit.SSHMasters(t, log); len(live) != 1 {
		t.Fatalf("masters %v, want one", live)
	}
	if err := connection.watchdog.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-connection.done
	connection.Close()
	if live := testkit.SSHMasters(t, log); len(live) != 0 {
		t.Fatalf("masters survived watchdog loss: %v", live)
	}
	if _, err := os.Lstat(connection.directory); !os.IsNotExist(err) {
		t.Fatalf("private control directory remains: %v", err)
	}
}

func TestConfigGitSSHClosesPromptly(t *testing.T) {
	remote, environment, log := newConfigGitRemote(t)
	git := ConfigGit{}
	connection := shareConfigGit(t, git, environment, remote)
	lsRemote(t, git, environment, connection, remote)
	start := time.Now()
	connection.Close()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("closing a responsive master took %v", elapsed)
	}
	if live := testkit.SSHMasters(t, log); len(live) != 0 {
		t.Fatalf("masters still running: %v", live)
	}
}

func TestConfigGitSSHWithoutRegisteredWatchdogClosesNormally(t *testing.T) {
	configGitSSHWatchdogRegistered = false
	t.Cleanup(RegisterConfigGitSSHWatchdog)
	remote, environment, log := newConfigGitRemote(t)
	git := ConfigGit{}
	connection := shareConfigGit(t, git, environment, remote)
	if connection.watchdog != nil {
		t.Fatalf("an unregistered program must share without a watchdog: %#v", connection)
	}
	lsRemote(t, git, environment, connection, remote)
	connection.Close()
	if live := testkit.SSHMasters(t, log); len(live) != 0 {
		t.Fatalf("masters still running: %v", live)
	}
	if _, err := os.Lstat(connection.directory); !os.IsNotExist(err) {
		t.Fatalf("private control directory remains: %v", err)
	}
}

func TestConfigGitSSHSharesOnlyIdenticalConfigurationPerSocket(t *testing.T) {
	bin, _, log := testkit.WriteFakeSSH(t)
	for _, test := range []struct {
		aliases string
		shared  bool
	}{
		// Both aliases resolve to one host and so to one control socket.
		{"ro=config.invalid:/keys/ro rw=config.invalid:/keys/rw", false},
		{"ro=config.invalid:/keys/same rw=config.invalid:/keys/same", true},
		{"ro=one.invalid:/keys/ro rw=two.invalid:/keys/rw", true},
	} {
		environment := map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"),
			"SUBYARD_TEST_SSH_LOG": log, "SUBYARD_TEST_SSH_ALIASES": test.aliases}
		fetch, _ := configGitSSHEndpointFor("ro:config.git", "git-upload-pack")
		push, _ := configGitSSHEndpointFor("rw:config.git", "git-receive-pack")
		if shared, _ := (ConfigGit{}).sshUnmultiplexed(context.Background(), filepath.Join(bin, "ssh"),
			environment, []configGitSSHEndpoint{fetch, push}); shared != test.shared {
			t.Errorf("%s: shared=%t, want %t", test.aliases, shared, test.shared)
		}
	}
}

func TestConfigGitSSHEndpoint(t *testing.T) {
	for remote, want := range map[string]*configGitSSHEndpoint{
		"ssh://git@config.invalid:2222/srv/config.git": {[]string{"-p", "2222", "-l", "git", "config.invalid"}, "git-upload-pack '/srv/config.git'"},
		"git+ssh://config.invalid/~owner/it's!.git":    {[]string{"config.invalid"}, `git-upload-pack '~owner/it'\''s'\!'.git'`},
		"git@config.invalid:owner/config.git":          {[]string{"-l", "git", "config.invalid"}, "git-upload-pack 'owner/config.git'"},
		"config-alias:config.git":                      {[]string{"config-alias"}, "git-upload-pack 'config.git'"},
		"ssh://fetch.invalid/config.git":               {[]string{"fetch.invalid"}, "git-upload-pack '/config.git'"},
		"git@push.invalid:/srv/private config.git":     {[]string{"-l", "git", "push.invalid"}, "git-upload-pack '/srv/private config.git'"},
		"https://config.invalid/owner/config.git":      nil,
		"file:///srv/config.git":                       nil,
		"/srv/config.git":                              nil,
		"ssh://-oProxyCommand=false/config.git":        nil,
		"[::1]:config.git":                             nil,
	} {
		got, ok := configGitSSHEndpointFor(remote, "git-upload-pack")
		if ok != (want != nil) || want != nil && (!slices.Equal(got.destination, want.destination) || got.command != want.command) {
			t.Errorf("%s: got %#v %v, want %#v", remote, got, ok, want)
		}
	}
}

// TestConfigGitSSHHelperProcess owns a shared session with a recorded master
// until it is killed.
func TestConfigGitSSHHelperProcess(t *testing.T) {
	if os.Getenv("SUBYARD_TEST_SSH_HELPER") != "1" {
		t.Skip("helper process")
	}
	git, environment := ConfigGit{ExitWait: time.Second}, map[string]string{}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		environment[name] = value
	}
	remote := os.Getenv("SUBYARD_TEST_SSH_REMOTE")
	connection := shareConfigGit(t, git, environment, remote)
	lsRemote(t, git, environment, connection, remote)
	if len(connection.masters) != 1 {
		t.Fatalf("recorded masters %v", connection.masters)
	}
	fmt.Println("session", connection.directory)
	time.Sleep(time.Minute)
}

func TestConfigGitSSHClosesOnlyItsMasterWhenOwnerIsKilled(t *testing.T) {
	for _, stall := range []bool{false, true} {
		t.Run(fmt.Sprintf("stalled exit %t", stall), func(t *testing.T) {
			remote, environment, log := newConfigGitRemote(t)
			helper := exec.Command(os.Args[0], "-test.run=^TestConfigGitSSHHelperProcess$", "-test.v")
			var helperErr bytes.Buffer
			helper.Stderr = &helperErr
			// The go command exports GIT_SSH_COMMAND to tests; an owner must not have it.
			helper.Env = append(slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "GIT_SSH_COMMAND=") }),
				"SUBYARD_TEST_SSH_HELPER=1", "SUBYARD_TEST_SSH_LOG="+log, "SUBYARD_TEST_SSH_REMOTE="+remote, testkit.SSHWatchdogRace,
				"PATH="+environment["PATH"])
			if stall {
				helper.Env = append(helper.Env, "SUBYARD_TEST_SSH_STALL_EXIT=1")
			}
			stdout, err := helper.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := helper.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = helper.Process.Kill(); _ = helper.Wait() })
			directory := ""
			var transcript strings.Builder
			scanner := bufio.NewScanner(stdout)
			for directory == "" && scanner.Scan() {
				transcript.WriteString(scanner.Text() + "\n")
				if path, found := strings.CutPrefix(scanner.Text(), "session "); found {
					directory = path
				}
			}
			if directory == "" {
				_ = helper.Process.Kill()
				t.Fatalf("helper did not start a session: %v: %s%s", helper.Wait(), transcript.String(), helperErr.String())
			}
			live := testkit.SSHMasters(t, log)
			if len(live) != 1 {
				t.Fatalf("masters %v, want one", live)
			}
			masterFD, err := unix.PidfdOpen(live[0], 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(masterFD)
			master := []unix.PollFd{{Fd: int32(masterFD), Events: unix.POLLIN}}
			decoys := testkit.StartSSHDecoys(t, directory)
			if err := helper.Process.Signal(syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			_ = helper.Wait()
			deadline := time.Now().Add(10 * time.Second)
			for {
				_, statErr := os.Lstat(directory)
				// Check the exact master's exit and directory removal against the
				// same deadline. A /proc sample can race exit and PID reaping.
				_, pollErr := unix.Poll(master, 0)
				if pollErr != nil && !errors.Is(pollErr, unix.EINTR) {
					t.Fatalf("poll master exit: %v", pollErr)
				}
				if errors.Is(statErr, os.ErrNotExist) && pollErr == nil &&
					master[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("watchdog cleanup after SIGKILL: directory error=%v, master PID=%d events=%#x",
						statErr, live[0], master[0].Revents)
				}
				time.Sleep(20 * time.Millisecond)
			}
			testkit.AssertSSHDecoysRunning(t, decoys)
		})
	}
}

// runConfigGitSSHWatchdogVerb runs the hidden verb in a child, as yard does.
func runConfigGitSSHWatchdogVerb(t *testing.T, directory string, stdin *os.File) (int, string) {
	t.Helper()
	command := exec.Command(os.Args[0], ConfigGitSSHWatchdogVerb, "/usr/bin/ssh", directory, "1s")
	command.Stdin = stdin
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return command.ProcessState.ExitCode(), string(output)
}

func TestConfigGitSSHWatchdogRefusesForeignInputs(t *testing.T) {
	newDirectory := func(t *testing.T, mode os.FileMode) string {
		t.Helper()
		directory := filepath.Join(testkit.SocketDir(t), configGitSSHPrefix+"fixture")
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(directory, "keep"), []byte("data\n"), 0o600)
		if err := os.Chmod(directory, mode); err != nil {
			t.Fatal(err)
		}
		return directory
	}
	assertKept := func(t *testing.T, directory string) {
		t.Helper()
		if content, err := os.ReadFile(filepath.Join(directory, "keep")); err != nil || string(content) != "data\n" {
			t.Fatalf("watchdog changed %s: %q, %v", directory, content, err)
		}
	}
	closedPipe := func(t *testing.T) *os.File {
		t.Helper()
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = writer.Close()
		t.Cleanup(func() { _ = reader.Close() })
		return reader
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	directory := newDirectory(t, 0o700)
	if code, output := runConfigGitSSHWatchdogVerb(t, directory, devNull); code != 2 {
		t.Fatalf("non-pipe input: code=%d output=%s", code, output)
	}
	assertKept(t, directory)

	widened := newDirectory(t, 0o750)
	if code, output := runConfigGitSSHWatchdogVerb(t, widened, closedPipe(t)); code != 2 {
		t.Fatalf("mode 0750: code=%d output=%s", code, output)
	}
	assertKept(t, widened)

	link := filepath.Join(testkit.SocketDir(t), configGitSSHPrefix+"link")
	if err := os.Symlink(directory, link); err != nil {
		t.Fatal(err)
	}
	if code, output := runConfigGitSSHWatchdogVerb(t, link, closedPipe(t)); code != 2 {
		t.Fatalf("symlink: code=%d output=%s", code, output)
	}
	assertKept(t, directory)

	// A valid private directory with a non-socket entry is left in place.
	if code, output := runConfigGitSSHWatchdogVerb(t, directory, closedPipe(t)); code != 1 || !strings.Contains(output, "left "+directory+" in place") {
		t.Fatalf("directory with a regular file: code=%d output=%s", code, output)
	}
	assertKept(t, directory)
}
