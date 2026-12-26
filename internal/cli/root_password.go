package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/rpc"
)

const (
	rootPasswordForm = "--root-password"
	rootPasswordKind = "root-password"
	// rootPasswordLimit is the longest password that sudo-rs reads and that a host can store.
	rootPasswordLimit = 511
	// envRootAnswer makes this executable the askpass program of one sudo call.
	envRootAnswer = "SUBYARD_ROOT_ANSWER"
	// rootPromptMarker is what sudo shows for its password prompt, and only for it, when
	// SUDO_PROMPT has it; the option -p would put it on every question. sudo-rs
	// ignores the variable and has a text of its own.
	rootPromptMarker = "subyard-root-password:"
	rootPromptRust   = "[sudo: authenticate] Password: "
)

// The askpass program is this executable, so a test binary is one too.
func init() {
	if len(os.Args) == 2 && os.Getenv(envRootAnswer) == "1" {
		syscall.Exit(answerRootPrompt(os.Args[1], os.Stdin, os.Stdout))
	}
}

// answerRootPrompt hands the password from the socket to sudo. It asks for it only
// after nothing else of this account can read this process, and answers no other
// question of the host's policy. Without an answer sudo gives up.
func answerRootPrompt(prompt string, socket io.ReadWriter, output io.Writer) int {
	if prompt != rootPromptMarker && prompt != rootPromptRust || forbidDumps() != nil {
		return 1
	}
	if _, err := socket.Write([]byte{1}); err != nil {
		return 1
	}
	password := make([]byte, rootPasswordLimit+1)
	count, err := io.ReadFull(socket, password)
	if count == 0 || err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 1
	}
	if _, err := output.Write(password[:count]); err != nil {
		return 1
	}
	return 0
}

// forbidDumps keeps the memory and the descriptors of this process from core files and
// from other processes of this account.
func forbidDumps() error {
	return errors.Join(unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{}), unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0))
}

// runWithPassword runs a sudo call whose askpass program gets the password once,
// through a socket: unlike a pipe, no other process can open it under /proc.
func (session *rootSession) runWithPassword(command *exec.Cmd) error {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	theirs := os.NewFile(uintptr(pair[1]), "askpass")
	defer theirs.Close()
	err = unix.SetNonblock(pair[0], true) // Close then ends a waiting read.
	ours := os.NewFile(uintptr(pair[0]), "password")
	if err != nil {
		return errors.Join(err, ours.Close())
	}
	command.Stdin = theirs
	command.Env = append(command.Env, envRootAnswer+"=1", "SUDO_PROMPT="+rootPromptMarker)
	given := make(chan struct{})
	go func() {
		defer close(given)
		defer ours.Close() // A second question gets no answer.
		if count, _ := ours.Read(make([]byte, 1)); count == 1 {
			_, _ = ours.Write(session.password)
		}
	}()
	err = childwork.RunDialog(command)
	_ = ours.Close()
	<-given // The caller clears the password.
	return err
}

// authorizeRoot uses the received password for one authorization, before the operation
// starts, and clears it. Only then may children read this process again, as a release
// engine does. After a failure the stream ends as protected as it is. finish ends
// what the operation may use.
func (input *protectedInput) authorizeRoot(value []byte, operation string) (finish func(), err error) {
	cli := input.root
	finish = cli.rootSession.execute(input.ctx, cli)
	defer clear(value)
	if bytes.ContainsAny(value, "\x00\r\n") {
		return finish, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "the password has a character that no password prompt accepts"}
	}
	cli.rootSession.password = append(value, '\n') // receive left room for it.
	err = cli.rootSession.ask(input.ctx, cli, cli.options.Stderr, operation)
	clear(cli.rootSession.password)
	cli.rootSession.password = nil
	if data, ok := rootRefusalData(err); ok {
		return finish, rpc.RefusalError(rpc.CodeOperationFailed, err.Error(), data)
	}
	if err != nil {
		return finish, err
	}
	return finish, unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0)
}
