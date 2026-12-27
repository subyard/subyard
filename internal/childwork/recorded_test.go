package childwork

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func recordedScript(directory, body string, output *os.File) (*exec.Cmd, *bytes.Buffer) {
	command, kept := script(directory, body), &bytes.Buffer{}
	recorded := &Recorded{Output: output, Copy: kept}
	command.Stdout, command.Stderr = recorded, recorded
	return command, kept
}

const twoStreams = `[ ! -t 1 ] || echo terminal; echo progress; echo reason >&2; exit 3`

// A script keeps its terminal, so only its standard error is recorded.
func TestRecordedScriptKeepsItsTerminal(t *testing.T) {
	master, terminal := testkit.OpenTerminal(t)
	command, kept := recordedScript(t.TempDir(), twoStreams, terminal)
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

func TestRecordedScriptWithoutATerminalIsKeptWhole(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	command, kept := recordedScript(t.TempDir(), twoStreams, file)
	err = RunScript(t.Context(), command)
	shown, _ := os.ReadFile(file.Name())
	if err == nil || kept.String() != "progress\nreason\n" || string(shown) != kept.String() {
		t.Fatalf("result = %v, kept %q, shown %q", err, kept, shown)
	}
}

func TestRecordedScriptMayLeaveAProcessThatHoldsItsOutput(t *testing.T) {
	directory, started := t.TempDir(), time.Now()
	file, err := os.Create(filepath.Join(directory, "output"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	command, _ := recordedScript(directory, `sleep 60 & echo $! > "$1/child"`, file)
	err = RunScript(t.Context(), command)
	defer syscall.Kill(pid(directory, "child"), syscall.SIGKILL)
	if err != nil || !alive(pid(directory, "child")) || time.Since(started) > 30*time.Second {
		t.Fatalf("result = %v after %s", err, time.Since(started))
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
