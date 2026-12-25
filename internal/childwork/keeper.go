package childwork

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	keeperName = "yard-keeper"
	orderStop  = 's'
	orderHurry = 'h'
)

// The keeper is this executable under another name, so a test binary has one too.
func init() {
	if len(os.Args) > 4 && os.Args[0] == keeperName {
		syscall.Exit(keep(os.Args[1:])) // os.Exit of a race build waits for a second.
	}
}

// ownProcess reports whether every user ID of a process is ours. Tests replace it:
// they have no root process to meet.
var ownProcess = func(_ int, ids string) bool {
	return ids == strings.Repeat("\t"+strconv.Itoa(os.Getuid()), 4)+"\n"
}

// keep runs a script as its parent, the leader of its process group and the child
// subreaper: no descendant can leave by ending its parent or changing its group or
// session. After a stop order or the end of the engine, having no child left is the
// exact end. After a normal end, what the script left running goes on.
//
// Arguments: GRACE SCRIPT_FILES PATH ARG0 [ARG...]. The descriptors after the
// script's own are the orders, the notices and the held locks.
func keep(arguments []string) int {
	grace, _ := time.ParseDuration(arguments[0])
	scriptFiles, _ := strconv.Atoi(arguments[1])
	// Ignored for the script too: it writes to the terminal like a foreground command.
	signal.Ignore(syscall.SIGTTOU)
	// Caught, not ignored: the script starts with the default actions. When a script
	// reads the terminal, the kernel stops its whole group, but not the keeper.
	for _, sent := range []os.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM,
		syscall.SIGPIPE, syscall.SIGTSTP, syscall.SIGTTIN} {
		if !signal.Ignored(sent) {
			signal.Notify(make(chan os.Signal, 1), sent)
		}
	}
	files := make([]uintptr, 3+scriptFiles)
	for index := range files {
		files[index] = uintptr(index)
	}
	next := uint(len(files))
	if err := errors.Join(unix.CloseRange(next, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC),
		unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)); err != nil {
		fmt.Fprintln(os.Stderr, "keep the step's processes and the command's locks:", err)
		return 126
	}
	orders, notices := os.NewFile(uintptr(next), "orders"), os.NewFile(uintptr(next+1), "notices")
	script, err := syscall.ForkExec(arguments[2], arguments[3:], &syscall.ProcAttr{Env: os.Environ(), Files: files})
	if err != nil {
		fmt.Fprintf(os.Stderr, "start %s: %v\n", arguments[2], err)
		return 127
	}
	// Every end or stop of the script, until no child is left. Orphans are only reaped.
	states := feed(func() (state syscall.WaitStatus, more bool) {
		for {
			if pid, err := syscall.Wait4(-1, &state, syscall.WUNTRACED, nil); pid == script || err != nil && err != syscall.EINTR {
				return state, err == nil
			}
		}
	})
	// Every order, until the engine is gone.
	received := feed(func() (byte, bool) {
		order := make([]byte, 1)
		_, err := orders.Read(order)
		return order[0], err == nil
	})
	for running := true; running; {
		select {
		case state := <-states:
			switch {
			case state.Exited():
				return state.ExitStatus()
			case state.Signaled():
				return 128 + int(state.Signal())
			case state.StopSignal() == syscall.SIGTTIN || state.StopSignal() == syscall.SIGTTOU:
				fmt.Fprintln(notices, "The running step uses the terminal, which only the yard command itself may do; stopping the step.")
				running = false
			}
		case <-received:
			running = false
		}
	}
	deadline, tick := time.Now().Add(grace), time.NewTicker(100*time.Millisecond)
	asked, named := map[int]bool{}, map[int]bool{}
	for first := true; ; first = false {
		own, foreign := descendants()
		for _, process := range own {
			pid, parent := process[0], process[1]
			if !time.Now().Before(deadline) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			} else if !asked[pid] && (first || parent == os.Getpid()) {
				// A new child of a living parent is part of that parent's cleanup.
				asked[pid] = true
				_ = syscall.Kill(pid, syscall.SIGTERM)
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
		}
		for _, pid := range foreign {
			if !named[pid] {
				named[pid] = true
				body, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
				fmt.Fprintf(notices, "Waiting for a step that runs as root to finish; stopping it midway could damage this computer: %s (PID %d)\n",
					title(strings.Split(string(body), "\x00")), pid)
			}
		}
		select {
		case _, open := <-states:
			if !open {
				return 128 + int(syscall.SIGTERM)
			}
		case order, open := <-received:
			if !open {
				received = nil
			} else if order == orderHurry {
				deadline = time.Time{}
				clear(named)
			}
		case <-tick.C:
		}
	}
}

// feed passes on what next returns until that is the end.
func feed[T any](next func() (T, bool)) <-chan T {
	values := make(chan T)
	go func() {
		defer close(values)
		for value, more := next(); more; value, more = next() {
			values <- value
		}
	}()
	return values
}

// descendants lists the descendants this account may stop, each after its parent, which would
// else start its next step, and the topmost ones of another user, who own what runs below.
func descendants() (own [][2]int, foreign []int) {
	children, ours := map[int][]int{}, map[int]bool{}
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		body, err := os.ReadFile("/proc/" + entry.Name() + "/status")
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(body)) {
			if value, found := strings.CutPrefix(line, "PPid:"); found {
				parent, _ := strconv.Atoi(strings.TrimSpace(value))
				children[parent] = append(children[parent], pid)
			} else if value, found := strings.CutPrefix(line, "Uid:"); found {
				ours[pid] = ownProcess(pid, value)
			}
		}
	}
	for pending := []int{os.Getpid()}; len(pending) > 0; pending = pending[1:] {
		for _, pid := range children[pending[0]] {
			if ours[pid] {
				own = append(own, [2]int{pid, pending[0]})
				pending = append(pending, pid)
			} else {
				foreign = append(foreign, pid)
			}
		}
	}
	return own, foreign
}

// title is the program that sudo or env starts and its first word, without
// options, variables and inline scripts, whose values are not for the terminal.
func title(arguments []string) string {
	var words []string
	for _, argument := range arguments {
		word := filepath.Base(argument)
		if argument != "" && argument[0] != '-' && !strings.ContainsAny(argument, "= \t\n") && word != "sudo" && word != "env" {
			words = append(words, word)
		}
	}
	return strings.Join(words[:min(len(words), 2)], " ")
}
