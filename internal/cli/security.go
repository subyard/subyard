package cli

import (
	"context"
	"errors"
	"fmt"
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
// this yard, observed as yard network status observes it: isolation,
// convergence of the policy and the host egress rules, and the host and LAN
// services the saved policy allows the yard. Each finding is independent.
func (cli *CLI) networkSecurityFindings(ctx context.Context, loaded config.Loaded) (failures, warnings []string) {
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil, nil
	}
	contexts, err := cli.powerYardContexts(loaded)
	if err != nil {
		return []string{"yard network policy could not be read: " + err.Error()}, nil
	}
	service := cli.networkService(contexts)
	if service == nil {
		return nil, nil
	}
	cli.declarationSources(service, contexts)
	yards := make([]yardnetwork.Yard, 0, len(contexts))
	for _, c := range contexts {
		yards = append(yards, networkYard(c))
	}
	yard := networkYard(loaded.Context)
	status, err := service.Status(ctx, yards)
	if err != nil {
		return []string{"yard network policy could not be read: " + err.Error()}, nil
	}
	// A disable that has not applied yet still isolates: not converged.
	if !status.Isolation && !status.AppliedIsolation {
		warnings = append(warnings, "yard network isolation is off: this yard can reach the host, the LAN, the tailnet and other yards")
	}
	if !status.Converged {
		reason := "yard network policy is not converged; run yard network reconcile"
		if status.Diagnostic != "" {
			reason = "yard network policy is not converged: " + status.Diagnostic
		}
		failures = append(failures, reason)
	}
	if service.Egress != nil {
		if err := service.CheckEgress(ctx, ""); errors.Is(err, yardnetwork.ErrEgressHostNetworksChanged) {
			warnings = append(warnings, err.Error())
		} else if err != nil {
			failures = append(failures, "host egress rules: "+err.Error())
		}
	}
	address := ""
	for _, binding := range status.Bindings {
		if binding.Yard.Name == yard.Name {
			address = binding.IPv4
		}
	}
	for _, declared := range status.Services {
		if status.Isolation && declared.From == yard.Name {
			warnings = append(warnings, fmt.Sprintf("the saved yard network policy allows this yard to reach %s/%d at %s (profile %s)",
				declared.Protocol, declared.Port, declared.Destination, declared.Profile))
		}
	}
	// The host firewall commands cover every yard; name only this yard's.
	for _, rule := range status.HostFirewall {
		if address != "" && strings.Contains(rule, " from "+address+" to ") {
			warnings = append(warnings, "UFW is active and Subyard does not manage it; unless already allowed, admit this yard's gateway service as root: "+rule)
		}
	}
	return failures, warnings
}
