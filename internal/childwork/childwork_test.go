package childwork

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const helperVariable = "SUBYARD_CHILDWORK_TEST_HELPER"

// stubborn starts a grandchild that ignores every polite signal, records both
// process IDs in directory $1 and then waits.
const stubborn = `(trap '' HUP INT TERM; echo $BASHPID > "$1/grandchild"; while :; do sleep 0.1; done) &
until [ -s "$1/grandchild" ]; do sleep 0.01; done
echo $$ > "$1/child.new"; mv "$1/child.new" "$1/child"; wait`

func script(directory, body string) *exec.Cmd {
	return exec.Command("/bin/bash", "-c", body, "test-script", directory)
}

// TestMain also serves as the command that runs stubborn work until a signal.
func TestMain(m *testing.M) {
	directory := os.Getenv(helperVariable)
	if directory == "" {
		os.Exit(m.Run())
	}
	seconds, _ := strconv.Atoi(os.Getenv(helperVariable + "_GRACE"))
	Grace = time.Duration(seconds) * time.Second
	lock, err := os.OpenFile(filepath.Join(directory, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		panic(err)
	}
	defer Hold(lock)()
	ctx, stop := NotifyContext(context.Background())
	defer stop()
	if err := RunScript(ctx, script(directory, stubborn)); !errors.Is(err, context.Canceled) {
		panic(err)
	}
}

func startHelper(t *testing.T, grace int) (*exec.Cmd, string) {
	t.Helper()
	directory := t.TempDir()
	helper := exec.Command(os.Args[0])
	helper.Env = append(os.Environ(), helperVariable+"="+directory, helperVariable+"_GRACE="+strconv.Itoa(grace))
	helper.Stderr = os.Stderr
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = helper.Process.Kill() })
	until(t, "the work to start", func() bool { return pid(directory, "child") != 0 })
	return helper, directory
}

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func pid(directory, name string) int {
	body, _ := os.ReadFile(filepath.Join(directory, name))
	value, _ := strconv.Atoi(strings.TrimSpace(string(body)))
	return value
}

func alive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(stat), ") ")
	return rest != "" && rest[0] != 'Z' && rest[0] != 'X'
}

func requireGone(t *testing.T, directory string) {
	t.Helper()
	for _, name := range []string{"child", "grandchild"} {
		if process := pid(directory, name); process == 0 || alive(process) {
			t.Errorf("%s (PID %d) was not started or is still running", name, process)
		}
	}
}

func setGrace(t *testing.T, grace time.Duration) {
	previous := Grace
	Grace = grace
	t.Cleanup(func() { Grace = previous })
}

func TestCancelledScriptLeavesNoProcess(t *testing.T) {
	setGrace(t, time.Second)
	directory := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		until(t, "the work to start", func() bool { return pid(directory, "child") != 0 })
		cancel()
	}()
	if err := RunScript(ctx, script(directory, stubborn)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled script = %v", err)
	}
	requireGone(t, directory)
}

// timeout, setsid and a shell with job control move a child out of the script's group.
func TestCancelledScriptEndsChildrenInOtherGroups(t *testing.T) {
	setGrace(t, 2*time.Second)
	directory := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	child, err := StartScript(ctx, script(directory, `
timeout 40 bash -c 'echo $$ > "$1/child"; sleep 41; echo survived > "$1/next"' limited "$1" &
setsid bash -c "timeout 40 bash -c 'echo \$\$ > \"\$1/grandchild\"; trap \"\" TERM; while :; do sleep 0.1; done' nested \"\$1\"; :" session "$1" &
wait; echo next > "$1/next"`))
	if err != nil {
		t.Fatal(err)
	}
	until(t, "the work to start", func() bool { return pid(directory, "child") != 0 && pid(directory, "grandchild") != 0 })
	cancel()
	if err := child.Wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled script = %v", err)
	}
	requireGone(t, directory)
	if _, err := os.Stat(filepath.Join(directory, "next")); err == nil {
		t.Fatal("the script went on after the cancellation")
	}
}

func TestStoppedScriptMayCleanUp(t *testing.T) {
	directory := t.TempDir()
	child, err := StartScript(t.Context(), script(directory,
		`trap 'sleep 0.3; echo done > "$1/cleaned"; exit 1' TERM; echo $$ > "$1/child"; while :; do sleep 0.05; done`))
	if err != nil {
		t.Fatal(err)
	}
	until(t, "the work to start", func() bool { return pid(directory, "child") != 0 })
	child.Stop()
	if err := child.Wait(); err == nil {
		t.Fatal("stopped script reported success")
	}
	if _, err := os.Stat(filepath.Join(directory, "cleaned")); err != nil {
		t.Fatal(err)
	}
}

func TestScriptResultPassesThrough(t *testing.T) {
	command := script(t.TempDir(), `cat; exit 7`)
	var output bytes.Buffer
	command.Stdin, command.Stdout = strings.NewReader("input"), &output
	var exit *exec.ExitError
	if err := RunScript(t.Context(), command); !errors.As(err, &exit) || exit.ExitCode() != 7 || output.String() != "input" {
		t.Fatalf("result = %v, output %q", err, output.String())
	}
	if err := RunScript(t.Context(), exec.Command("/nonexistent/program")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing program = %v", err)
	}
}

func TestKilledCommandKeepsLockUntilWorkIsGone(t *testing.T) {
	helper, directory := startHelper(t, 2)
	lock, err := os.OpenFile(filepath.Join(directory, "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()
	if !alive(pid(directory, "grandchild")) {
		t.Fatal("the stubborn process ended too early to prove the lock")
	}
	until(t, "the lock", func() bool { return syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil })
	requireGone(t, directory)
}

func TestSignalsStopTheCommand(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(signal.String(), func(t *testing.T) {
			t.Parallel()
			helper, directory := startHelper(t, 1)
			if err := helper.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			if err := helper.Wait(); err != nil {
				t.Fatal(err)
			}
			requireGone(t, directory)
		})
	}
}

func TestOnlyTheSameSignalAgainSkipsTheGracePeriod(t *testing.T) {
	helper, directory := startHelper(t, 600)
	if err := helper.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	until(t, "the polite stop", func() bool { return !alive(pid(directory, "child")) })
	if err := helper.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if !alive(pid(directory, "grandchild")) {
		t.Fatal("a different signal skipped the grace period")
	}
	if err := helper.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := helper.Wait(); err != nil {
		t.Fatal(err)
	}
	requireGone(t, directory)
}

type lockedBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (buffer *lockedBuffer) Write(body []byte) (int, error) {
	buffer.Lock()
	defer buffer.Unlock()
	return buffer.Buffer.Write(body)
}

func (buffer *lockedBuffer) count(text string) int {
	buffer.Lock()
	defer buffer.Unlock()
	return strings.Count(buffer.String(), text)
}

// A root process refuses the operator's signals; here the kill calls are made to
// fail for the grandchild instead.
func TestRootStepIsNamedAndAwaited(t *testing.T) {
	directory := t.TempDir()
	setGrace(t, 0)
	notices := &lockedBuffer{}
	previousScript, previousNotices := keeperScript, Notices
	keeperScript = `kill() { [ "$1" != -KILL ] && builtin kill "$@"; }` + "\n" + keeperScript
	Notices = notices
	signalProcess = func(process int, signal syscall.Signal) error {
		if process == pid(directory, "grandchild") {
			return syscall.EPERM
		}
		return syscall.Kill(process, signal)
	}
	t.Cleanup(func() { keeperScript, Notices, signalProcess = previousScript, previousNotices, syscall.Kill })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	body := strings.Replace(stubborn, "while :", `while [ ! -e "$1/finish" ]`, 1)
	child, err := StartScript(ctx, script(directory, body))
	if err != nil {
		t.Fatal(err)
	}
	until(t, "the work to start", func() bool { return pid(directory, "child") != 0 })
	result := make(chan error, 1)
	go func() { result <- child.Wait() }()
	named := "(PID " + strconv.Itoa(pid(directory, "grandchild")) + ")"
	cancel()
	until(t, "the first notice", func() bool { return notices.count(named) == 1 })
	Hurry()
	until(t, "the repeated notice", func() bool { return notices.count(named) == 2 })
	if notices.count("Cleanup skipped") != 1 {
		t.Fatal("the skipped cleanup was not explained")
	}
	select {
	case err := <-result:
		t.Fatalf("the command returned while the root step ran: %v", err)
	default:
	}
	if err := os.WriteFile(filepath.Join(directory, "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	requireGone(t, directory)
}

func TestCancelledEngineStopsItsOwnWork(t *testing.T) {
	directory := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		until(t, "the engine to start", func() bool { return pid(directory, "child") != 0 })
		cancel()
	}()
	err := RunEngine(ctx, script(directory,
		`trap 'sleep 0.3; echo done > "$1/cleaned"; exit 1' TERM; echo $$ > "$1/child"; while :; do sleep 0.05; done`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled engine = %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "cleaned")); err != nil {
		t.Fatal(err)
	}
}

func TestRootStepTitleNamesTheProgramWithoutValues(t *testing.T) {
	for command, want := range map[string]string{
		"sudo -n -- systemctl restart demo.socket":                    "systemctl restart",
		"sudo -n -- env HOME=/root TOKEN=value /opt/x/setup.sh --yes": "setup.sh",
		"/usr/bin/env A=b /bin/bash /opt/x/setup.sh":                  "bash setup.sh",
	} {
		if got := title(append(strings.Fields(command), "")); got != want {
			t.Errorf("title of %q = %q, want %q", command, got, want)
		}
	}
}

func TestHungEngineIsNamedOnTheSecondSignal(t *testing.T) {
	directory := t.TempDir()
	notices, previous := &lockedBuffer{}, Notices
	Notices = notices
	t.Cleanup(func() { Notices = previous })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- RunEngine(ctx, script(directory, `trap '' TERM; echo $$ > "$1/child"; while :; do sleep 0.05; done`))
	}()
	until(t, "the engine to start", func() bool { return pid(directory, "child") != 0 })
	Hurry()
	cancel()
	command := "kill -KILL " + strconv.Itoa(pid(directory, "child"))
	if notices.count(command) != 0 {
		t.Fatal("an engine that nobody stops was reported")
	}
	Hurry()
	if notices.count(command) != 1 {
		t.Fatal("the way out was not named")
	}
	if err := syscall.Kill(pid(directory, "child"), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
