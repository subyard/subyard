package testkit

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
)

// DeveloperGuest runs the scripts a yard's developer account would run, as the
// test user in a private home directory.
type DeveloperGuest struct {
	Home string
	// Truncate cuts the input of the next command that has one, as a lost connection does.
	Truncate int
	Calls    int
	path     string
}

func NewDeveloperGuest(t *testing.T) *DeveloperGuest {
	t.Helper()
	root := TempDir(t)
	guest := &DeveloperGuest{Home: filepath.Join(root, "home"), path: filepath.Join(root, "bin")}
	for _, directory := range []string{guest.Home, guest.path} {
		if err := exec.Command("mkdir", "-m", "700", directory).Run(); err != nil {
			t.Fatal(err)
		}
	}
	WriteFile(t, filepath.Join(guest.path, "getent"), []byte("#!/bin/sh\necho 'dev:x:1000:1000::"+guest.Home+":/bin/sh'\n"), 0o755)
	return guest
}

func (guest *DeveloperGuest) Exec(ctx context.Context, _, _ string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	guest.Calls++
	if len(request.Command) < 5 || !slices.Equal(request.Command[:4], []string{"/usr/sbin/runuser", "-u", "dev", "--"}) {
		return ports.InstanceExecResult{}, errors.New("the guest command does not run as the developer")
	}
	stdin := request.Stdin
	if guest.Truncate > 0 && len(stdin) != 0 {
		stdin, guest.Truncate = stdin[:min(guest.Truncate, len(stdin))], 0
	}
	command := exec.CommandContext(ctx, request.Command[4], request.Command[5:]...)
	command.Env = []string{"PATH=" + guest.path + ":/usr/bin:/bin"}
	command.Stdin = bytes.NewReader(stdin)
	output, err := command.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return ports.InstanceExecResult{Stdout: output, ExitCode: exit.ExitCode()}, &ports.GuestExitError{Code: exit.ExitCode()}
	}
	return ports.InstanceExecResult{Stdout: output}, err
}
