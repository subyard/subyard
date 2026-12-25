// Package childwork runs the child processes of a command so that stopping the
// command stops all of them, also when the command itself is killed.
package childwork

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

// TerminalGroup names the variable that lends a script the engine's terminal: the
// foreground process group that gets it back after a password prompt.
const TerminalGroup = "SUBYARD_TERMINAL_GROUP"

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
	living   io.Reader
	ctx      context.Context
	detach   func() bool
	unhurry  func()

	mu       sync.Mutex
	stopped  bool
	hurried  bool
	finished chan struct{}
	named    map[string]bool
}

// RunScript runs a command from exec.Command and returns when it has ended. After
// cancellation it returns only when no process of its tree is left.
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
	living, err := keeper.StdoutPipe()
	if err != nil {
		lifetime.Close()
		return nil, err
	}
	work.Lock()
	keeper.ExtraFiles = slices.Clone(work.held)
	err = keeper.Start()
	work.Unlock()
	if err != nil {
		lifetime.Close()
		return nil, fmt.Errorf("start process keeper: %w", err)
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: keeper.Process.Pid}
	command.Env = append(command.Environ(), TerminalGroup+"="+strconv.Itoa(syscall.Getpgrp()))
	if err := command.Start(); err != nil {
		_ = keeper.Process.Kill()
		_ = keeper.Wait()
		lifetime.Close()
		return nil, err
	}
	script := &Script{command: command, keeper: keeper, lifetime: lifetime, living: living, ctx: ctx,
		finished: make(chan struct{}), named: map[string]bool{}}
	script.unhurry = onHurry(script, script.hurry)
	script.detach = context.AfterFunc(ctx, script.Stop)
	return script, nil
}

// Stop asks the whole tree to end; Wait returns when it has.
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
		if !script.hurried {
			script.hurried = true
			fmt.Fprintln(Notices, "Cleanup skipped. A step that ran inside a yard may need a few seconds more to end there; the next command waits for it.")
		}
	}
}

// explainWait tells what a stopping command waits for: only root can end a
// root process, and killing one midway can leave the computer half changed.
func (script *Script) explainWait() {
	started, advised := time.Now(), false
	for rounds := bufio.NewScanner(script.living); rounds.Scan(); {
		if !advised && time.Since(started) > time.Second && errors.Is(script.ctx.Err(), context.Canceled) {
			advised = true
			fmt.Fprintln(Notices, "Still stopping the running step; press Ctrl+C again to skip its cleanup.")
		}
		script.mu.Lock()
		for pid, title := range unsignalable(strings.Fields(rounds.Text())) {
			if !script.named[pid] {
				script.named[pid] = true
				fmt.Fprintf(Notices, "Waiting for a step that runs as root to finish; stopping it midway could damage this computer: %s (PID %s)\n", title, pid)
			}
		}
		script.mu.Unlock()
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

// unsignalable names the topmost of the processes that run as another user.
func unsignalable(processes []string) map[string]string {
	parents := map[string]string{}
	for _, process := range processes {
		pid, _ := strconv.Atoi(process)
		if errors.Is(signalProcess(pid, 0), syscall.EPERM) {
			stat, _ := os.ReadFile("/proc/" + process + "/stat")
			fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
			if len(fields) > 1 {
				parents[process] = fields[1]
			}
		}
	}
	top := map[string]string{}
	for process, parent := range parents {
		if _, nested := parents[parent]; !nested {
			body, _ := os.ReadFile("/proc/" + process + "/cmdline")
			top[process] = title(strings.Split(string(body), "\x00"))
		}
	}
	return top
}

// title is the program that sudo or env starts and its first word, without
// options and variables, whose values are not for the terminal.
func title(arguments []string) string {
	var words []string
	for _, argument := range arguments {
		word := filepath.Base(argument)
		if argument != "" && argument[0] != '-' && !strings.Contains(argument, "=") && word != "sudo" && word != "env" {
			words = append(words, word)
		}
	}
	return strings.Join(words[:min(len(words), 2)], " ")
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
