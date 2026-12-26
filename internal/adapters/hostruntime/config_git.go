package hostruntime

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"os/exec"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/resource"
)

// ConfigGit runs the Git commands of the configuration source.
type ConfigGit struct {
	// WaitDelay bounds the wait for output after a Git command exits: an SSH
	// descendant, such as a persistent master or a ProxyCommand, can keep the
	// inherited output pipes open. Zero is five seconds.
	WaitDelay time.Duration
	// ExitWait bounds the orderly exit of shared SSH masters before they are
	// terminated. Zero is five seconds.
	ExitWait time.Duration
}

func (git ConfigGit) waitDelay() time.Duration { return cmp.Or(git.WaitDelay, 5*time.Second) }
func (git ConfigGit) exitWait() time.Duration  { return cmp.Or(git.ExitWait, 5*time.Second) }

// Run runs one Git command. It accepts output pipes that a descendant still
// held after the WaitDelay; the command itself has already exited.
func (git ConfigGit) Run(ctx context.Context, call settings.GitCommand) (stdout, stderr []byte, err error) {
	session, _ := call.Connection.(*configGitSSHSession)
	extra := map[string]string{}
	if command, open := session.environment(); open {
		extra["GIT_SSH_COMMAND"] = command
	}
	var output, diagnostics bytes.Buffer
	command := exec.CommandContext(ctx, "git", call.Arguments...)
	command.Dir, command.Env = call.Directory, gitEnvironment(call.Environment, extra)
	command.Stdout, command.Stderr = &output, &diagnostics
	command.WaitDelay = git.waitDelay()
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: call.Detached}
	err = command.Run()
	session.record()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return output.Bytes(), diagnostics.Bytes(), err
}

func gitEnvironment(environment, extra map[string]string) []string {
	merged := make(map[string]string, len(environment)+len(extra))
	maps.Copy(merged, environment)
	maps.Copy(merged, extra)
	return resource.EnvironmentList(merged)
}
