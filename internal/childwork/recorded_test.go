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

	"github.com/Subyard/Subyard/internal/testkit"
)

func recordedScript(directory, body string, output io.Writer) (*exec.Cmd, *bytes.Buffer) {
	command, kept := script(directory, body), &bytes.Buffer{}
	recorded := &Recorded{Output: output, Copy: kept}
	command.Stdout, command.Stderr = recorded, recorded
	return command, kept
}

// A script keeps its terminal, so only its standard error is recorded.
func TestRecordedScriptKeepsItsTerminal(t *testing.T) {
	master, terminal := testkit.OpenTerminal(t)
	command, kept := recordedScript(t.TempDir(), `[ ! -t 1 ] || echo terminal; echo progress; echo reason >&2; exit 3`, terminal)
	if err := RunScript(t.Context(), command); err == nil || kept.String() != "reason\n" {
		t.Fatalf("result = %v, kept %q", err, kept)
	}
	shown := make([]byte, 1024)
	var text string
	for !strings.Contains(text, "progress") || !strings.Contains(text, "reason") {
		count, err := master.Read(shown)
		if err != nil {
			t.Fatalf("shown %q: %v", text, err)
		}
		text += string(shown[:count])
	}
	if !strings.Contains(text, "terminal") {
		t.Fatalf("shown %q", text)
	}
}

type writerFunc func([]byte) (int, error)

func (write writerFunc) Write(value []byte) (int, error) { return write(value) }

// Neither an output that fails nor one that stalls costs the script or the record anything.
func TestRecordedScriptOutlastsItsOutput(t *testing.T) {
	for name, output := range map[string]writerFunc{
		"failing": func([]byte) (int, error) { return 0, errors.New("no space left on device") },
		"stalled": func(value []byte) (int, error) { time.Sleep(3 * time.Second); return len(value), nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			command, kept := recordedScript(t.TempDir(), `echo first; sleep 0.5; head -c "$SIZE" /dev/zero; echo last >&2; exit 3`, output)
			size := 200 << 10
			if name == "stalled" {
				size = 40 << 10 // The script ends while its output waits in the pipe.
			}
			command.Env = append(os.Environ(), "SIZE="+strconv.Itoa(size))
			err := RunScript(t.Context(), command)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 3 || kept.Len() != size+len("first\nlast\n") || !strings.HasSuffix(kept.String(), "last\n") {
				t.Fatalf("result = %v, kept %d bytes", err, kept.Len())
			}
		})
	}
}

// Whoever cancels does not wait for a terminal that nobody reads.
func TestCancelledScriptLeavesAStalledOutput(t *testing.T) {
	resume := make(chan struct{})
	defer close(resume)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stalled := writerFunc(func(value []byte) (int, error) { cancel(); <-resume; return len(value), nil })
	command, _ := recordedScript(t.TempDir(), `echo first; while :; do sleep 0.05; done`, stalled)
	ended := make(chan error, 1)
	go func() { ended <- RunScript(ctx, command) }()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the cancelled script still waits for its output")
	}
}

// A process that is left behind may go on writing; it holds up neither a script nor a probe.
func TestRecordedCommandMayLeaveAProcess(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for name, run := range map[string]func(*exec.Cmd) error{
		"script": func(command *exec.Cmd) error { return RunScript(t.Context(), command) },
		"probe":  func(command *exec.Cmd) error { Probe(command); return command.Run() },
	} {
		directory := t.TempDir()
		command, _ := recordedScript(directory, `while sleep 0.1; do echo more; done & echo $! > "$1/child"`, file)
		if name == "probe" {
			probe := exec.CommandContext(t.Context(), command.Path, command.Args[1:]...)
			probe.Stdout, probe.Stderr = command.Stdout, command.Stderr
			command = probe
		}
		err := run(command)
		left := pid(directory, "child")
		if err != nil || !alive(left) {
			t.Errorf("%s: %v, left process %d", name, err, left)
		}
		_ = syscall.Kill(left, syscall.SIGKILL)
	}
}

// The script writes to a pipe that only the killed command read.
func TestKilledCommandLetsARecordedScriptCleanUp(t *testing.T) {
	t.Setenv(helperVariable+"_RECORD", "1")
	t.Setenv(helperVariable+"_BODY", `set -e
trap 'echo cleaning >&2; echo done > "$1/cleaned"' EXIT
trap 'exit 1' TERM
echo $$ > "$1/child"
while :; do echo working >&2; sleep 0.05; done`)
	helper, directory := startHelper(t, 20)
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()
	until(t, "the script to end", func() bool { return !alive(pid(directory, "child")) })
	if _, err := os.Stat(filepath.Join(directory, "cleaned")); err != nil {
		t.Fatal("the script did not finish its cleanup:", err)
	}
}
