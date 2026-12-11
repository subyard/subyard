package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/securityruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func (cli *CLI) runSecurity(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) int {
	quiet := false
	requireLive := false
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "--quiet":
			quiet = true
		case "--require-live":
			requireLive = true
		case "-h", "--help":
			fmt.Fprintf(cli.options.Stdout, "Usage: %s security [--quiet] [--require-live]\n",
				cli.options.Program)
			return 0
		default:
			cli.errorf("unknown option %q", argument)
			return 2
		}
	}
	incusPort, _ := cli.statusPorts()
	checker := securityruntime.Runtime{
		RepositoryRoot: cli.options.RepositoryRoot,
		Environment:    loaded.Environment,
		Yard:           loaded.Context,
		Incus:          incusPort,
		Stdout:         cli.options.Stdout,
		Stderr:         cli.options.Stderr,
		ProxyContracts: cli.resources.ProxyContracts(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])),
	}
	checker.Network = func(ctx context.Context) ([]string, []string) {
		return cli.networkSecurityFindings(ctx, loaded)
	}
	if _, err := checker.CheckSecurity(ctx, requireLive, quiet); err != nil {
		if !quiet {
			cli.errorf("security: %v", err)
		}
		return 1
	}
	return 0
}

// networkSecurityFindings audits the yard network policy as it applies to
// this yard: isolation, convergence of the policy and the host egress
// rules, the host and LAN services it may reach and published ports that
// an earlier release left open to other yards.
func (cli *CLI) networkSecurityFindings(ctx context.Context, loaded config.Loaded) (failures, warnings []string) {
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil, nil
	}
	service := cli.networkService([]domain.Context{loaded.Context})
	if service == nil {
		return nil, nil
	}
	yard := networkYard(loaded.Context)
	status, err := service.Status(ctx, []yardnetwork.Yard{yard})
	if err != nil {
		return []string{"yard network policy could not be read: " + err.Error()}, nil
	}
	// A disable that has not applied yet still isolates: not converged.
	if !status.Isolation && !status.AppliedIsolation {
		warnings = append(warnings, "yard network isolation is off: this yard can reach the host, the LAN, the tailnet and other yards")
	}
	if !status.Converged {
		failures = append(failures, "yard network policy is not converged; run yard network reconcile")
	}
	if service.Egress != nil {
		if err := service.CheckEgress(ctx, ""); errors.Is(err, yardnetwork.ErrEgressHostNetworksChanged) {
			warnings = append(warnings, err.Error())
		} else if err != nil {
			failures = append(failures, "host egress rules: "+err.Error())
		}
	}
	for _, declared := range status.Services {
		if status.Isolation && declared.From == yard.Name {
			warnings = append(warnings, fmt.Sprintf("yard network service %s/%d at %s is open to this yard (profile %s)",
				declared.Protocol, declared.Port, declared.Destination, declared.Profile))
		}
	}
	for _, rule := range status.HostFirewall {
		warnings = append(warnings, "UFW is active and Subyard does not manage it; unless already allowed, admit a gateway service as root: "+rule)
	}
	if slices.Contains(status.Unrestricted, yard.Name) {
		warnings = append(warnings, yardnetwork.UnrestrictedDiagnostic([]string{yard.Name}))
	}
	return failures, warnings
}
