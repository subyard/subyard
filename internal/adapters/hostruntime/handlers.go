package hostruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/resource"
)

// Processes runs resource and service handlers and the host tools they need.
type Processes struct{}

func handlerCommand(command *exec.Cmd, call resource.HandlerCall) *exec.Cmd {
	command.Dir, command.Env = call.Directory, call.Environment
	command.Stdout, command.Stderr = call.Stdout, call.Stderr
	if call.OwnerLock != nil {
		command.Env = append(slices.Clip(command.Env), "SUBYARD_OWNER_LOCK_FD=3")
		command.ExtraFiles = []*os.File{call.OwnerLock}
	}
	if call.Output != nil {
		command.Env = append(slices.Clip(command.Env), fmt.Sprintf("SUBYARD_RESOURCE_OUTPUT_FD=%d", 3+len(command.ExtraFiles)))
		command.ExtraFiles = append(command.ExtraFiles, call.Output)
	}
	return command
}

func handlerFailure(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return &resource.HandlerExit{Code: exit.ExitCode(), Cause: err}
	}
	return err
}

// Prepare returns the bounded output of a read-only handler run.
func (processes Processes) Prepare(ctx context.Context, call resource.HandlerCall) ([]byte, error) {
	stdout := &childwork.BoundedOutput{Limit: resource.MaxPrepareOutputBytes}
	stderr := &childwork.BoundedOutput{Limit: resource.MaxPrepareOutputBytes}
	call.Stdout, call.Stderr = stdout, stderr
	err := processes.Probe(ctx, call)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w: prepare timed out or was cancelled: %v",
			resource.ErrResourcePlanInvalid, ctx.Err())
	}
	if stdout.Overflow || stderr.Overflow {
		return nil, fmt.Errorf("%w: prepare output exceeded %d bytes",
			resource.ErrResourcePlanInvalid, resource.MaxPrepareOutputBytes)
	}
	if err != nil {
		failureClass := resource.ErrResourcePlanInvalid
		var exit *resource.HandlerExit
		if errors.As(err, &exit) && exit.Code == 2 {
			failureClass = resource.ErrResourceUsageInvalid
		}
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("%w: prepare failed: %v: %s",
				failureClass, err, detail)
		}
		return nil, fmt.Errorf("%w: prepare failed: %v", failureClass, err)
	}
	return slices.Clone(stdout.Bytes()), nil
}

// Probe runs a read-only handler, killed at once on cancellation.
func (Processes) Probe(ctx context.Context, call resource.HandlerCall) error {
	command := handlerCommand(exec.CommandContext(ctx, call.Path, call.Arguments...), call)
	childwork.Probe(command)
	return handlerFailure(command.Run())
}

// Script runs a handler that changes something. The engine owns confirmation:
// the handler must not inherit the operator terminal, since its separate process
// group can be stopped when a child such as incus exec probes or reads it.
func (Processes) Script(ctx context.Context, call resource.HandlerCall) error {
	return handlerFailure(childwork.RunScript(ctx, handlerCommand(exec.Command(call.Path, call.Arguments...), call)))
}

// Session runs a handler on the operator's terminal. run is the handler's own
// result; err says that the terminal could not be given or taken back.
func (Processes) Session(ctx context.Context, call resource.HandlerCall) (run, err error) {
	command := handlerCommand(exec.CommandContext(ctx, call.Path, call.Arguments...), call)
	childwork.Probe(command)
	command.Stdin = call.Stdin
	restoreForeground, err := childwork.SessionForeground(command, command.Stdin)
	if err != nil {
		return nil, err
	}
	run = handlerFailure(childwork.RunSession(command, time.Minute))
	if restoreForeground != nil {
		err = restoreForeground()
	}
	return run, err
}

// ServiceBinding runs the bounded bytes of a service handler that admit
// accepts: observation and mutation execute the same opened file. A handler
// that did not succeed is a resource.HandlerExit.
func (Processes) ServiceBinding(ctx context.Context, path string, arguments, environment []string, output io.Writer, admit func([]byte) error) error {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	source, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(source) > 1<<20 {
		return errors.New("service binding source exceeds limit")
	}
	if _, err := file.Seek(0, 0); err != nil {
		return err
	}
	if err := admit(source); err != nil {
		return err
	}
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(deadline, "/proc/self/fd/3", arguments...)
	command.ExtraFiles, command.Env = []*os.File{file}, environment
	command.Stdout, command.Stderr = output, io.Discard
	if err := command.Run(); err != nil {
		code := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		return &resource.HandlerExit{Code: code, Cause: err}
	}
	return nil
}

// ClearStaleUDP removes the stale connection state of a public UDP endpoint.
func (Processes) ClearStaleUDP(ctx context.Context, endpoint netip.AddrPort) error {
	path, found := FindConntrack("", "/usr/sbin", "/sbin", "/usr/bin")
	if !found {
		return errors.New("conntrack is required for public UDP resource recovery; rerun yard init")
	}
	cleaner := ConntrackCleaner{Lookup: func(string) (string, error) { return path, nil }}
	if os.Geteuid() != 0 {
		cleaner.Run = func(ctx context.Context, _ string, arguments ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "sudo", append([]string{"-n", "--", path}, arguments...)...).Output()
		}
	}
	return cleaner.Clear(ctx, endpoint)
}
