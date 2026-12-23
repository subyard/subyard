package statusruntime

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/yardstate"
	"golang.org/x/sys/unix"
)

// YardStateWorker runs the processes of the detached yard state refresh.
type YardStateWorker struct{ Environment []string }

// Start starts program detached at a low priority and never waits for it.
func (host YardStateWorker) Start(program string, arguments ...string) bool {
	worker := exec.Command(program, arguments...)
	worker.Env = host.Environment
	worker.Dir = "/"
	worker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if worker.Start() != nil {
		return false
	}
	// The worker leads its own process group: lower the priority of all of it.
	_ = unix.Setpriority(unix.PRIO_PGRP, worker.Process.Pid, 10)
	go func() { _ = worker.Wait() }()
	return true
}

// UserManager runs one command of the user's service manager.
func (host YardStateWorker) UserManager(ctx context.Context, arguments ...string) error {
	command := exec.CommandContext(ctx, arguments[0], arguments[1:]...)
	var stderr strings.Builder
	command.Env, command.Dir, command.Stderr = host.Environment, "/", &stderr
	err := command.Run()
	if errors.Is(err, exec.ErrNotFound) || err != nil && strings.Contains(stderr.String(), "Failed to connect to") {
		return yardstate.ErrUserManagerUnreachable
	}
	return err
}
