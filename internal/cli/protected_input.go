package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/rpc"
	"golang.org/x/sys/unix"
)

const (
	protectedInputForms = "rpc --protected-input accepts keys add, keys rotate and keys resolve --rotate without --file"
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
		return cause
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
			return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "more input arrived than announced"}
		}
		if err != nil && count < size {
			return nil, &rpc.Error{Code: rpc.CodeCancelled, Message: "the input ended before every announced byte arrived"}
		}
	}
	go func() {
		if read, _ := codec.Read(make([]byte, 1)); read != 0 {
			input.refuse(rpc.CodeInvalidParams, "more input arrived than announced")
			return
		}
		input.refuse(rpc.CodeCancelled, "the client closed the input before the value was stored")
	}()
	return value[:size], nil
}

// serveProtectedInput runs one operation whose value follows its confirmation
// on the same stream: plan, confirmed digest with a byte count, input.ready,
// the raw bytes, one result.
func (cli *CLI) serveProtectedInput(ctx context.Context, handler *rpcHandler, session rpc.Handler) int {
	// No core file or debugger of this user may hold the value. The encryption
	// tool inherits only the core limit.
	if err := errors.Join(unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{}), unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)); err != nil {
		cli.errorf("protect the input from memory dumps: %v", err)
		return 1
	}
	// A client that is gone must not end this process through SIGPIPE or
	// SIGHUP in the middle of a write; the end of the input drops it in time.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGPIPE, syscall.SIGHUP)
	defer signal.Stop(signals)

	input := newProtectedInput(ctx)
	defer input.cancel(nil)
	defer context.AfterFunc(ctx, func() { input.refuse(rpc.CodeCancelled, "operation cancelled") })()
	handler.input = input
	codec := rpc.NewCodec(cli.options.Stdin, cli.options.Stdout)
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
	type inputBounds struct {
		MaxBytes int `json:"maxBytes"`
	}
	if err := respond(rpc.Response{Type: "response", Result: struct {
		appoperation.ExactPlan
		Input inputBounds `json:"input"`
	}{exact, inputBounds{protectedInputLimit}}}); err != nil {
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
	case confirmation.InputBytes < 1 || confirmation.InputBytes > protectedInputLimit:
		return request, nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: fmt.Sprintf("inputBytes must be from 1 to %d", protectedInputLimit)}
	}
	if err := validateExactOperationPlan(exact, handler.plans[operationID], confirmation.Digest, handler.now()); err != nil {
		return request, nil, operationRPCError(rpc.CodePlanBindingInvalid, err)
	}
	if err := respond(rpc.Response{Type: "event", Sequence: 1, Revision: 1, Event: rpc.EventInputReady, Data: json.RawMessage(`{}`)}); err != nil {
		return request, nil, err
	}
	value, err := awaitInput(input.ctx, func() ([]byte, error) { return input.receive(codec, confirmation.InputBytes) })
	if err != nil {
		return request, nil, err
	}
	defer clear(value)
	input.value = bytes.NewReader(value)
	expiry.Stop()
	wait := time.AfterFunc(protectedInputLockWait, func() {
		input.refuse(rpc.CodeDeadlineExceeded, "another change of this host is still running; nothing was stored")
	})
	defer wait.Stop()
	params, err := json.Marshal(map[string]any{"confirmed": true, "digest": confirmation.Digest})
	if err != nil {
		return request, nil, err
	}
	result, err = call(params)
	return request, result, err
}
