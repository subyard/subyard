package transport

import (
	"context"
	"errors"
	"io"
	"os/exec"
)

// Terminal runs host programs for the operator of a command.
type Terminal struct {
	Env []string
	// Directory is where attached programs run.
	Directory      string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// Attach runs program on the terminal's own streams, so a real terminal stays
// one for the child, and returns the child's exit code: -1 when a signal, such
// as the cancellation of ctx, ended it.
func (terminal Terminal) Attach(ctx context.Context, program string, arguments []string) (int, error) {
	command := exec.CommandContext(ctx, program, arguments...)
	command.Dir = terminal.Directory
	command.Env = terminal.Env
	command.Stdin = terminal.Stdin
	command.Stdout = terminal.Stdout
	command.Stderr = terminal.Stderr
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return exitError.ExitCode(), nil
		}
		return 0, err
	}
	return 0, nil
}

// Output returns the standard output of a program that succeeds. The program
// does not see the operator's streams.
func (terminal Terminal) Output(ctx context.Context, program string, arguments ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, program, arguments...)
	command.Env = terminal.Env
	return command.Output()
}
