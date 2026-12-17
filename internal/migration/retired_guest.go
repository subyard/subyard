package migration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/ports"
)

// retiredGuestPending is the assess exit status while cleanup work remains.
const retiredGuestPending = 10

// runRetiredGuestCleanup runs one removed component's declared guest script
// ("assess" or "apply") as guest root and reports whether work remains.
func runRetiredGuestCleanup(ctx context.Context, executor ports.InstanceExecutor, repositoryRoot, script, project, instance, action string) (bool, error) {
	if executor == nil {
		return false, errors.New("Incus executor is required")
	}
	content, err := os.ReadFile(filepath.Join(repositoryRoot, "config", script))
	if err != nil {
		return false, err
	}
	result, err := executor.Exec(ctx, project, instance, ports.InstanceExecRequest{Command: []string{"sh", "-s", "--", action}, Stdin: content})
	var exit *ports.GuestExitError
	guestExit := err == nil || errors.As(err, &exit) && exit.Code == result.ExitCode && ctx.Err() == nil
	switch {
	case guestExit && result.ExitCode == 0:
		return false, nil
	case guestExit && action == "assess" && result.ExitCode == retiredGuestPending:
		return true, nil
	}
	return false, errors.Join(fmt.Errorf("%s %s: exit %d", filepath.Base(script), action, result.ExitCode), err)
}
