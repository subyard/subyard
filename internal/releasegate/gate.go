// Package releasegate is the yard-scoped release gate verdict. A prepared
// command declares a Subject from the request its handler already parsed and
// from its plan; one pure verdict decides it against the Gate observed for the
// completed release, and recovery advice selects the next step it admits.
package releasegate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// YardState is what the gate knows about one implicated yard.
type YardState struct {
	Failed, Drift, Pending, Config, Unreachable bool
	// Messages are the yard's distinct causes in report order.
	Messages []string
	Retry    string
}

// RepairOnly reports a yard that admits only its repair commands.
func (state YardState) RepairOnly() bool {
	return state.Failed || state.Drift || state.Config || state.Unreachable
}

// Gate is the observed state of the yards a completed release implicates.
type Gate struct {
	Yards map[string]*YardState
	Order []string
	// EveryYard is set when the default yard's own configuration is invalid:
	// it underlies every yard, so each yard admits only its repair commands.
	EveryYard bool
	// Source is the refused installed-source prerequisite of a repair, when
	// the caller observed it.
	Source *SourceRefusal
}

// State is what the gate knows about yard; an implicated default
// configuration makes every yard a configuration repair.
func (gate Gate) State(yard string) YardState {
	state := YardState{}
	if found := gate.Yards[yard]; found != nil {
		state = *found
	}
	if gate.EveryYard {
		state.Config = true
	}
	return state
}

// Member is one member of the closed repair set of a yard that needs
// repair. The member is set from the handler's own parsed request.
type Member int

const (
	MemberNone Member = iota
	MemberInit
	MemberInitReset
	MemberTeardown
	MemberStart
	MemberStop
	MemberShell
	MemberConfig
	MemberProfileDisable
	MemberIntegrationDisable
	MemberResourceShutdown
)

// Members is the repair set in the order the refusal names it.
var Members = []Member{MemberInit, MemberInitReset, MemberTeardown, MemberStart, MemberStop, MemberShell,
	MemberConfig, MemberProfileDisable, MemberIntegrationDisable, MemberResourceShutdown}

func (member Member) String() string {
	switch member {
	case MemberInit:
		return "init"
	case MemberInitReset:
		return "init --reset"
	case MemberTeardown:
		return "teardown"
	case MemberStart:
		return "start"
	case MemberStop:
		return "stop"
	case MemberShell:
		return "shell"
	case MemberConfig:
		return "config (local authoring, apply, sync)"
	case MemberProfileDisable:
		return "profile disable"
	case MemberIntegrationDisable:
		return "integration disable"
	case MemberResourceShutdown:
		return "resource shutdown"
	}
	return "none"
}

// Scope is the set of yards whose desired configuration a command writes.
type Scope int

const (
	ScopeSelected Scope = iota
	ScopeNamed
	ScopeEvery
)

// YardAction is another yard a command acts on. An optional action skips and
// reports a yard that cannot take it; a required one refuses the command.
type YardAction struct {
	Yard     string
	Optional bool
	// refusePending also refuses a required action on a yard with pending
	// findings: one that stops, restarts or reconfigures that yard.
	RefusePending bool
	// driftOnly refuses a yard with any finding but drift: a configuration
	// refresh repairs drift only.
	DriftOnly bool
}

// Subject is what the release gate knows about one prepared invocation.
// The zero value is undeclared: it writes every yard and is never a repair.
type Subject struct {
	Declared bool
	// host commands act on the host; the selected yard does not gate them.
	Host bool
	// member is the repair set member; unfit says why the invocation cannot be
	// that repair. Both are always computed, whatever the admission.
	Member Member
	Unfit  error
	// pending admits the invocation on a selected yard with only pending
	// findings: unrelated commands, plain init and profile resource verbs.
	Pending bool
	// scope and named are the yards whose desired configuration it writes.
	Scope Scope
	Named []string
	Acts  []YardAction
}

// yardRefusal is one yard's refusal finding. Its text, with the yard's next
// Step, renders only when it is printed, so admission checks of proposed
// steps never recurse into rendering.
type yardRefusal struct {
	yard string
	text func() string
}

func (refusal yardRefusal) Error() string { return refusal.text() }

// Verdict is the decision for one subject: every refusal in a stable
// order, the optional actions left out, and whether it repairs the selected
// yard.
type Verdict struct {
	Refusals []error
	Skip     []string
	Repair   bool
}

func (verdict Verdict) Err() error {
	if len(verdict.Refusals) == 0 {
		return nil
	}
	return Refusals(verdict.Refusals)
}

// Refusals joins refusals into one text error, one per line.
type Refusals []error

func (refusals Refusals) Error() string {
	lines := make([]string, 0, len(refusals))
	for _, refusal := range refusals {
		lines = append(lines, refusal.Error())
	}
	return strings.Join(lines, "\n")
}

func (refusals Refusals) Unwrap() []error { return refusals }

// Verdict decides one subject on the selected yard. It reads only the gate
// and the subject. Yards gate in a stable order: the selected yard, the other
// yards whose desired configuration it writes, then the yards it acts on;
// each yard refuses at most once.
func (gate Gate) Verdict(selected string, subject Subject) Verdict {
	var result Verdict
	if !subject.Declared {
		subject = Subject{Scope: ScopeEvery}
	}
	refused := map[string]bool{}
	refuse := func(yard string, text func() string) {
		if !refused[yard] {
			refused[yard] = true
			result.Refusals = append(result.Refusals, yardRefusal{yard, text})
		}
	}
	next := func(yard string) string { return gate.Step(yard, domain.Action{}) }
	if !subject.Host {
		state := gate.State(selected)
		switch {
		case state.RepairOnly() && subject.Member == MemberNone:
			refuse(selected, func() string { return RepairRefusal(selected, gate) })
		case state.RepairOnly() && subject.Unfit != nil:
			refuse(selected, func() string {
				return fmt.Sprintf("%s\nthis invocation is not that repair: %v", RepairRefusal(selected, gate), subject.Unfit)
			})
		case state.RepairOnly():
			result.Repair = true
		case state.Pending && !subject.Pending:
			refuse(selected, func() string { return RepairRefusal(selected, gate) })
		}
	}
	var desired []string
	switch subject.Scope {
	case ScopeNamed:
		desired = slices.Clone(subject.Named)
		slices.Sort(desired)
	case ScopeEvery:
		desired = slices.Clone(gate.Order)
	}
	configRepair := subject.Member == MemberConfig && subject.Unfit == nil
	for _, yard := range desired {
		if yard == selected {
			continue
		}
		state := gate.State(yard)
		switch {
		case state.RepairOnly() && !configRepair:
			refuse(yard, func() string {
				return fmt.Sprintf("release gate: this command writes the desired configuration of yard %s, which needs repair\nnext: %s", yard, next(yard))
			})
		case state.Pending:
			refuse(yard, func() string {
				return fmt.Sprintf("release gate: this command writes the desired configuration of yard %s, whose pending configuration refuses it\nnext: %s, then repeat this command", yard, next(yard))
			})
		}
	}
	// A host command skipped the selected yard's check: each yard it acts on is
	// checked here, the selected one included.
	for _, action := range subject.Acts {
		if action.Yard == selected && !subject.Host || refused[action.Yard] || slices.Contains(result.Skip, action.Yard) {
			continue
		}
		state := gate.State(action.Yard)
		switch {
		case action.Optional && (state.RepairOnly() || state.Pending):
			result.Skip = append(result.Skip, action.Yard)
		case action.Optional:
		case action.DriftOnly && (state.Failed || state.Config || state.Unreachable):
			refuse(action.Yard, func() string {
				return fmt.Sprintf("yard %s needs %s before its configuration is refreshed", action.Yard, next(action.Yard))
			})
		case state.RepairOnly() && !configRepair:
			refuse(action.Yard, func() string {
				return fmt.Sprintf("yard %s needs repair first; next: %s", action.Yard, next(action.Yard))
			})
		case state.Pending && action.RefusePending:
			refuse(action.Yard, func() string {
				return fmt.Sprintf("yard %s has pending configuration that this command would act on; next: %s", action.Yard, next(action.Yard))
			})
		}
	}
	return result
}

// RepairSetText names the repair set in its order.
func RepairSetText() string {
	names := make([]string, 0, len(Members))
	for _, member := range Members {
		names = append(names, member.String())
	}
	return strings.Join(names, ", ")
}

// SelectedSubject writes only the selected yard and repairs nothing.
func SelectedSubject() Subject { return Subject{Declared: true} }

// HostSubject acts on the host; the selected yard does not gate it.
func HostSubject() Subject { return Subject{Declared: true, Host: true, Pending: true} }

// InitSubject is the subject of an init: reset rebuilds the yard, a
// partial init is no repair, and only a plain reconcile admits pending
// findings.
func InitSubject(reset, partial, reconcile bool) Subject {
	subject := SelectedSubject()
	subject.Member = MemberInit
	if reset {
		subject.Member = MemberInitReset
	}
	switch {
	case partial:
		subject.Unfit = errors.New("only plain init and init --reset repair a yard; other init modes wait until it is converged")
	default:
		subject.Pending = reconcile
	}
	return subject
}

// LifecycleSubject is start or stop, the repairs of a yard's power state.
func LifecycleSubject(name string) Subject {
	subject := SelectedSubject()
	subject.Pending = true
	switch name {
	case "start":
		subject.Member = MemberStart
	case "stop":
		subject.Member = MemberStop
	}
	return subject
}

// VerbSubject is a verb of a repair member; only disable repairs.
func VerbSubject(verb string, member Member) Subject {
	subject := SelectedSubject()
	subject.Member = member
	if verb != "disable" {
		subject.Unfit = fmt.Errorf("%s is not a repair; only disable is", verb)
	}
	return subject
}

// FamilySubject is the subject a family declares by identity: a prepared
// family whose prepare set none, or a mutator without a prepared command, which
// identity decides before dispatch as its only gate check. A variant family is
// decided by its invocation; an elsewhere family by the owner its Traits name.
func FamilySubject(family command.Family) (Subject, bool) {
	switch family.Traits().Subject {
	case command.SubjectHost:
		return HostSubject(), true
	case command.SubjectDeclared:
		return Subject{Declared: true}, true
	case command.SubjectPending:
		return Subject{Declared: true, Pending: true}, true
	case command.SubjectShell:
		return Subject{Declared: true, Member: MemberShell, Pending: true}, true
	}
	return Subject{}, false
}

// PlanHasEffect reports a plan that may change state: a step it applies, a
// changed assessment with any effect but read, or a mutating plan that asks
// for consent with neither an assessment nor steps to show otherwise.
func PlanHasEffect(plan domain.OperationPlan) bool {
	for _, step := range plan.Steps {
		if step.Decision == domain.StepApply || step.Decision == domain.StepConditional {
			return true
		}
	}
	if plan.Assessment == nil {
		// Without an assessment or steps, a mutating plan that asks for
		// consent cannot show it is a reader.
		return len(plan.Steps) == 0 && plan.Effect != domain.CommandRead && plan.Confirmation != domain.ConfirmationNever
	}
	return plan.Assessment.Changed && plan.Assessment.Effect != domain.ActionRead
}

// RepairRefusal is the one text refusal of a yard that admits only repair.
func RepairRefusal(yard string, gate Gate) string {
	state := gate.State(yard)
	if !state.RepairOnly() && !state.Pending {
		// Only a host or shared setting is refused for another yard's sake.
		for _, name := range gate.Order {
			if other := gate.State(name); other.Pending {
				return fmt.Sprintf("release gate: a host or shared setting reaches yard %s, whose pending configuration refuses it\nnext: %s, then repeat this setting",
					name, gate.Step(name, domain.Action{}))
			}
		}
	}
	cause := "the release is active and complete, but this yard needs attention"
	if len(state.Messages) != 0 {
		cause = state.Messages[0]
		if extra := len(state.Messages) - 1; extra > 0 {
			cause += fmt.Sprintf(" (and %d more; yard migrate --check)", extra)
		}
	} else if state.Drift && !gate.EveryYard {
		cause = "its release runtime is not repaired yet, for example after it was started past an update"
	} else if gate.EveryYard && yard != "default" {
		cause = "the default yard's configuration is invalid; every yard admits only its repair commands"
		yard = "default"
	}
	return fmt.Sprintf("release gate: yard %s needs repair: %s\nnext: %s\nuntil then only its repair commands run: %s",
		yard, cause, gate.Step(yard, domain.Action{}), RepairSetText())
}

// SourceRefusal names the one admission predicate a repair's installed
// source failed. It stays a stale plan for callers that classify staleness.
type SourceRefusal struct{ Predicate, Detail string }

// sourceRefusalCauses is what each failed predicate means to the operator;
// the finding's remedy is the command that makes it hold.
var sourceRefusalCauses = map[string]string{
	"release-options":      "no installed release can authorize a repair",
	"store":                "the protected release store cannot be read",
	"journal-absent":       "the installed release has no release journal",
	"journal-not-complete": "the release transition is unfinished",
	"tooling-dir":          "a repair behind the release gate runs only with the installed release's own tooling; run it with the installed yard command",
	"pending-publication":  "finish the pending protected publication with its sealed owner before source repair",
	"pending-archive":      "finish the pending protected archive publication with its sealed owner before source repair",
	"recovery-history":     "the installed release history cannot authorize source repair",
	"source-proof":         "the installed release source cannot be verified",
	"proof-transaction":    "the installed release source belongs to another transaction",
	"proof-artifact":       "the installed release source belongs to another artifact",
}

// Public is the refusal's cause and its failed predicate, without a step.
func (refusal SourceRefusal) Public() string {
	text := sourceRefusalCauses[refusal.Predicate] + "; failed: " + refusal.Predicate
	if refusal.Detail != "" {
		text += " (" + refusal.Detail + ")"
	}
	return text
}

func (refusal SourceRefusal) Error() string {
	finding := refusal.Finding()
	text := domain.ErrPlanStale.Error() + ": " + refusal.Public()
	if action, _ := domain.NextStep([]domain.Finding{finding}, domain.Action{}, nil); action.Verb != domain.VerbNone {
		text += "; next: " + domain.RenderAction(action)
	}
	return text
}

func (SourceRefusal) Unwrap() error { return domain.ErrPlanStale }

func (refusal SourceRefusal) Finding() domain.Finding {
	return domain.Finding{Kind: domain.FindingSource, Predicate: refusal.Predicate, Public: refusal.Public()}
}

// SourceProofRefusal names the typed predicate of a refused source proof.
func SourceProofRefusal(err error) SourceRefusal {
	switch {
	case errors.Is(err, releasetransition.ErrSourcePendingPublication):
		return SourceRefusal{Predicate: "pending-publication", Detail: err.Error()}
	case errors.Is(err, releasetransition.ErrSourcePendingArchive):
		return SourceRefusal{Predicate: "pending-archive", Detail: err.Error()}
	case errors.Is(err, releasetransition.ErrSourceRecoveryHistory):
		return SourceRefusal{Predicate: "recovery-history", Detail: releasetransition.ErrSourceRecoveryHistory.Error()}
	}
	var diagnostic interface{ ActivationDiagnostic() (string, string) }
	if errors.As(err, &diagnostic) {
		if message, _ := diagnostic.ActivationDiagnostic(); message != "" {
			return SourceRefusal{Predicate: "source-proof", Detail: message}
		}
	}
	return SourceRefusal{Predicate: "source-proof", Detail: "installed release source proof failed verification"}
}

// OtherYardFindings reports each other implicated yard once, with its step.
func (gate Gate) OtherYardFindings(yard string) []releasetransition.Blocker {
	var findings []releasetransition.Blocker
	for _, name := range gate.Order {
		if name == yard {
			continue
		}
		state := gate.State(name)
		message := "yard " + name + " needs attention"
		if len(state.Messages) != 0 {
			message = state.Messages[0]
		}
		findings = append(findings, releasetransition.Blocker{Code: releasetransition.CodeDependencyUnavailable, Message: message, Retry: gate.Step(name, domain.Action{})})
	}
	return findings
}

// ReleaseLine states the release once; the protocol word ready is never used
// for a non-ready status.
func (gate Gate) ReleaseLine() string {
	names := gate.Order
	if gate.EveryYard {
		names = []string{"default"}
	}
	subject := "yard " + strings.Join(names, ", ")
	if len(names) > 1 {
		subject = "yards " + strings.Join(names, ", ")
	}
	return "release  active and complete; " + subject + " needs attention"
}

// YardFindings are one yard's findings in stable order. For a yard that only
// a repair can fix, a refused installed source comes first: no repair runs
// until it is right.
func (gate Gate) YardFindings(yard string) []domain.Finding {
	var findings []domain.Finding
	state := gate.State(yard)
	if gate.Source != nil && state.RepairOnly() {
		findings = append(findings, gate.Source.Finding())
	}
	add := func(on bool, kind domain.FindingKind, target string) {
		if on {
			findings = append(findings, domain.Finding{Kind: kind, Yard: target})
		}
	}
	configYard := yard
	if own := gate.Yards[yard]; gate.EveryYard && (own == nil || !own.Config) {
		configYard = "default"
	}
	add(state.Config, domain.FindingConfigInvalid, configYard)
	add(state.Unreachable, domain.FindingUnreachable, yard)
	add(state.Failed, domain.FindingFailed, yard)
	add(state.Drift, domain.FindingDrift, yard)
	if state.Pending {
		findings = append(findings, domain.Finding{Kind: domain.FindingPending, Yard: yard, Retry: state.Retry})
	}
	if len(findings) == 0 {
		add(true, domain.FindingDrift, yard)
	}
	return findings
}

// ActionSubject is the gate subject of a proposed yard action; host and read
// verbs are not gated by a yard.
func ActionSubject(action domain.Action) (Subject, bool) {
	switch action.Verb {
	case domain.VerbInit:
		return InitSubject(false, false, true), true
	case domain.VerbConfigApply:
		// A refresh repairs file drift only: like a sync consumer refresh, it
		// is refused for a yard with any other finding.
		return Subject{Declared: true, Host: true, Member: MemberConfig, Acts: []YardAction{{Yard: cmp.Or(action.Yard, "default"), DriftOnly: true, RefusePending: true}}}, true
	case domain.VerbStart:
		return LifecycleSubject("start"), true
	case domain.VerbStopForce:
		return LifecycleSubject("stop"), true
	}
	return Subject{}, false
}

// Admits is the gate's admission predicate for a proposed action.
func (gate Gate) Admits(action domain.Action) bool {
	subject, gated := ActionSubject(action)
	if !gated {
		return true
	}
	yard := cmp.Or(action.Yard, "default")
	verdict := gate.Verdict(yard, subject)
	return len(verdict.Refusals) == 0 && (gate.Source == nil || !gate.State(yard).RepairOnly())
}

// Step is the one next step of a yard behind this gate after attempted.
func (gate Gate) Step(yard string, attempted domain.Action) string {
	action, chosen := domain.NextStep(gate.YardFindings(yard), attempted, gate.Admits)
	return domain.RenderNext(action, chosen, attempted)
}
