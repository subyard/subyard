// Package childwork runs the child processes of a command so that stopping the
// command stops all of them, also when the command itself is killed.
package childwork

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

// Grace is how long a stopped script may clean up before it is killed.
var Grace = 15 * time.Second

// Notices receives what the operator should know while work stops.
var Notices = os.Stderr

var work = struct {
	sync.Mutex
	held  []*os.File
	hurry map[any]func()
}{hurry: map[any]func(){}}

// Hold lends an open lock file to every script started before release: the lock
// stays held until a script's processes are gone, even if this process is killed.
// The caller closes the file after release.
func Hold(file *os.File) (release func()) {
	work.Lock()
	defer work.Unlock()
	work.held = append(work.held, file)
	return func() {
		work.Lock()
		defer work.Unlock()
		if index := slices.Index(work.held, file); index >= 0 {
			work.held = slices.Delete(work.held, index, index+1)
		}
	}
}

// Hurry skips the grace period of work that is stopping.
func Hurry() {
	work.Lock()
	defer work.Unlock()
	for _, hurry := range work.hurry {
		hurry()
	}
}

func onHurry(key any, hurry func()) (remove func()) {
	work.Lock()
	defer work.Unlock()
	work.hurry[key] = hurry
	return func() {
		work.Lock()
		defer work.Unlock()
		delete(work.hurry, key)
	}
}

// Probe gives a read-only child its own process group and kills it at once on
// cancellation. The command must come from exec.CommandContext.
func Probe(command *exec.Cmd) {
	command.Stdout, command.Stderr = Unrecorded(command.Stdout), Unrecorded(command.Stderr)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	command.WaitDelay = 2 * time.Second
}

// RunDialog is Probe for a command that asks the operator through another program. It
// may run as root and start that program again, so cancellation kills what it can in
// the group until the command has ended.
func RunDialog(command *exec.Cmd) error {
	Probe(command)
	kill, ended := command.Cancel, make(chan struct{})
	defer close(ended)
	command.Cancel = func() error {
		go func() {
			for {
				select {
				case <-ended:
					return
				case <-time.After(100 * time.Millisecond):
					_ = kill()
				}
			}
		}()
		return kill()
	}
	return command.Run()
}

// Script is a running child that changes something, with all its descendants.
type Script struct {
	command *exec.Cmd
	orders  *os.File
	ctx     context.Context
	detach  func() bool
	unhurry func()
	record  func()

	mu       sync.Mutex
	stopped  bool
	hurried  bool
	finished bool
}

// RunScript runs a command from exec.Command and returns when it has ended. After
// cancellation it returns only when no process of its tree is left. A script that a
// signal ended has the exit status 128 plus the signal's number, as in a shell, and one
// that cannot start has 127.
func RunScript(ctx context.Context, command *exec.Cmd) error {
	script, err := StartScript(ctx, command)
	if err != nil {
		return err
	}
	return script.Wait()
}

// StartScript is RunScript for a caller that must act before Wait.
func StartScript(ctx context.Context, command *exec.Cmd) (*Script, error) {
	if command.Cancel != nil {
		return nil, errors.New("a script must not carry its own cancellation")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A background group is stopped by the kernel when it reads the terminal.
	if input, ok := command.Stdin.(*os.File); ok && term.IsTerminal(int(input.Fd())) {
		command.Stdin = nil
	}
	received, orders, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer received.Close()
	recording, recorded, err := record(command)
	if err != nil {
		orders.Close()
		return nil, err
	}
	command.Args = append([]string{keeperName, Grace.String(), strconv.Itoa(len(command.ExtraFiles)), command.Path}, command.Args...)
	command.Path = "/proc/self/exe" // This engine, even if its installed file is replaced.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	work.Lock()
	command.ExtraFiles = slices.Concat(command.ExtraFiles, []*os.File{received, Notices}, work.held)
	err = command.Start()
	work.Unlock()
	recording()
	if err != nil {
		recorded()
		orders.Close()
		return nil, err
	}
	script := &Script{command: command, orders: orders, ctx: ctx, record: recorded}
	script.unhurry = onHurry(script, script.hurry)
	script.detach = context.AfterFunc(ctx, script.Stop)
	return script, nil
}

// Stop asks the whole tree to end; Wait returns when it has.
func (script *Script) Stop() {
	script.mu.Lock()
	defer script.mu.Unlock()
	if script.stopped || script.finished {
		return
	}
	script.stopped = true
	_, _ = script.orders.Write([]byte{orderStop})
	if errors.Is(script.ctx.Err(), context.Canceled) {
		time.AfterFunc(time.Second, script.advise)
	}
}

func (script *Script) advise() {
	script.mu.Lock()
	defer script.mu.Unlock()
	if !script.finished && !script.hurried {
		fmt.Fprintln(Notices, "Still stopping the running step; press Ctrl+C again to skip its cleanup.")
	}
}

func (script *Script) hurry() {
	script.mu.Lock()
	defer script.mu.Unlock()
	if !script.stopped || script.finished {
		return
	}
	if !script.hurried {
		script.hurried = true
		fmt.Fprintln(Notices, "Cleanup skipped. A step that ran inside a yard may need a few seconds more to end there; the next command waits for it.")
	}
	_, _ = script.orders.Write([]byte{orderHurry})
}

// Wait returns the script's result, or the context's error if it was stopped.
func (script *Script) Wait() error {
	err := script.command.Wait()
	recorded := make(chan struct{})
	go func() { script.record(); close(recorded) }()
	select {
	case <-recorded:
	case <-script.ctx.Done(): // A stalled output must not hold up a stopped script.
		select {
		case <-recorded:
		case <-time.After(2 * time.Second):
		}
	}
	script.detach()
	script.unhurry()
	script.mu.Lock()
	defer script.mu.Unlock()
	script.finished = true
	_ = script.orders.Close()
	if script.stopped && script.ctx.Err() != nil {
		return script.ctx.Err()
	}
	if err != nil && script.command.ProcessState.ExitCode() == -1 {
		return fmt.Errorf("the process that keeps the running step was killed, and the step may go on: %w", err)
	}
	return err
}

// RunEngine runs another engine, which stops its own work. It stays in the
// terminal's foreground group. Cancellation asks it to end and waits for it, however
// long: it may be waiting for a root step, and only it knows.
func RunEngine(ctx context.Context, command *exec.Cmd) error {
	if command.Cancel != nil {
		return errors.New("an engine must not carry its own cancellation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	terminate := func() { _ = command.Process.Signal(syscall.SIGTERM) }
	defer onHurry(command, func() {
		if ctx.Err() != nil {
			terminate()
			fmt.Fprintf(Notices, "Waiting for another yard process to stop its work. If it hangs, end it from another terminal: kill -KILL %d\n", command.Process.Pid)
		}
	})()
	detach := context.AfterFunc(ctx, terminate)
	defer detach()
	err := command.Wait()
	if err != nil && ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	return err
}
