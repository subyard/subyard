package cli

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// yardReadiness is the recorded readiness of the session's yard. The store
// refuses a snapshot whose texts are not bounded printable ASCII, so handler
// and guest output reaches a client only in that form.
type yardReadiness struct {
	SchemaVersion int                    `json:"schemaVersion"`
	Running       bool                   `json:"running"`
	Freshness     string                 `json:"freshness"`
	ObservedAt    *time.Time             `json:"observedAt,omitempty"`
	Records       []readinessRecord      `json:"records"`
	SSHAgent      *domain.SSHAgentStatus `json:"sshAgent,omitempty"`
}

type readinessRecord struct {
	Kind       string               `json:"kind"`
	Profile    string               `json:"profile,omitempty"`
	Name       string               `json:"name,omitempty"`
	State      string               `json:"state"`
	Findings   []readinessFinding   `json:"findings"`
	Diagnostic *readinessDiagnostic `json:"diagnostic,omitempty"`
}

type readinessFinding struct {
	ID     string      `json:"id"`
	Reason string      `json:"reason"`
	Repair *rpc.Repair `json:"repair,omitempty"`
}

type readinessDiagnostic struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

var diagnosticReason = regexp.MustCompile(`\breason=([a-z-]{1,64})`)

// securityReason stands for the message of a security check, which can name
// owner paths and accounts. The terminal's security command shows it.
const securityReason = "A security check fails"

func (handler *rpcHandler) yardReadiness(ctx context.Context) (yardReadiness, error) {
	yard := handler.loaded.Context
	incus, _ := handler.cli.statusPorts()
	instance, err := incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil && !errors.Is(err, ports.ErrInstanceNotFound) {
		return yardReadiness{}, &rpc.Error{Code: rpc.CodeIncusDisconnected, Message: "the yard instance could not be read"}
	}
	result := yardReadiness{SchemaVersion: 1, Running: strings.EqualFold(instance.Status, "running"),
		Freshness: domain.ReadinessAbsent, Records: []readinessRecord{}, SSHAgent: handler.cli.sshAgentStatus(ctx, yard)}
	if err != nil {
		return result, nil // Not initialized: there is nothing to observe.
	}
	snapshot, freshness, _ := handler.cli.readiness().Recorded(yard, instance)
	result.Freshness = freshness.String()
	if snapshot == nil {
		return result, nil
	}
	result.ObservedAt = &snapshot.ObservedAt
	for _, recorded := range snapshot.Records {
		record := readinessRecord{Kind: "security", State: recorded.State, Findings: []readinessFinding{}}
		if source, resource := strings.CutPrefix(recorded.Source, yardstate.ResourcePrefix); resource {
			record.Kind = "resource"
			record.Profile, record.Name, _ = strings.Cut(source, ".")
		}
		for _, finding := range recorded.Findings {
			reported := readinessFinding{ID: finding.ID, Reason: securityReason}
			if record.Kind == "resource" {
				reported.Reason, reported.Repair = finding.Reason, handler.readinessRepair(record, finding.Repair)
			}
			record.Findings = append(record.Findings, reported)
		}
		if recorded.Diagnostic != "" {
			record.Diagnostic = &readinessDiagnostic{Code: "unavailable", Text: recorded.Diagnostic}
			if reason := diagnosticReason.FindStringSubmatch(recorded.Diagnostic); reason != nil {
				record.Diagnostic.Code = reason[1]
			}
		}
		result.Records = append(result.Records, record)
	}
	return result, nil
}

// readinessRepair is the recorded repair of a resource finding: init, migrate
// or a verb of that same resource, as its readiness contract allows.
func (handler *rpcHandler) readinessRepair(record readinessRecord, repair string) *rpc.Repair {
	words := strings.Fields(repair)
	if repair != "init" && repair != "migrate" {
		if len(words) != 2 {
			return nil
		}
		resource, found := handler.cli.resources.Lookup(words[0])
		if !found || resource.Command != words[0] || resource.Profile != record.Profile || resource.Name != record.Name {
			return nil
		}
	}
	return handler.repair(handler.loaded.Context.YardName, words)
}
