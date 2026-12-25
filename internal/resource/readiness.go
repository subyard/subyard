package resource

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// ReadinessV1 is the only READINESS descriptor value and response format.
const ReadinessV1 = "v1"

// ReadinessOutputLimit bounds one readiness response.
const ReadinessOutputLimit = 4096

const readinessFindingLimit = 16

// ReadinessFinding is one validated condition an operator can repair. Repair is
// init, migrate, or "<command> <verb>" of the same resource, without a program.
type ReadinessFinding struct{ ID, Reason, Repair string }

func (finding ReadinessFinding) Error() string {
	return finding.ID + ": " + finding.Reason + "; repair: " + finding.Repair
}

// Readiness is a resource's own repair state. Findings collects every
// ReadinessFinding through domain.CollectRefusals and is nil without drift.
// State absent means that the resource is not installed in the yard.
type Readiness struct {
	State    string
	Findings error
}

// List returns the findings in their stable collected order.
func (readiness Readiness) List() []ReadinessFinding {
	var result []ReadinessFinding
	var visit func(error)
	visit = func(err error) {
		var finding ReadinessFinding
		if multiple, ok := err.(interface{ Unwrap() []error }); ok {
			for _, cause := range multiple.Unwrap() {
				visit(cause)
			}
		} else if errors.As(err, &finding) {
			result = append(result, finding)
		}
	}
	if readiness.Findings != nil {
		visit(readiness.Findings)
	}
	return result
}

type readinessWire struct {
	State    string                 `json:"state"`
	Findings []readinessFindingWire `json:"findings"`
}

type readinessFindingWire struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	Repair string `json:"repair"`
}

// DecodeReadiness validates one readiness response of this resource. Any
// invalid part refuses the whole response; it returns state and diagnostics
// and renders nothing.
func (definition Definition) DecodeReadiness(output []byte) (Readiness, error) {
	invalid := func(reason string) (Readiness, error) {
		return Readiness{}, fmt.Errorf("invalid readiness response of resource %s/%s: %s", definition.Profile, definition.Name, reason)
	}
	if definition.Readiness != ReadinessV1 {
		return invalid("the resource declares no readiness contract")
	}
	if len(output) > ReadinessOutputLimit {
		return invalid("response exceeds its size limit")
	}
	var wire readinessWire
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return invalid("malformed JSON")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return invalid("trailing data")
	}
	// Field names match case-insensitively when decoding; the wire format is exact.
	if !exactReadinessKeys(output) {
		return invalid("unknown or null field")
	}
	switch wire.State {
	case "ready", "absent":
		if wire.Findings != nil {
			return invalid("a " + wire.State + " state carries findings")
		}
		return Readiness{State: wire.State}, nil
	case "drift":
		if len(wire.Findings) == 0 || len(wire.Findings) > readinessFindingLimit {
			return invalid("drift needs 1 to 16 findings")
		}
	default:
		return invalid("unknown state")
	}
	findings := make([]error, 0, len(wire.Findings))
	seen := make(map[string]ReadinessFinding, len(wire.Findings))
	for _, item := range wire.Findings {
		finding := ReadinessFinding(item)
		if len(finding.ID) > 63 || !domain.SafeName(finding.ID) {
			return invalid("invalid finding id")
		}
		if !profile.ValidDiagnostic(finding.Reason) {
			return invalid("invalid reason of finding " + finding.ID)
		}
		if !definition.validRepair(finding.Repair) {
			return invalid("undeclared repair of finding " + finding.ID)
		}
		if previous, duplicate := seen[finding.ID]; duplicate && previous != finding {
			return invalid("conflicting findings " + finding.ID)
		}
		seen[finding.ID] = finding
		findings = append(findings, finding)
	}
	return Readiness{State: "drift", Findings: domain.CollectRefusals(findings...)}, nil
}

func (definition Definition) validRepair(repair string) bool {
	if repair == "init" || repair == "migrate" {
		return true
	}
	command, verb, ok := strings.Cut(repair, " ")
	return ok && command == definition.Command && slices.Contains(definition.Verbs, verb)
}

// exactReadinessKeys reports whether the response and each finding use only
// the exact field names, with findings absent or an array.
func exactReadinessKeys(output []byte) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(output, &top) != nil {
		return false
	}
	for key := range top {
		if key != "state" && key != "findings" {
			return false
		}
	}
	raw, present := top["findings"]
	if !present {
		return true
	}
	var items []map[string]json.RawMessage
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &items) != nil {
		return false
	}
	for _, item := range items {
		if len(item) != 3 || item["id"] == nil || item["reason"] == nil || item["repair"] == nil {
			return false
		}
	}
	return true
}
