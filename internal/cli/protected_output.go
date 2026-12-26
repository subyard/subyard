package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
)

const (
	// protectedOutputLimit is the longest link a resource may return.
	protectedOutputLimit = 8 << 10
	// resourceOutputVariable names the descriptor on which a handler returns the
	// link instead of its standard output.
	resourceOutputVariable = "SUBYARD_RESOURCE_OUTPUT_FD"
)

// protectedOutput carries the link of one confirmed resource operation from its
// handler to the client of rpc --protected-input. The link stays in a pipe
// until the whole operation succeeded and the process is protected.
type protectedOutput struct {
	yard        string
	read, write *os.File
	began       bool // the handler ran, so a failure leaves the result unknown
}

// resourceLinkInvocation reports whether arguments ask a resource for the link
// of its client.
func (cli *CLI) resourceLinkInvocation(definition resource.Definition, arguments []string) bool {
	if definition.Client == nil || definition.Client.Verb == "" || !cli.resourceExactInvocation(definition, arguments) {
		return false
	}
	invocation, err := grammar.ParseResource(arguments)
	return err == nil && invocation.Verb == definition.Client.Verb
}

// linkEndpointRefusal refuses a link that only the owner host could open.
func linkEndpointRefusal(loaded config.Loaded, definition resource.Definition) error {
	if endpoint := ownerapi.PrivateEndpoint(loaded.Environment, *definition.Proxy); endpoint != nil && endpoint.Route == "tailscale" {
		return nil
	}
	return fmt.Errorf("the link needs a Tailscale address that other computers reach: set %s to the owner's Tailscale name, then run yard -Y %s %s %s",
		definition.Proxy.AdvertiseHostSetting, loaded.Context.YardName, definition.Command, definition.BringUp)
}

// attach gives the handler the write end of a new pipe.
func (output *protectedOutput) attach(command *exec.Cmd) (err error) {
	if output.read, output.write, err = os.Pipe(); err != nil {
		return err
	}
	command.Env = append(command.Env, fmt.Sprintf("%s=%d", resourceOutputVariable, 3+len(command.ExtraFiles)))
	command.ExtraFiles = append(command.ExtraFiles, output.write)
	// A handler that ignores the descriptor must not show the link either.
	command.Stdout = io.Discard
	output.began = true
	return nil
}

func (output *protectedOutput) close() {
	if output.read != nil {
		_, _ = output.read.Close(), output.write.Close()
	}
}

// link is the one line the handler returned. Its errors never quote it.
func (output *protectedOutput) link() ([]byte, error) {
	if output.read == nil {
		return nil, errors.New("the app returned no link")
	}
	_ = output.write.Close()
	// A process that the handler left may keep the descriptor open.
	_ = output.read.SetReadDeadline(time.Now().Add(time.Second))
	reader := bufio.NewReaderSize(output.read, protectedOutputLimit+1)
	value, err := reader.ReadSlice('\n') // A longer line does not fit.
	link := bytes.TrimSuffix(value, []byte("\n"))
	if err != nil || len(link) == 0 || reader.Buffered() != 0 ||
		slices.ContainsFunc(link, func(char byte) bool { return char <= ' ' || char > '~' }) {
		clear(value)
		return nil, errors.New("the app did not return one valid link")
	}
	return link, nil
}

// outcome names the read that settles a failure after the handler began.
func (output *protectedOutput) outcome(err error) error {
	if !output.began {
		return err
	}
	return &rpc.Error{Code: rpc.CodeOperationFailed, Message: fmt.Sprintf(
		"no link was delivered and the state of the app is unknown; check yard -Y %s status, then plan again: %s",
		output.yard, rpc.FaultOf(context.Background(), err).Message)}
}

// deliver sends the link once, after the operation succeeded.
func (input *protectedInput) deliver(codec *rpc.Codec, respond func(rpc.Response) error) error {
	// No child starts from here on; see protectProcess.
	if err := protectProcess(); err != nil {
		return fmt.Errorf("protect the link from memory dumps: %w", err)
	}
	link, err := input.output.link()
	if err != nil {
		return err
	}
	defer clear(link)
	if err := context.Cause(input.ctx); err != nil {
		return err
	}
	data, err := json.Marshal(struct {
		OutputBytes int `json:"outputBytes"`
	}{len(link)})
	if err != nil {
		return err
	}
	if err := respond(rpc.Response{Type: "event", Sequence: 1, Revision: 1, Event: rpc.EventOutputReady, Data: data}); err != nil {
		return err
	}
	return codec.WriteRaw(link)
}

// watch cancels the operation when the client closes its input or sends more.
func (input *protectedInput) watch(codec *rpc.Codec) {
	if read, _ := codec.Read(make([]byte, 1)); read != 0 {
		input.refuse(rpc.CodeInvalidParams, "this operation takes no input")
		return
	}
	input.refuse(rpc.CodeCancelled, "the client closed the input before the operation finished")
}
