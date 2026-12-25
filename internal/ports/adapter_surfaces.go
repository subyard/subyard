package ports

import (
	"context"
	"time"
)

// IncusReader is the required read-only Incus surface for reconciliation and reset.
// Mutation capabilities remain separate Runtime dependencies or optional ports.
type IncusReader interface {
	Incus
	InstanceInventory
	TeardownInventoryReader
	TeardownSharedInventoryReader
	HostBridge(context.Context, string) (string, map[string]string, error)
}

// AdapterAction is one shell adapter action: its program and how it runs.
type AdapterAction struct {
	Path     string
	Direct   bool
	Capture  bool
	Refusals bool // A direct action can return a public refusal in its final stderr line.
	Timeout  time.Duration
	// ExitErrors are the typed errors of a direct action's own exit statuses.
	ExitErrors map[int]error
}
