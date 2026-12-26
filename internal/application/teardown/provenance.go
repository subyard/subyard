// Package teardown removes yards from the host.
package teardown

import (
	"context"

	"github.com/Subyard/Subyard/internal/uninstall"
)

// Provenance proves what an installation of an earlier release created.
type Provenance interface {
	// ProducerEvidence reads the host services that the sealed release recorded.
	ProducerEvidence(ctx context.Context, runtimeRoot string) (uninstall.ProducerEvidence, error)
	// VerifyLegacySource accepts only a sealed release that created unmarked projects.
	VerifyLegacySource(ctx context.Context, runtimeRoot string) error
}
