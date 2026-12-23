package cli

import (
	"context"
	"fmt"

	"github.com/Subyard/Subyard/internal/application/yardstatus"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

func (cli *CLI) releaseReadiness(ctx context.Context) *domain.ReleaseReadiness {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return yardstatus.ReleaseReadiness(ctx, nil)
	}
	return yardstatus.ReleaseReadiness(ctx, func(ctx context.Context) (releasetransition.Outcome, error) {
		return cli.inspectReleaseReadiness(ctx, options)
	})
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
