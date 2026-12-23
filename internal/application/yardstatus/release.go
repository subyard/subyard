package yardstatus

import (
	"context"
	"fmt"
	"slices"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// ReleaseReadiness inspects the installed release of this host. inspect is nil
// when there is no installation to read.
func ReleaseReadiness(ctx context.Context, inspect func(context.Context) (releasetransition.Outcome, error)) *domain.ReleaseReadiness {
	unknown := &domain.ReleaseReadiness{
		Status: "unknown", Message: "installed release readiness could not be verified",
		Next: "yard migrate --check",
	}
	if inspect == nil {
		return unknown
	}
	probeCtx, cancel := context.WithTimeout(ctx, profile.ReadinessTimeout)
	defer cancel()
	outcome, err := inspect(probeCtx)
	if err != nil || probeCtx.Err() != nil {
		return unknown
	}
	return ReleaseReadinessResult(outcome)
}

// ReleaseReadinessResult is the bounded readiness an owner reports for outcome.
func ReleaseReadinessResult(outcome releasetransition.Outcome) *domain.ReleaseReadiness {
	warnings := outcome.Warnings
	if len(warnings) > 33 {
		warnings = append(slices.Clone(warnings[:32]), fmt.Sprintf("%d additional release warnings; run yard migrate --check", len(warnings)-32))
	}
	return &domain.ReleaseReadiness{
		Status: string(outcome.Status), Code: string(outcome.Code),
		Message: outcome.Message, Next: outcome.Retry, Warnings: warnings,
	}
}
