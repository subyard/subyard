package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"golang.org/x/sys/unix"
)

const (
	protectedInputForms = "rpc --protected-input accepts keys add, keys rotate and keys resolve --rotate without --file, profile setup with --field, and the verb of an app that returns a link"
	// protectedInputLimit is the largest value the credential ledger stores.
	protectedInputLimit = 1 << 20
)

// protectedInputLockWait bounds how long a received value waits for other
// writers of the owner before it is dropped. Tests shorten it.
var protectedInputLockWait = 30 * time.Second

// protectedInput is the value of one confirmed operation. The operation reads
// it under the ledger lock: until then a lost client, a signal or a deadline
// cancels the operation, and from then on nothing does, so a write is never
// cut between its steps.
type protectedInput struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelCauseFunc
	taken  bool
	value  *bytes.Reader
	obtain func() error     // asks the client for the value, once the operation is admitted
	output *protectedOutput // set by an operation that returns a link and reads no value
	root   *CLI             // set in rpc --root-password: the value is the password of its root session
}

func newProtectedInput(parent context.Context) *protectedInput {
	input := &protectedInput{value: bytes.NewReader(nil)}
	input.ctx, input.cancel = context.WithCancelCause(context.WithoutCancel(parent))
	return input
}

func (input *protectedInput) Read(buffer []byte) (int, error) {
	input.mu.Lock()
	defer input.mu.Unlock()
	if !input.taken {
		if err := context.Cause(input.ctx); err != nil {
			return 0, err
		}
		input.taken = true
	}
	return input.value.Read(buffer)
}

// refuse drops the operation unless it has already read the value.
func (input *protectedInput) refuse(code rpc.ErrorCode, message string) {
	input.mu.Lock()
	defer input.mu.Unlock()
	if !input.taken {
		input.cancel(&rpc.Error{Code: code, Message: message})
	}
}

// outcome is err, or the reason the operation ended before it read the value.
func (input *protectedInput) outcome(err error) error {
	input.mu.Lock()
	defer input.mu.Unlock()
	if cause := context.Cause(input.ctx); err != nil && !input.taken && cause != nil {
		err = cause
	}
	if err != nil && input.output != nil {
		return input.output.outcome(err)
	}
	return err
}

// awaitInput runs one blocking read of the stream until ctx ends.
func awaitInput[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := read()
		done <- outcome{value, err}
	}()
	select {
	case read := <-done:
		return read.value, read.err
	case <-ctx.Done():
		var none T
		return none, context.Cause(ctx)
	}
}

// receive reads exactly size raw bytes, then watches the stream: until the
// operation reads the value, its end or another byte drops the operation.
func (input *protectedInput) receive(codec *rpc.Codec, size int) ([]byte, error) {
	value := make([]byte, size+1)
	for count := 0; count < size; {
		read, err := codec.Read(value[count:])
		if count += read; count > size {
			clear(value)
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "more input arrived than announced"}
		}
		if err != nil && count < size {
			clear(value)
			return nil, &rpc.Error{Code: rpc.CodeCancelled, Message: "the input ended before every announced byte arrived"}
		}
	}
	go func() {
		if read, _ := codec.Read(make([]byte, 1)); read != 0 {
			input.refuse(rpc.CodeInvalidParams, "more input arrived than announced")
			return
		}
		if input.root != nil {
			input.refuse(rpc.CodeCancelled, "the client closed the input before the operation finished")
			return
		}
		input.refuse(rpc.CodeCancelled, "the client closed the input before the value was stored")
	}()
	return value[:size], nil
}

// protectProcess keeps the value out of core files and from any debugger of this
// user. The encryption tool inherits only the core limit. From then on no child
// can open /proc/<pid>/fd of this process, which a verified release engine
// does, so every release inspection comes before it. Tests make it fail.
var protectProcess = func() error {
	leaveTerminal()
	return forbidDumps()
}

// leaveTerminal leaves the client's process group, whose terminal would send
// Ctrl+C to the tools of a started write; a client that ends by it closes the
// input. It gives up the terminal too, which would stop a tool that asks there
// or, under stty tostop, writes there. ssh-keygen hangs even when it
// ignores the signal; without a terminal it fails. A session leader keeps both:
// it is the terminal's foreground, and giving it up would hang up the client.
func leaveTerminal() {
	if err := unix.Setpgid(0, 0); err != nil {
		return
	}
	if terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
		_ = unix.IoctlSetInt(int(terminal.Fd()), unix.TIOCNOTTY, 0)
		_ = terminal.Close()
	}
}

// serveProtectedInput runs one operation whose value follows its confirmation
// on the same stream: plan, confirmed digest with a byte count, input.ready,
// the raw bytes, one result. The bytes of a link go to the client instead, after
// output.ready. With rootPassword the stream runs any operation of a session, and
// the value is optional: the password for its root steps.
func (cli *CLI) serveProtectedInput(ctx context.Context, handler *rpcHandler, session rpc.Handler, rootPassword bool) int {
	// A client that is gone must not end this process through SIGPIPE or
	// SIGHUP in the middle of a write; the end of the input drops it in time.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGPIPE, syscall.SIGHUP)
	defer signal.Stop(signals)

	input := newProtectedInput(ctx)
	defer input.cancel(nil)
	defer context.AfterFunc(ctx, func() { input.refuse(rpc.CodeCancelled, "operation cancelled") })()
	handler.stream = input
	if rootPassword {
		input.root = cli
	} else {
		handler.input = input
	}
	// A value sent too early stays in the pipe until the process is protected.
	codec := rpc.NewStreamCodec(cli.options.Stdin, cli.options.Stdout)
	request, result, err := input.run(codec, handler, session)
	response := rpc.Response{Version: rpc.ProtocolVersion, Type: "response", ID: request.ID, OperationID: request.OperationID, Result: result}
	if err = input.outcome(err); err != nil {
		response.Result, response.Error = nil, rpc.FaultOf(context.Background(), err)
	}
	if writeErr := codec.Write(response); writeErr != nil || err != nil {
		return 1
	}
	return 0
}

// run returns the request it answers, so an error reaches the right one.
func (input *protectedInput) run(codec *rpc.Codec, handler *rpcHandler, session rpc.Handler) (request rpc.Request, result any, err error) {
	next := func(method, operationID string) error {
		var err error
		request, err = awaitInput(input.ctx, func() (rpc.Request, error) { return codec.ReadStreamRequest(method) })
		if request.OperationID == "" {
			request.OperationID = operationID
		}
		if request.OperationID == "" {
			request.OperationID = request.ID
		}
		return err
	}
	call := func(params json.RawMessage) (any, error) {
		return session.Handle(input.ctx, rpc.Call{ID: request.ID, OperationID: request.OperationID, Method: request.Method, Params: params}, nil)
	}
	respond := func(response rpc.Response) error {
		response.Version, response.ID, response.OperationID = rpc.ProtocolVersion, request.ID, request.OperationID
		return codec.Write(response)
	}

	if err := next(rpc.MethodOperationPlan, ""); err != nil {
		return request, nil, err
	}
	planned, err := call(request.Params)
	if err != nil {
		return request, nil, err
	}
	exact, ok := planned.(appoperation.ExactPlan)
	if !ok {
		return request, nil, &rpc.Error{Code: rpc.CodeExactPlanRequired, Message: "protected input requires an exact plan"}
	}
	operationID := request.OperationID
	expiry := time.AfterFunc(exact.ExpiresAt.Sub(handler.now()), func() {
		input.refuse(rpc.CodePlanStale, "operation plan expired")
	})
	defer expiry.Stop()
	type bounds struct {
		Kind     string `json:"kind,omitempty"`
		MaxBytes int    `json:"maxBytes"`
	}
	offer := struct {
		appoperation.ExactPlan
		Input  *bounds `json:"input,omitempty"`
		Output *bounds `json:"output,omitempty"`
	}{ExactPlan: exact}
	least := 1
	switch {
	case input.output != nil:
		offer.Output = &bounds{MaxBytes: protectedOutputLimit}
		defer input.output.close()
	case input.root == nil:
		offer.Input = &bounds{MaxBytes: protectedInputLimit}
	default:
		least = 0
		if state, _ := input.root.rootAuthorization(input.ctx); state == domain.RootAuthorizationPrompt {
			offer.Input = &bounds{Kind: rootPasswordKind, MaxBytes: rootPasswordLimit}
		}
	}
	if err := respond(rpc.Response{Type: "response", Result: offer}); err != nil {
		return request, nil, err
	}

	if err := next(rpc.MethodOperationExecute, operationID); err != nil {
		return request, nil, err
	}
	var confirmation struct {
		Confirmed  bool   `json:"confirmed"`
		Digest     string `json:"digest"`
		InputBytes int    `json:"inputBytes"`
	}
	switch err := decodeRPCParams(request.Params, &confirmation); {
	case err != nil:
		return request, nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "execute takes confirmed, digest and inputBytes"}
	case request.OperationID != operationID:
		return request, nil, &rpc.Error{Code: rpc.CodePlanNotFound, Message: "this stream plans one operation"}
	case !confirmation.Confirmed:
		return request, nil, &rpc.Error{Code: rpc.CodeConfirmationRequired, Message: "execute requires confirmed=true"}
	case offer.Input == nil:
		if confirmation.InputBytes != 0 {
			return request, nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "this operation takes no inputBytes"}
		}
	case confirmation.InputBytes < least || confirmation.InputBytes > offer.Input.MaxBytes:
		return request, nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: fmt.Sprintf("inputBytes must be from %d to %d", least, offer.Input.MaxBytes)}
	}
	release := func() {}
	// operation.execute checks the digest and admits the operation first.
	input.obtain = func() error {
		if confirmation.InputBytes == 0 {
			expiry.Stop()
			go input.watch(codec)
			return nil
		}
		if err := protectProcess(); err != nil {
			return &rpc.Error{Code: rpc.CodeInternal, Message: fmt.Sprintf("protect the input from memory dumps: %v", err)}
		}
		if err := respond(rpc.Response{Type: "event", Sequence: 1, Revision: 1, Event: rpc.EventInputReady, Data: json.RawMessage(`{}`)}); err != nil {
			return err
		}
		value, err := awaitInput(input.ctx, func() ([]byte, error) { return input.receive(codec, confirmation.InputBytes) })
		if err != nil {
			return err
		}
		expiry.Stop()
		if input.root != nil {
			release, err = input.authorizeRoot(value, exact.Plan.Command)
			return err
		}
		input.value = bytes.NewReader(value)
		wait := time.AfterFunc(protectedInputLockWait, func() {
			input.refuse(rpc.CodeDeadlineExceeded, "another change of this host is still running; nothing was stored")
		})
		release = func() { wait.Stop(); clear(value) }
		return nil
	}
	defer func() { release() }()
	result, err = call(request.Params)
	if err == nil && input.output != nil {
		err = input.deliver(codec, respond)
	}
	return request, result, err
}
