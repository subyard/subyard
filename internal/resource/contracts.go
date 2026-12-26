package resource

import (
	"context"
	"io"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// StatusContract is what the native status facts of one yard read. It and
// SecurityContract live here, not in ports, because they hold definitions of
// this package and of profile, which both import ports.
type StatusContract struct {
	Environment  map[string]string
	Resources    []Definition
	Integrations []profile.IntegrationDefinition
	Profiles     []profile.Definition
	// Program is the command that repair hints name.
	Program  string
	Incus    ports.Incus
	Executor ports.InstanceExecutor
	Security ports.SecurityChecker
}

// SecurityContract is what the native security check of one yard reads and
// where it reports.
type SecurityContract struct {
	RepositoryRoot string
	Environment    map[string]string
	Yard           domain.Context
	Incus          ports.Incus
	Stdout, Stderr io.Writer
	ProxyContracts []ProxyContract
	// Network audits the yard network policy of this yard. It runs only when
	// Incus is reachable.
	Network func(context.Context) (failures, warnings []string)
}
