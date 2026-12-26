// Package resources runs the profile resources of a yard: their handlers, the
// public ingress they own and the activation that follows a yard start.
package resources

import (
	"context"
	"io"
	"net/netip"

	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
)

// Processes runs resource and service handlers and the host tools they need.
type Processes interface {
	// Prepare returns the bounded output of a read-only handler run.
	Prepare(context.Context, resource.HandlerCall) ([]byte, error)
	// Probe runs a read-only handler, killed at once on cancellation.
	Probe(context.Context, resource.HandlerCall) error
	// Script runs a handler that changes something, without a terminal.
	Script(context.Context, resource.HandlerCall) error
	// Session runs a handler on the operator's terminal. run is the handler's
	// own result; err says that the terminal could not be given or taken back.
	Session(context.Context, resource.HandlerCall) (run, err error)
	// ServiceBinding runs the bytes of a service handler that admit accepts. A
	// handler that did not succeed is a resource.HandlerExit.
	ServiceBinding(ctx context.Context, path string, arguments, environment []string, output io.Writer, admit func([]byte) error) error
	// ClearStaleUDP removes the stale connection state of a public UDP endpoint.
	ClearStaleUDP(context.Context, netip.AddrPort) error
	// Endpoints discovers and inspects owner endpoints with the tools on path.
	Endpoints(path string) resourceendpoint.Manager
}
