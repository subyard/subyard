package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/pty"
)

const (
	envAskpass = "SUDO_ASKPASS"
	// envRootTerminal names the private terminal of the session. Every process of
	// it, the scripts too, knows by it that nobody answers a prompt there.
	envRootTerminal = "SUBYARD_ROOT_TERMINAL"
)

// Tests shorten these.
var (
	rootAskTimeout      = 2 * time.Minute
	rootRefreshInterval = 2 * time.Minute
)

// rootSession is an RPC session whose client answers the root prompt through its
// askpass program. Such a session has a private terminal: sudo remembers an
// authorization for the session of a terminal, so one answer covers the scripts of
// an operation, and nothing outside the session can use it.
type rootSession struct {
	askpass     string
	environment []string
	dialog      chan struct{} // held while a dialog is open
	// takesPassword: the client sends the password itself (rpc --root-password), and askpass
	// is this engine. password is there only while authorizeRoot uses it.
	takesPassword bool
	password      []byte

	mu        sync.Mutex
	executing int
	// withdraw: root needed a prompt while an operation executed. What is there when the
	// last one ends was obtained in between, here or in a child process, and ends with it.
	withdraw    bool
	refused     map[string]error // by operation: one refused dialog is enough
	stopRefresh func()
}

func newRootSession(environment map[string]string) *rootSession {
	return &rootSession{askpass: environment[envAskpass], environment: environmentList(environment, nil),
		dialog: make(chan struct{}, 1), refused: map[string]error{}, stopRefresh: func() {}}
}

// askpassWanted reports whether this RPC server has to start its private session.
// A client opts in by the variable that sudo itself reads. Over SSH it is only the
// login profile of this host, whose dialog the client's user would not see. A
// client that sends the password itself needs the session everywhere.
func (cli *CLI) askpassWanted(rootPassword bool) bool {
	return cli.rootSession == nil && cli.effectiveUID() != 0 &&
		(rootPassword || cli.baseEnv[envAskpass] != "" && cli.baseEnv["SSH_CONNECTION"] == "")
}

// leadsRootSession reports whether serveInRootSession started this process. Otherwise
// the variable came from elsewhere and may name a terminal of the operator.
func (cli *CLI) leadsRootSession(rootPassword bool) bool {
	leader, err := unix.Getsid(0)
	return err == nil && leader == os.Getpid() && (rootPassword || cli.baseEnv["SSH_CONNECTION"] == "")
}

// serveInRootSession runs this RPC server again as the leader of a session on a
// private terminal, with the same standard streams. This process owns the terminal:
// when it is killed, the kernel hangs up the session, which then stops its work.
func (cli *CLI) serveInRootSession(ctx context.Context, yard, form string) int {
	master, terminal, err := pty.Open()
	if err != nil {
		cli.errorf("open a private terminal for root steps: %v", err)
		return 1
	}
	defer terminal.Close()
	defer master.Close()
	go refusePrompts(master, terminal)
	session := map[string]string{envRootTerminal: terminal.Name()}
	if cli.baseEnv["SSH_ASKPASS_REQUIRE"] == "" {
		session["SSH_ASKPASS_REQUIRE"] = "prefer" // As without a terminal.
	}
	environment := maps.Clone(cli.baseEnv)
	if form == rootPasswordForm {
		delete(environment, envAskpass) // No dialog of this host's desktop.
	}
	arguments := []string{"rpc", form}
	if yard != "" {
		arguments = append([]string{"-Y", yard}, arguments...)
	}
	// /proc/self/exe remains this engine even if its installed file is replaced.
	command := exec.Command("/proc/self/exe", arguments...)
	command.Args[0] = cli.options.Program
	command.Env = environmentList(environment, session)
	command.Stdin, command.Stdout, command.Stderr = cli.options.Stdin, cli.options.Stdout, cli.options.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = childwork.RunEngine(ctx, command)
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exit.ExitCode()
	}
	cli.errorf("RPC session on a private terminal: %v", err)
	return 1
}

// refusePrompts answers what is written to the terminal, a prompt that nobody sees,
// with the end of input. An answer that nobody read is dropped before the next one:
// a full terminal would block this and then every writer.
func refusePrompts(master, terminal *os.File) {
	// Unlike Fd, this keeps the descriptor open while it is used.
	input, err := terminal.SyscallConn()
	if err != nil {
		return
	}
	for buffer := make([]byte, 4096); ; {
		if _, err := master.Read(buffer); err != nil {
			return
		}
		var flushed error
		if err := input.Control(func(descriptor uintptr) {
			flushed = unix.IoctlSetInt(int(descriptor), unix.TCFLSH, unix.TCIFLUSH)
		}); err != nil || flushed != nil {
			return
		}
		if _, err := master.Write([]byte{4}); err != nil {
			return
		}
	}
}

// enter makes the private terminal the controlling one of the session that this
// process leads.
func (session *rootSession) enter(path string) (leave func(), err error) {
	terminal, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.IoctlSetInt(int(terminal.Fd()), unix.TIOCSCTTY, 0); err != nil {
		return nil, errors.Join(err, terminal.Close())
	}
	// A write to a client that is gone must fail and cancel the work: if this
	// process died of it, a dialog would stay open.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	return func() { _ = terminal.Close() }, nil
}

// program is the client's askpass program, if only this account and root can change it.
func (session *rootSession) program() (string, error) {
	if session.takesPassword {
		return session.askpass, nil
	}
	if !filepath.IsAbs(session.askpass) {
		return "", errors.New(envAskpass + " is not an absolute path")
	}
	path, err := filepath.EvalSymlinks(session.askpass)
	if err != nil {
		return "", errors.New(envAskpass + " names no readable file")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", errors.New(envAskpass + " names no readable file")
	}
	status, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || info.Mode().Perm()&0o022 != 0 ||
		status.Uid != 0 && int(status.Uid) != os.Getuid() {
		return "", errors.New(envAskpass + " must name an executable file of this account or root that no other account can change")
	}
	return path, nil
}

// execute opens the time in which a prompt is allowed: the execution of a confirmed
// operation. Root that needs no prompt at its start is the operator's and stays.
func (session *rootSession) execute(ctx context.Context, cli *CLI) (finish func()) {
	if session == nil {
		return func() {}
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	session.executing++
	session.withdraw = session.withdraw || !cli.sudoAvailableWithoutPrompt(ctx)
	return func() {
		session.mu.Lock()
		defer session.mu.Unlock()
		delete(session.refused, cli.operationID())
		if session.executing--; session.executing == 0 && session.withdraw {
			session.revoke()
		}
	}
}

// revoke ends the authorization.
func (session *rootSession) revoke() {
	session.stopRefresh()
	session.withdraw = false
	if err := session.run("-k"); err != nil && !errors.Is(err, exec.ErrNotFound) {
		fmt.Fprintf(os.Stderr, "yard: the root authorization could not be withdrawn (%v); it ends with this RPC session\n", err)
	}
}

// run calls sudo for the session's authorization itself, without a prompt.
func (session *rootSession) run(arguments ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "sudo", arguments...)
	command.Env = session.environment
	childwork.Probe(command)
	return command.Run()
}

// refresh keeps the authorization through a long operation.
func (session *rootSession) refresh() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.stopRefresh()
	ctx, cancel := context.WithCancel(context.Background())
	session.stopRefresh = cancel
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(rootRefreshInterval):
			}
			session.mu.Lock()
			if ctx.Err() == nil {
				_ = session.run("-n", "-v")
			}
			session.mu.Unlock()
		}
	}()
}

// mayAsk notes the prompt if a confirmed operation is being executed, here or in
// the engine that started this migration child.
func (session *rootSession) mayAsk(migrationChild bool) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.withdraw = session.withdraw || migrationChild || session.executing > 0
	return session.withdraw
}

func (session *rootSession) withdraws() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.withdraw
}

func (session *rootSession) refusal(operationID string) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.refused[operationID]
}

func (session *rootSession) refuse(operationID string, err error) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.refused[operationID] = err
	return err
}

// ask gets root for the session through the client's program. sudo's exit status is
// the same for a wrong password, a cancelled dialog and an account without the
// right, and its text is for people, so they share one refusal. A refused operation
// does not ask again, for example for its next yard.
func (session *rootSession) ask(ctx context.Context, cli *CLI, diagnostics io.Writer, operation string) error {
	stopped := func() error { return fmt.Errorf("authorize root steps for %s: %w", operation, ctx.Err()) }
	select {
	case session.dialog <- struct{}{}:
		defer func() { <-session.dialog }()
	case <-ctx.Done():
		return stopped()
	}
	if cli.sudoAvailableWithoutPrompt(ctx) { // Another operation of this session asked meanwhile.
		return nil
	}
	if refused := session.refusal(cli.operationID()); refused != nil {
		return refused
	}
	program, err := session.program()
	if err == nil && !session.mayAsk(cli.env["SUBYARD_INTERNAL_MIGRATION_CHILD"] == "1") {
		err = errors.New("no confirmed operation is running")
	}
	next := "start the session with a safe askpass program in " + envAskpass
	failed, unanswered := "the password was wrong, the dialog was cancelled,", "the password dialog was not answered"
	retry, answer := "repeat the command and authorize its root steps", "repeat the command and answer the password dialog"
	// Nobody saw a dialog in rpc --root-password; its migration child has no askpass program.
	if session.takesPassword || session.askpass == "" {
		next = "plan the operation again and confirm it with the administrator password"
		failed, unanswered = "the password was wrong, the host asked for more than a password,", "the host did not answer"
		retry, answer = next, next
		if session.password == nil {
			err = errors.New("no unused password came with the confirmation")
		}
	}
	if err != nil {
		return &rootAuthorizationError{
			code: rootAuthorizationUnavailable, next: next,
			err: fmt.Errorf("root steps in %s need an authorization, and the session cannot ask for it: %w", operation, err),
		}
	}
	fmt.Fprintf(diagnostics, "  [ .. ] authorizing root steps for %s\n", operation)
	asking, cancel := context.WithTimeout(ctx, rootAskTimeout)
	defer cancel()
	// The askpass program may write anything, so nothing of its output is kept.
	command := exec.CommandContext(asking, "sudo", "-A", "-v")
	command.Env = environmentList(cli.env, map[string]string{envAskpass: program, "LC_ALL": "C"})
	if session.takesPassword {
		err = session.runWithPassword(command)
	} else {
		err = childwork.RunDialog(command)
	}
	switch {
	case ctx.Err() != nil:
		return stopped()
	case err != nil && asking.Err() != nil:
		return session.refuse(cli.operationID(), &rootAuthorizationError{
			code: rootAuthorizationTimedOut, next: answer,
			err: fmt.Errorf("authorize root steps for %s: %s within %s", operation, unanswered, rootAskTimeout),
		})
	case err != nil:
		return session.refuse(cli.operationID(), &rootAuthorizationError{
			code: rootAuthorizationFailed, next: retry,
			err: fmt.Errorf("authorize root steps for %s: %s or this account may not use sudo: %w", operation, failed, err),
		})
	}
	if !cli.sudoAvailableWithoutPrompt(ctx) {
		if ctx.Err() != nil {
			return stopped()
		}
		return session.refuse(cli.operationID(), rootNotSessionWide(operation))
	}
	session.refresh()
	return nil
}
