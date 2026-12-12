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
		// Quiet output keeps the failures; a failed live read is one.
		if !quiet || !errors.Is(err, securityruntime.ErrContract) {
			cli.errorf("security: %v", err)
		}
		return 1
	}
	return 0
}

// networkSecurityFindings audits the yard network policy as it applies to
// this yard, observed as yard network status observes it: isolation,
// convergence of the policy and the host egress rules, and the host and LAN
// services the saved policy allows the yard. It collects every failure it
// can determine; one that needs a failed read is skipped.
func (cli *CLI) networkSecurityFindings(ctx context.Context, loaded config.Loaded) (failures, warnings []string) {
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil, nil
	}
	var refusals []error
	// As yard network status, the audit needs every registered yard.
	contexts, err := cli.powerYardContexts(loaded)
	if err != nil {
		return []string{"yard network policy could not be checked: " + err.Error()}, nil
	}
	service := cli.networkService(contexts)
	if service == nil {
		return refusalMessages(refusals), nil
	}
	cli.declarationSources(service, contexts)
	yards := make([]yardnetwork.Yard, 0, len(contexts))
	for _, c := range contexts {
		yards = append(yards, networkYard(c))
	}
	yard := networkYard(loaded.Context)
	// One read of the policy and one of the network serve every check, so
	// they agree on its revision and on the bridges.
	stored, err := service.Host.ReadPolicy(ctx)
	var assessment yardnetwork.HostAssessment
	var status yardnetwork.Status
	if err != nil {
		refusals = append(refusals, fmt.Errorf("yard network policy could not be read: %w", err))
		assessment = service.AssessPolicy(ctx, stored, err, yards)
		if assessment.Read != nil {
			refusals = append(refusals, fmt.Errorf("yard networks could not be read: %w", assessment.Read))
		}
	} else {
		// A failed network read is the status diagnostic.
		status, assessment = service.StatusAssessment(ctx, stored, yards)
	}
	// An absent policy store is no policy: the host egress rules must be gone.
	failure, warning := egressFinding(domain.CollectRefusals(assessment.Egress...))
	refusals = append(refusals, failure)
	if warning != "" {
		warnings = append(warnings, warning)
	}
	// Without isolation a bridge finding refuses nothing.
	for _, finding := range assessment.Bridges {
		if assessment.Isolated {
			refusals = append(refusals, finding)
		} else {
			warnings = append(warnings, finding.Error())
		}
	}
	if err != nil {
		return refusalMessages(refusals), warnings
	}
	// A disable that has not applied yet still isolates: not converged, and
	// its service exceptions still apply.
	active := status.Isolation || status.AppliedIsolation
	if !active {
		warnings = append(warnings, "yard network isolation is off: Subyard does not restrict this yard's access to the host, the LAN, the tailnet and other yards")
	}
	if !status.Converged {
		reason := errors.New("yard network policy is not converged; run yard network reconcile")
		if status.Diagnostic != "" {
			reason = errors.New("yard network policy is not converged: " + status.Diagnostic)
		}
		refusals = append(refusals, reason)
	}
	address := ""
	for _, binding := range status.Bindings {
		if binding.Yard.Name == yard.Name {
			address = binding.IPv4
		}
	}
	for _, declared := range status.Services {
		if active && declared.From == yard.Name {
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
	return refusalMessages(refusals), warnings
}

// egressFinding grades a host egress check: rules that miss the saved policy
// fail; a change of the host's own networks, which the next start or
// reconcile covers, only warns.
func egressFinding(err error) (failure error, warning string) {
	switch {
	case err == nil:
		return nil, ""
	case errors.Is(err, yardnetwork.ErrEgressHostNetworksChanged):
		return nil, err.Error()
	default:
		return fmt.Errorf("host egress rules: %w", err), ""
	}
}

// refusalMessages lists the collected refusals in their stable order.
func refusalMessages(refusals []error) []string {
	collected := domain.CollectRefusals(refusals...)
	if collected == nil {
		return nil
	}
	var causes []error
	if many, ok := collected.(*domain.Refusals); ok {
		causes = many.Unwrap()
	} else {
		causes = []error{collected}
	}
	messages := make([]string, 0, len(causes))
	for _, cause := range causes {
		messages = append(messages, cause.Error())
	}
	return messages
}
