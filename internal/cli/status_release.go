package cli

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

func (cli *CLI) releaseReadiness(ctx context.Context) *domain.ReleaseReadiness {
	unknown := &domain.ReleaseReadiness{
		Status: "unknown", Message: "installed release readiness could not be verified",
		Next: "yard migrate --check",
	}
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return unknown
	}
	runtimeConfig := cli.releaseRuntimeConfig(releaseruntime.RuntimeContext{
		DataHome: options.DataHome, ConfigHome: options.ConfigHome, RuntimeRoot: options.RuntimeRoot,
	})
	runtimeConfig.Stdout, runtimeConfig.Stderr, runtimeConfig.Progress = io.Discard, io.Discard, io.Discard
	runtime := releaseruntime.New(runtimeConfig)
	defer runtime.Close()
	probeCtx, cancel := context.WithTimeout(ctx, profile.ReadinessTimeout)
	defer cancel()
	outcome, err := runtime.InspectCurrentReadiness(probeCtx, options.ConfigHome)
	if err != nil || probeCtx.Err() != nil {
		return unknown
	}
	return releaseReadinessResult(outcome)
}

func releaseReadinessResult(outcome releasetransition.Outcome) *domain.ReleaseReadiness {
	warnings := outcome.Warnings
	if len(warnings) > 33 {
		warnings = append(slices.Clone(warnings[:32]), fmt.Sprintf("%d additional release warnings; run yard migrate --check", len(warnings)-32))
	}
	return &domain.ReleaseReadiness{
		Status: string(outcome.Status), Code: string(outcome.Code),
		Message: outcome.Message, Next: outcome.Retry, Warnings: warnings,
	}
}

func (cli *CLI) printReleaseReadiness(readiness *domain.ReleaseReadiness, ownerEndpoint string) {
	if readiness == nil {
		readiness = &domain.ReleaseReadiness{
			Status: "unknown", Message: "owner did not report installed release readiness",
			Next: "yard migrate --check",
		}
	}
	switch readiness.Status {
	case string(releasetransition.StatusReady):
		fmt.Fprintln(cli.options.Stdout, "  release  OK (ready)")
	case "unknown":
		fmt.Fprintln(cli.options.Stdout, "  release  unknown")
	default:
		fmt.Fprintf(cli.options.Stdout, "  release  NOT OK (%s)\n", readiness.Status)
	}
	for _, warning := range readiness.Warnings {
		fmt.Fprintf(cli.options.Stdout, "    warning: %s\n", warning)
	}
	if readiness.Status == string(releasetransition.StatusReady) {
		return
	}
	if readiness.Message != "" {
		fmt.Fprintf(cli.options.Stdout, "    %s\n", readiness.Message)
	}
	if readiness.Code != "" {
		fmt.Fprintf(cli.options.Stdout, "    code: %s\n", readiness.Code)
	}
	if readiness.Next != "" {
		location := ""
		if ownerEndpoint != "" {
			location = " on owner " + ownerEndpoint
		}
		fmt.Fprintf(cli.options.Stdout, "    next%s: %s\n", location, readiness.Next)
	}
}
