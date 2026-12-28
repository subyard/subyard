package childwork

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/testkit"
)

const helperVariable = "SUBYARD_CHILDWORK_TEST_HELPER"

// stubborn starts a grandchild that ignores every polite signal, records both
// process IDs in directory $1 and then waits.
const stubborn = `(trap '' HUP INT TERM; echo $BASHPID > "$1/grandchild"; while :; do sleep 0.1; done) &
until [ -s "$1/grandchild" ]; do sleep 0.01; done
echo $$ > "$1/child.new"; mv "$1/child.new" "$1/child"; wait`

// foreignVariable names a file with the ID of the process that the keeper is to take
// for another user's.
const foreignVariable = "SUBYARD_CHILDWORK_TEST_FOREIGN"

var _ = func() bool {
	check := ownProcess
	ownProcess = func(process int, ids string) bool {
		file := os.Getenv(foreignVariable)
		return check(process, ids) && (file == "" || process != pid(filepath.Dir(file), filepath.Base(file)))
	}
	return true
}()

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
	body := stubborn
	if own := os.Getenv(helperVariable + "_BODY"); own != "" {
		body = own
	}
	command := script(directory, body)
	if os.Getenv(helperVariable+"_RECORD") != "" {
		command.Stderr = &Recorded{Output: os.Stderr, Copy: io.Discard}
	}
	if err := RunScript(ctx, command); !errors.Is(err, context.Canceled) {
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

// The parent of each child ends at the first signal and so hides the child.
func TestCancelledScriptEndsOrphans(t *testing.T) {
	const deaf = `trap "" TERM; echo $$ > "$1/child"; while :; do sleep 0.1; done`
	const polite = `echo $$ > "$1/child"; while :; do sleep 0.1; done`
	for name, test := range map[string]struct {
		body, child string
		grace       time.Duration
	}{
		"started before the stop": {`bash -c 'setsid bash -c "$CHILD" child "$1" & wait' parent "$1"`, deaf, time.Second},
		"left by its parent":      {`(setsid bash -c "$CHILD" child "$1" &); sleep 60`, polite, 600 * time.Second},
		"started by the stop": {`bash -c 'trap "setsid bash -c \"\$CHILD\" child \"\$1\" & exit" TERM
echo > "$1/ready"; while :; do sleep 0.05; done' parent "$1"`, polite, 600 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			setGrace(t, test.grace)
			directory := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			command := script(directory, test.body)
			command.Env = append(os.Environ(), "CHILD="+test.child)
			child, err := StartScript(ctx, command)
			if err != nil {
				t.Fatal(err)
			}
			until(t, "the work to start", func() bool {
				_, err := os.Stat(filepath.Join(directory, "ready"))
				return err == nil || pid(directory, "child") != 0
			})
			time.AfterFunc(20*time.Second, Hurry)
			started := time.Now()
			cancel()
			if err := child.Wait(); !errors.Is(err, context.Canceled) || time.Since(started) > 15*time.Second {
				t.Fatalf("cancelled script = %v after %s", err, time.Since(started))
			}
			if process := pid(directory, "child"); process != 0 && alive(process) || process == 0 && test.child == deaf {
				t.Fatalf("PID %d was not started or is still running", process)
			}
		})
	}
}

// The next step would start if the running one got the signal well before the script.
func TestCancelledScriptStartsNoNextStep(t *testing.T) {
	directory := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	child, err := StartScript(ctx, script(directory, `for ((i = 0; i < 200; i++)); do sleep 40 & done
echo $$ > "$1/child"; sleep 41; echo next > "$1/next"`))
	if err != nil {
		t.Fatal(err)
	}
	until(t, "the work to start", func() bool { return pid(directory, "child") != 0 })
	time.Sleep(200 * time.Millisecond)
	cancel()
	if err := child.Wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled script = %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "next")); err == nil {
		t.Fatal("the next step started")
	}
}

func TestStoppedScriptMayCleanUp(t *testing.T) {
	directory := t.TempDir()
	child, err := StartScript(t.Context(), script(directory,
		`trap 'sleep 0.5 && echo done > "$1/cleaned"; exit 1' TERM; echo $$ > "$1/child"; while :; do sleep 0.05; done`))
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
	if err := RunScript(t.Context(), script("", `kill -KILL $$`)); !errors.As(err, &exit) || exit.ExitCode() != 128+9 {
		t.Fatalf("killed script = %v", err)
	}
	if err := RunScript(t.Context(), script("", `kill -KILL $PPID`)); err == nil || !strings.Contains(err.Error(), "the step may go on") {
		t.Fatalf("killed keeper = %v", err)
	}
	command, output = exec.Command("/nonexistent/program"), bytes.Buffer{}
	command.Stderr = &output
	if err := RunScript(t.Context(), command); !errors.As(err, &exit) || exit.ExitCode() != 127 ||
		output.String() != "start /nonexistent/program: no such file or directory\n" {
		t.Fatalf("missing program = %v, output %q", err, output.String())
	}
}

// Keepers must not leak the engine's descriptors or their own into a script.
func TestScriptGetsOnlyItsOwnDescriptors(t *testing.T) {
	held, err := os.CreateTemp(t.TempDir(), "held")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	defer Hold(held)()
	// A pipeline would add its own descriptors to the shell for a moment.
	command := script("", `readlink /proc/$$/fd/3; ls /proc/$$/fd; :`)
	var output bytes.Buffer
	command.Stdout, command.ExtraFiles = &output, []*os.File{held}
	if err := RunScript(t.Context(), command); err != nil || output.String() != held.Name()+"\n0\n1\n2\n3\n" {
		t.Fatalf("result = %v, output %q", err, output.String())
	}
}

func TestFinishedScriptMayLeaveAProcess(t *testing.T) {
	for name, body := range map[string]string{
		"child":  `sleep 60 >/dev/null 2>&1 & echo $! > "$1/child"`,
		"orphan": `(sleep 60 >/dev/null 2>&1 & echo $! > "$1/child"); sleep 0.3`,
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			if err := RunScript(t.Context(), script(directory, body)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(300 * time.Millisecond)
			if !alive(pid(directory, "child")) {
				t.Fatal("the process was stopped")
			}
			_ = syscall.Kill(pid(directory, "child"), syscall.SIGKILL)
		})
	}
}

// An orphan that ends during the run is not the end of the script.
func TestEndedOrphanDoesNotEndTheScript(t *testing.T) {
	directory := t.TempDir()
	command := script(directory, `(sleep 0.1 & echo $! > "$1/child"); for ((i = 0; i < 600; i++)); do [ -e "/proc/$(cat "$1/child")" ] || exit 7; sleep 0.05; done`)
	var exit *exec.ExitError
	if err := RunScript(t.Context(), command); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("result = %v", err)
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

// captureNotices returns how often a text was reported.
func captureNotices(t *testing.T) func(text string) int {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "notices")
	if err != nil {
		t.Fatal(err)
	}
	previous := Notices
	Notices = file
	t.Cleanup(func() { Notices = previous; _ = file.Close() })
	return func(text string) int {
		body, _ := os.ReadFile(file.Name())
		return strings.Count(string(body), text)
	}
}

func TestRootStepIsNamedAndAwaited(t *testing.T) {
	directory, notices := t.TempDir(), captureNotices(t)
	setGrace(t, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	command := script(directory, `bash -c '
sleep 60 & echo $! > "$1/below"
echo $$ > "$1/root.new"; mv "$1/root.new" "$1/root"
until [ -e "$1/finish" ]; do sleep 0.05; done
kill -0 "$(cat "$1/below")" && echo > "$1/untouched"; kill "$(cat "$1/below")"' step "$1"; echo > "$1/next"`)
	command.Env = append(os.Environ(), foreignVariable+"="+filepath.Join(directory, "root"))
	child, err := StartScript(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	until(t, "the work to start", func() bool { return pid(directory, "root") != 0 })
	result := make(chan error, 1)
	go func() { result <- child.Wait() }()
	named := "bash step (PID " + strconv.Itoa(pid(directory, "root")) + ")"
	cancel()
	until(t, "the first notice", func() bool { return notices(named) == 1 })
	Hurry()
	until(t, "the repeated notice", func() bool { return notices(named) == 2 })
	if notices("Cleanup skipped") != 1 {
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
	if alive(pid(directory, "root")) || alive(pid(directory, "below")) {
		t.Fatal("a process of the step is left")
	}
	if _, err := os.Stat(filepath.Join(directory, "untouched")); err != nil {
		t.Fatal("a child of the root step was stopped")
	}
	if _, err := os.Stat(filepath.Join(directory, "next")); err == nil {
		t.Fatal("the script went on after the cancellation")
	}
}

// runOnTerminal runs body as the script of a command on its own terminal, whose
// background groups may not write, and cancels it once file "child" exists.
func runOnTerminal(t *testing.T, body string) (shown, directory string, err error) {
	t.Helper()
	master, terminal := testkit.OpenTerminal(t)
	modes, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	modes.Lflag |= unix.TOSTOP
	if err := unix.IoctlSetTermios(int(terminal.Fd()), unix.TCSETS, modes); err != nil {
		t.Fatal(err)
	}
	directory = t.TempDir()
	helper := exec.CommandContext(t.Context(), os.Args[0])
	helper.Env = append(os.Environ(), helperVariable+"="+directory, helperVariable+"_GRACE=600", helperVariable+"_BODY="+body)
	helper.Stdin, helper.Stdout, helper.Stderr = terminal, terminal, terminal
	helper.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	_ = terminal.Close()
	output := make(chan string, 1)
	go func() { // Reading fails when nobody has the terminal open any more.
		body, _ := io.ReadAll(master)
		output <- string(body)
	}()
	limit := time.AfterFunc(20*time.Second, func() { _ = helper.Process.Kill() })
	go func() {
		for ; pid(directory, "child") == 0; time.Sleep(10 * time.Millisecond) {
			if t.Context().Err() != nil {
				return
			}
		}
		_ = helper.Process.Signal(syscall.SIGINT)
	}()
	err = helper.Wait()
	if !limit.Stop() {
		t.Fatalf("the command hung: %v", err)
	}
	return <-output, directory, err
}

func TestScriptWritesToTheTerminalAndIsCancelled(t *testing.T) {
	shown, _, err := runOnTerminal(t, `trap 'sleep 1.5; echo cleaned > /dev/tty; exit 1' TERM
echo started > /dev/tty; echo $$ > "$1/child"; while :; do sleep 0.05; done`)
	if err != nil || !strings.Contains(shown, "started") || !strings.Contains(shown, "Still stopping") || !strings.Contains(shown, "cleaned") {
		t.Fatalf("result = %v, output %q", err, shown)
	}
}

// Such a script would wait for ever: the kernel stops it.
func TestScriptStoppedByTheTerminalEndsWithANotice(t *testing.T) {
	for name, body := range map[string]string{
		"reads": `trap "exit 3" TERM; read -r answer < /dev/tty; echo "$answer" > "$1/next"`,
		"writes with the default signal action": `exec python3 -c '
import signal, sys
signal.signal(signal.SIGTTOU, signal.SIG_DFL)
open("/dev/tty", "w").write("text")
open(sys.argv[1] + "/next", "w")' "$1"`,
	} {
		t.Run(name, func(t *testing.T) {
			shown, directory, err := runOnTerminal(t, body)
			if err == nil || !strings.Contains(shown, "uses the terminal") {
				t.Fatalf("result = %v, output %q", err, shown)
			}
			if _, err := os.Stat(filepath.Join(directory, "next")); err == nil {
				t.Fatal("the script went on")
			}
		})
	}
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
	directory, notices := t.TempDir(), captureNotices(t)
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
	if notices(command) != 0 {
		t.Fatal("an engine that nobody stops was reported")
	}
	Hurry()
	if notices(command) != 1 {
		t.Fatal("the way out was not named")
	}
	if err := syscall.Kill(pid(directory, "child"), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
