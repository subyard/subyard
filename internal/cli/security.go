package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/application/security"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func (cli *CLI) runSecurity(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) int {
	request, err := grammar.ParseSecurity(arguments)
	if err != nil {
		cli.errorf("%v", err)
		return 2
	}
	if request.Help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s security [--quiet] [--require-live]\n",
			cli.options.Program)
		return 0
	}
	checker := cli.securityChecker(loaded, cli.options.Stdout, cli.options.Stderr, nil)
	if _, err := checker.CheckSecurity(ctx, request.RequireLive, request.Quiet); err != nil {
		// Quiet output keeps the failures; a failed live read is one.
		if !request.Quiet || !errors.Is(err, domain.ErrSecurityContract) {
			cli.errorf("security: %v", err)
		}
		return 1
	}
	return 0
}

// securityChecker is the one security check of this yard, shared by
// `security` and the status summary, network audit included. The audit keeps
// its host egress check in egress, when given.
func (cli *CLI) securityChecker(loaded config.Loaded, stdout, stderr io.Writer, egress *security.Egress) ports.SecurityChecker {
	incusPort, _ := cli.statusPorts()
	audit := cli.networkAudit(loaded)
	return cli.native().SecurityChecker(resource.SecurityContract{
		RepositoryRoot: cli.options.RepositoryRoot,
		Environment:    loaded.Environment,
		Yard:           loaded.Context,
		Incus:          incusPort,
		Stdout:         stdout,
		Stderr:         stderr,
		ProxyContracts: cli.resources.ProxyContracts(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])),
		Network: func(ctx context.Context) ([]string, []string) {
			return audit.Findings(ctx, egress)
		},
	})
}

// networkAudit audits the host network policy as it applies to one yard. As
// yard network status, it goes on without the yards it cannot read and names
// them.
func (cli *CLI) networkAudit(loaded config.Loaded) security.NetworkAudit {
	return security.NetworkAudit{
		Yard:     loaded.Context,
		Contexts: func() ([]domain.Context, []yardnetwork.UnreadYard, error) { return cli.reportYardContexts(loaded) },
		Policy:   cli.reportNetworkService,
		Sources:  cli.declarationSources,
	}
}
