// Package security audits the yard network policy of one yard for the security
// check and for status, which share one read of the host egress rules.
package security

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Contract is what the native security check of one yard reads and where it
// reports.
type Contract struct {
	RepositoryRoot string
	Environment    map[string]string
	Yard           domain.Context
	Incus          ports.Incus
	Stdout, Stderr io.Writer
	ProxyContracts []resource.ProxyContract
	// Network is the network policy audit.
	Network func(context.Context) (failures, warnings []string)
}

// Egress keeps one read's host egress check from its security audit.
type Egress struct {
	Checked bool
	Err     error
}

// NetworkAudit audits the host network policy as it applies to Yard.
type NetworkAudit struct {
	Yard domain.Context
	// Contexts are the registered local yards, and apart those that could not
	// be read.
	Contexts func() ([]domain.Context, []yardnetwork.UnreadYard, error)
	// Policy is the host network policy of yards; nil without one.
	// It reports: broken stable yard IDs leave out only their yards.
	Policy func(yards []domain.Context) *yardnetwork.Service
	// Sources adds the services that the settings of yards declare.
	Sources func(policy *yardnetwork.Service, yards []domain.Context)
}

// Findings audits the yard network policy as it applies to
// this yard, observed as yard network status observes it: isolation,
// convergence of the policy and the host egress rules, and the host and LAN
// services the saved policy allows the yard. It collects every failure it
// can determine; one that needs a failed read is skipped. A registered yard
// that could not be read fails the audit beside the findings of the others.
// It keeps its host egress check in egress, when given.
func (audit NetworkAudit) Findings(ctx context.Context, egress *Egress) (failures, warnings []string) {
	if audit.Yard.AccessKind != domain.AccessLocal {
		return nil, nil
	}
	var refusals []error
	contexts, unread, err := audit.Contexts()
	if err != nil {
		return []string{"yard network policy could not be checked: " + err.Error()}, nil
	}
	notChecked := yardnetwork.UnreadRefusals(unread, yardnetwork.NotChecked)
	// The status leaves out more yards, such as one with a broken binding.
	defer func() {
		var incomplete []string
		for _, refusal := range notChecked {
			incomplete = append(incomplete, "network policy: "+refusal.Error())
		}
		failures = append(incomplete, failures...)
	}()
	service := audit.Policy(contexts)
	if service == nil {
		return refusalMessages(refusals), nil
	}
	audit.Sources(service, contexts)
	yards := make([]yardnetwork.Yard, 0, len(contexts))
	for _, c := range contexts {
		yards = append(yards, yardnetwork.ContextYard(c))
	}
	yard := yardnetwork.ContextYard(audit.Yard)
	// One read of the policy serves every check, so they agree on its revision.
	stored, err := service.Host.ReadPolicy(ctx)
	if err != nil {
		refusals = append(refusals, fmt.Errorf("yard network policy could not be read: %w", err))
	}
	// An absent policy store is no policy: the host egress rules must be gone.
	if service.Egress != nil && (err == nil || errors.Is(err, yardnetwork.ErrPolicyStoreAbsent)) {
		egressErr := service.CheckEgressOf(ctx, stored.Policy, yard.Network)
		if egress != nil {
			*egress = Egress{Checked: true, Err: egressErr}
		}
		// Without isolation a foreign bridge port refuses nothing.
		var finding *yardnetwork.BridgePortError
		if !stored.Policy.Isolation && !stored.Policy.AppliedIsolation && errors.As(egressErr, &finding) && egressErr == error(finding) {
			warnings, egressErr = append(warnings, finding.Error()), nil
		}
		failure, warning := egressFinding(egressErr)
		refusals = append(refusals, failure)
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}
	if err != nil {
		return refusalMessages(refusals), warnings
	}
	status, err := service.StatusOf(ctx, stored, yards, unread...)
	if err != nil {
		refusals = append(refusals, fmt.Errorf("yard network policy could not be read: %w", err))
		return refusalMessages(refusals), warnings
	}
	notChecked = yardnetwork.UnreadRefusals(status.Unread, yardnetwork.NotChecked)
	// A disable that has not applied yet still isolates: not converged, and
	// its service exceptions still apply.
	active := status.Isolation || status.AppliedIsolation
	if !active {
		warnings = append(warnings, "yard network isolation is off: Subyard does not restrict this yard's access to the host, the LAN, the tailnet and other yards")
	}
	if !status.Converged && (len(notChecked) == 0 || status.Drifted) {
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

// EgressDrift compares this host's egress rules with its saved network
// policy: a foreign port on the yard's bridge, and rules that differ, such as
// a removed service still applied after an interrupted command. It reads only;
// audited, when given, may hold the check of an earlier security audit.
func (audit NetworkAudit) EgressDrift(ctx context.Context, audited *Egress) (foreign *yardnetwork.BridgePortError, drift error) {
	var err error
	if audited != nil && audited.Checked {
		err = audited.Err
	} else {
		service := audit.Policy([]domain.Context{audit.Yard})
		if service == nil || service.Egress == nil {
			return nil, nil
		}
		err = service.CheckEgress(ctx, audit.Yard.IncusBridge)
	}
	errors.As(err, &foreign)
	if errors.Is(err, yardnetwork.ErrEgressNotConverged) || errors.Is(err, yardnetwork.ErrEgressHostNetworksChanged) {
		drift = err
	}
	return foreign, drift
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
