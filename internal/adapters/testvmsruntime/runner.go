package testvmsruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/childwork"
)

type CommandRunner interface {
	Run(context.Context, string, []string, []string, io.Reader) ([]byte, []byte, error)
	LookPath(string) (string, error)
}

type ProcessRunner struct{}

type CommandError struct {
	Name     string
	Args     []string
	ExitCode int
	Duration time.Duration
	Message  string
}

func (failure *CommandError) Error() string {
	return fmt.Sprintf("%s: %s", failure.Command(), failure.Message)
}

func (failure *CommandError) Command() string {
	return strings.TrimSpace(failure.Name + " " + strings.Join(failure.Args, " "))
}

func (ProcessRunner) Run(
	ctx context.Context,
	name string,
	arguments []string,
	environment []string,
	stdin io.Reader,
) ([]byte, []byte, error) {
	command := exec.CommandContext(ctx, name, arguments...)
	childwork.Probe(command)
	return run(command, environment, stdin, command.Run)
}

// scriptRunner runs a command that changes the yard for a long time. Stopping it, or
// a killed engine, ends the guest work with it. Other runners use Run.
type scriptRunner interface {
	RunScript(ctx context.Context, name string, arguments []string, stdin io.Reader) ([]byte, []byte, error)
}

func (ProcessRunner) RunScript(ctx context.Context, name string, arguments []string, stdin io.Reader) ([]byte, []byte, error) {
	command := exec.Command(name, arguments...)
	return run(command, nil, stdin, func() error { return childwork.RunScript(ctx, command) })
}

func run(command *exec.Cmd, environment []string, stdin io.Reader, start func() error) ([]byte, []byte, error) {
	name, arguments := command.Args[0], append([]string(nil), command.Args[1:]...)
	command.Env = append(os.Environ(), environment...)
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	command.Stdin = stdin
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	started := time.Now()
	err := start()
	if err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = strings.TrimSpace(stdout.String())
		}
		if message == "" {
			message = err.Error()
		}
		exitCode := -1
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			exitCode = exitError.ExitCode()
		}
		err = &CommandError{
			Name: name, Args: arguments,
			ExitCode: exitCode, Duration: time.Since(started), Message: message,
		}
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

func (ProcessRunner) LookPath(name string) (string, error) { return exec.LookPath(name) }

// streamRunner runs a command that writes until its context ends, such as `incus monitor`.
// Runners without it run no background readers.
type streamRunner interface {
	Stream(ctx context.Context, name string, arguments []string, stdout, stderr io.Writer) error
}

func (ProcessRunner) Stream(ctx context.Context, name string, arguments []string, stdout, stderr io.Writer) error {
	command := exec.CommandContext(ctx, name, arguments...)
	childwork.Probe(command)
	command.Stdin = strings.NewReader("")
	command.Stdout = stdout
	command.Stderr = stderr
	return command.Run()
}
