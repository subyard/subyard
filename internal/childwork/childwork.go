// Package childwork runs the child processes of a command so that stopping the
// command stops all of them, also when the command itself is killed.
package childwork

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed keeper.sh
var keeperScript string

// Grace is how long a stopped script may clean up before it is killed.
var Grace = 15 * time.Second

// signalProcess is replaced by tests: they have no root process to meet.
var signalProcess = syscall.Kill

// Notices receives what the operator should know while work stops.
var Notices io.Writer = io.Discard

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
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	command.WaitDelay = 2 * time.Second
}

// Script is a running child that changes something, with all its descendants.
type Script struct {
	command  *exec.Cmd
	keeper   *exec.Cmd
	lifetime *os.File
	ctx      context.Context
	detach   func() bool
	unhurry  func()

	mu       sync.Mutex
	stopped  bool
	finished chan struct{}
	named    map[int]bool
}

// RunScript runs a command from exec.Command and returns when it has ended. After
// cancellation it returns only when no process of its group is left.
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
	if input, ok := command.Stdin.(*os.File); ok && isTerminal(input) {
		command.Stdin = nil
	}
	orders, lifetime, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer orders.Close()
	keeper := exec.Command("/bin/bash", "-c", keeperScript, "yard-keeper", strconv.Itoa(int(Grace.Seconds())))
	keeper.Dir, keeper.Env, keeper.Stdin = "/", []string{"PATH=/usr/bin:/bin"}, orders
	keeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	work.Lock()
	keeper.ExtraFiles = slices.Clone(work.held)
	err = keeper.Start()
	work.Unlock()
	if err != nil {
		lifetime.Close()
		return nil, fmt.Errorf("start process keeper: %w", err)
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: keeper.Process.Pid}
	if err := command.Start(); err != nil {
		_ = keeper.Process.Kill()
		_ = keeper.Wait()
		lifetime.Close()
		return nil, err
	}
	script := &Script{command: command, keeper: keeper, lifetime: lifetime, ctx: ctx,
		finished: make(chan struct{}), named: map[int]bool{}}
	script.unhurry = onHurry(script, script.hurry)
	script.detach = context.AfterFunc(ctx, script.Stop)
	return script, nil
}

// Stop asks the whole group to end; Wait returns when it has.
func (script *Script) Stop() {
	script.mu.Lock()
	defer script.mu.Unlock()
	select {
	case <-script.finished:
		return
	default:
	}
	if script.stopped {
		return
	}
	script.stopped = true
	_, _ = script.lifetime.WriteString("\n")
	go script.explainWait()
}

func (script *Script) hurry() {
	script.mu.Lock()
	defer script.mu.Unlock()
	if script.stopped {
		_, _ = script.lifetime.WriteString("\n")
		clear(script.named)
	}
}

// explainWait tells what a stopping command waits for: only root can end a
// root process, and killing one midway can leave the computer half changed.
func (script *Script) explainWait() {
	for round := 0; ; round++ {
		if round == 5 && errors.Is(script.ctx.Err(), context.Canceled) {
			fmt.Fprintln(Notices, "Still stopping the running step; press Ctrl+C again to skip its cleanup.")
		}
		script.mu.Lock()
		for pid, title := range unsignalable(script.keeper.Process.Pid) {
			if !script.named[pid] {
				script.named[pid] = true
				fmt.Fprintf(Notices, "Waiting for a step that runs as root to finish; stopping it midway could damage this computer: %s (PID %d)\n", title, pid)
			}
		}
		script.mu.Unlock()
		select {
		case <-script.finished:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Wait returns the script's result, or the context's error if it was stopped.
func (script *Script) Wait() error {
	err := script.command.Wait()
	script.detach()
	defer script.unhurry()
	script.mu.Lock()
	stopped := script.stopped
	if !stopped {
		_ = script.keeper.Process.Kill()
		close(script.finished)
	}
	script.mu.Unlock()
	_ = script.keeper.Wait()
	if stopped {
		close(script.finished)
	}
	_ = script.lifetime.Close()
	if stopped && script.ctx.Err() != nil {
		return script.ctx.Err()
	}
	return err
}

// unsignalable names the topmost processes of a group that run as another user.
func unsignalable(group int) map[int]string {
	type process struct {
		parent int
		title  string
	}
	found := map[int]process{}
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == group {
			continue
		}
		stat, _ := os.ReadFile("/proc/" + entry.Name() + "/stat")
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) < 3 || fields[2] != strconv.Itoa(group) || strings.Contains("ZX", fields[0]) ||
			!errors.Is(signalProcess(pid, 0), syscall.EPERM) {
			continue
		}
		parent, _ := strconv.Atoi(fields[1])
		title, _ := os.ReadFile("/proc/" + entry.Name() + "/comm")
		found[pid] = process{parent, strings.TrimSpace(string(title))}
	}
	top := map[int]string{}
	for pid, process := range found {
		if _, nested := found[process.parent]; !nested {
			top[pid] = process.title
		}
	}
	return top
}

// RunEngine runs another engine, which stops its own work. It stays in the
// terminal's foreground group. Cancellation asks it to end and waits for it.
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
