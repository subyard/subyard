package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"time"

	"github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
)

// OwnerSession owns one SSH process for negotiation, preview, confirmation,
// and execution. Closing it discards owner-side plans; there is no replay path.
type OwnerSession struct {
	codec        *rpc.Codec
	close        func() error
	diagnostics  func() []byte
	capabilities []string
	stopLimit    time.Duration
}

const cancelRequestID = "cancel"

// ownerStopLimit bounds the wait for an owner that was asked to stop an operation.
const ownerStopLimit = 2 * time.Minute

var _ owners.Session = (*OwnerSession)(nil)

// NewOwnerSession is a session over an established connection.
func NewOwnerSession(codec *rpc.Codec, close func() error) *OwnerSession {
	return &OwnerSession{codec: codec, close: close, stopLimit: ownerStopLimit}
}

// OpenSession starts the owner's RPC engine for a yard at a destination, run
// with environment from directory.
func (ssh OwnerSSH) OpenSession(ctx context.Context, destination, yard string, environment []string, directory string) (*OwnerSession, error) {
	process, err := SSHYard(ssh.Program, destination, yard, ssh.ConnectTimeout)
	if err != nil {
		return nil, err
	}
	options, err := SSHOptions(ctx, process.Program, destination)
	if err != nil {
		return nil, err
	}
	process.Arguments = append(options, process.Arguments...)
	// A cancelled call may still have to ask the owner to stop; see Call.
	sessionContext, cancel := context.WithCancel(context.WithoutCancel(ctx))
	command := exec.CommandContext(sessionContext, process.Program, process.Arguments...)
	command.Env = environment
	command.Dir = directory
	stderr := &childwork.BoundedOutput{Limit: rpc.MaxFrameSize}
	command.Stderr = stderr
	childwork.Probe(command)
	input, err := command.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	// Own the read end separately: Cmd.Wait must not close unread final frames.
	output, remoteOutput, err := os.Pipe()
	if err != nil {
		cancel()
		_ = input.Close()
		return nil, err
	}
	command.Stdout = remoteOutput
	if err = command.Start(); err != nil {
		cancel()
		_ = input.Close()
		_ = output.Close()
		_ = remoteOutput.Close()
		return nil, err
	}
	_ = remoteOutput.Close()
	done := make(chan struct{})
	go func() { _ = command.Wait(); close(done) }()
	session := &OwnerSession{codec: rpc.NewCodec(output, input), diagnostics: stderr.Bytes, stopLimit: ownerStopLimit}
	var once sync.Once
	session.close = func() error {
		once.Do(func() { _ = input.Close(); cancel(); _ = output.Close(); <-done })
		return nil
	}
	return session, nil
}

func (session *OwnerSession) Close() error { return session.close() }

func (session *OwnerSession) Diagnostics() []byte { return session.diagnostics() }

func (session *OwnerSession) Capabilities() []string { return session.capabilities }

// Call sends one request and waits for its response. Cancellation closes the
// session. An owner that is changing something is first asked to stop, and Call
// returns when it has: a closed connection alone lets the owner finish.
func (session *OwnerSession) Call(ctx context.Context, method, operationID string, params any, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	finished := make(chan struct{})
	defer close(finished)
	var writing sync.Mutex
	stop := context.AfterFunc(ctx, func() {
		if method == rpc.MethodOperationExecute || method == rpc.MethodProjectCopyFinalize {
			// The connection may be stalled, so the limit also covers the write.
			limit := time.AfterFunc(session.stopLimit, func() { _ = session.close() })
			defer limit.Stop()
			writing.Lock()
			err := session.codec.Write(rpc.Request{Version: rpc.ProtocolVersion, Type: "cancel", ID: cancelRequestID, OperationID: operationID})
			writing.Unlock()
			if err == nil {
				<-finished
				return
			}
		}
		_ = session.close()
	})
	defer stop()
	payload, err := json.Marshal(params)
	if err != nil {
		return err
	}
	request := rpc.Request{Version: rpc.ProtocolVersion, Type: "request", ID: method, Method: method, OperationID: operationID, Params: payload}
	// Enforce controller deadlines through session cancellation, without sending
	// an absolute timestamp to an owner whose wall clock may differ.
	writing.Lock()
	err = session.codec.Write(request)
	writing.Unlock()
	if err != nil {
		return fmt.Errorf("owner RPC disconnected: %w", err)
	}
	for events := 0; events < 4096; events++ {
		response, err := session.codec.ReadResponse()
		if err != nil {
			return fmt.Errorf("owner RPC disconnected: %w", err)
		}
		if response.Version != rpc.ProtocolVersion || response.OperationID != operationID {
			return errors.New("owner RPC response identity mismatch")
		}
		if response.Type == "event" || response.Type == "response" && response.ID == cancelRequestID {
			continue
		}
		if response.Type != "response" || response.ID != request.ID {
			return errors.New("owner RPC response identity mismatch")
		}
		if response.Error != nil {
			return response.Error
		}
		encoded, err := json.Marshal(response.Result)
		if err != nil {
			return err
		}
		return json.Unmarshal(encoded, result)
	}
	return errors.New("owner RPC event limit exceeded")
}

func (session *OwnerSession) Negotiate(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var response struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := session.Call(ctx, rpc.MethodRpcNegotiate, "", struct{}{}, &response); err != nil {
		return err
	}
	if !slices.Contains(response.Capabilities, rpc.CapabilityOperationExactPlanV1) {
		return errors.New("owner does not support exact operation plans; update Subyard on the owner host")
	}
	session.capabilities = slices.Clone(response.Capabilities)
	return nil
}

func (session *OwnerSession) RequireOperationSteps() error {
	if !slices.Contains(session.capabilities, rpc.CapabilityOperationStepsV1) {
		return errors.New("owner does not support complete operation steps; update Subyard on the owner host")
	}
	return nil
}

func (session *OwnerSession) Execute(ctx context.Context, exact operation.ExactPlan) (operation.OwnerResponse, error) {
	var response operation.OwnerResponse
	err := session.Call(ctx, rpc.MethodOperationExecute, exact.Plan.OperationID, struct {
		Confirmed bool   `json:"confirmed"`
		Digest    string `json:"digest"`
	}{true, exact.Digest}, &response)
	if err != nil {
		return operation.OwnerResponse{}, err
	}
	if response.Plan.OperationID != exact.Plan.OperationID || response.Result.OperationID != exact.Plan.OperationID {
		return operation.OwnerResponse{}, errors.New("owner execution response identity mismatch")
	}
	return response, nil
}

func (session *OwnerSession) Plan(ctx context.Context, operationID string, params any) (operation.ExactPlan, error) {
	var exact operation.ExactPlan
	err := session.Call(ctx, rpc.MethodOperationPlan, operationID, params, &exact)
	return exact, err
}

func (session *OwnerSession) FinalizeProject(ctx context.Context, exact operation.ExactPlan, response *operation.OwnerResponse) error {
	return session.Call(ctx, rpc.MethodProjectCopyFinalize, exact.Plan.OperationID, struct {
		Digest string `json:"digest"`
	}{exact.Digest}, response)
}

func (session *OwnerSession) Projects(ctx context.Context, operationID string) ([]domain.ProjectRecord, error) {
	var response struct {
		Projects    []domain.ProjectRecord     `json:"projects"`
		Observation *domain.ProjectObservation `json:"observation,omitempty"`
	}
	err := session.Call(ctx, rpc.MethodProjectList, operationID, struct {
		Live bool `json:"live"`
	}{false}, &response)
	return response.Projects, err
}
