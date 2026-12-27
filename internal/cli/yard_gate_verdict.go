package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasegate"
)

// The yard-scoped release gate decides on facts the command itself prepared.
// Each prepare attaches a releasegate.Subject from the request its handler already
// parsed and from its plan; one pure verdict decides it against a yard gate.
// The binding decision runs in preparedCommand.Execute after the owner barrier;
// an early verdict refuses before consent.

// Subject builders, each from a handler's own parsed request.

// initSubject: plain init repeats the yard's whole convergence and --reset
// rebuilds it; --configs, --profile and --adopt change what
// the yard is or do only part of the work.
func initSubject(request setup.Request) releasegate.Subject {
	partial := request.Adopt || request.Profile != "" || request.Mode != setup.Reconcile && request.Mode != setup.Reset
	return releasegate.InitSubject(request.Mode == setup.Reset, partial, request.Mode == setup.Reconcile)
}

// configAuthoringSubject: local authoring at any scope is a configuration
// repair; Git authoring is not. A host or shared setting, and any Git write,
// reaches every yard's desired configuration.
func configAuthoringSubject(yard string, requests []settings.Request) releasegate.Subject {
	subject := releasegate.SelectedSubject()
	subject.Member = releasegate.MemberConfig
	for _, request := range requests {
		if request.Git {
			subject.Unfit = fmt.Errorf("Git authoring is not a repair; correct the setting by editing its file, then yard -Y %s config validate", firstNonempty(yard, "default"))
		}
		if request.Git || request.Scope != "yard" {
			subject.Scope = releasegate.ScopeEvery
		}
	}
	return subject
}

// configSyncSubject writes the yards its plan changes; a change it cannot
// place in one yard reaches every yard. Its consumer refreshes are required
// actions on their yards.
func configSyncSubject(paths []string, consumers []string) releasegate.Subject {
	subject := releasegate.SelectedSubject()
	subject.Member = releasegate.MemberConfig
	subject.Scope = releasegate.ScopeNamed
	for _, path := range paths {
		yard, ok := settings.PathYard(path)
		if !ok {
			subject.Scope, subject.Named = releasegate.ScopeEvery, nil
			break
		}
		if !slices.Contains(subject.Named, yard) {
			subject.Named = append(subject.Named, yard)
		}
	}
	for _, consumer := range consumers {
		subject.Acts = append(subject.Acts, releasegate.YardAction{Yard: consumer, RefusePending: true, DriftOnly: true})
	}
	return subject
}

// Gate state of a prepared command. Only these methods read its admission.

// gateAdmission is the admission this command runs under, taken once from the
// invocation's pre-dispatch admission. Nil is a command no gate admitted, such
// as an internal one built by a test or a handler outside any invocation.
func (prepared *preparedCommand) gateAdmission() *gateAdmission {
	if prepared.gateRecord == nil && prepared.CLI != nil {
		prepared.gateRecord = prepared.CLI.gateAdmitted
	}
	return prepared.gateRecord
}

// setGateSubject records what this command writes and acts on.
func (prepared *preparedCommand) setGateSubject(subject releasegate.Subject) {
	prepared.gateDeclared = &subject
}

// gateSubject is the declared subject, by handler identity when its prepare
// set none, and undeclared otherwise.
func (prepared *preparedCommand) gateSubject() releasegate.Subject {
	if prepared.gateDeclared != nil {
		return *prepared.gateDeclared
	}
	if subject, ok := releasegate.FamilySubject(prepared.Definition.Family); ok && prepared.Definition.Family.Traits().Prepared() {
		return subject
	}
	return releasegate.Subject{}
}

// gateVerdictNow decides the subject on the admission's snapshot.
func (prepared *preparedCommand) gateVerdictNow() (releasegate.Verdict, bool) {
	admission := prepared.gateAdmission()
	if admission == nil || admission.gate == nil || admission.kind != admissionOpen && admission.kind != admissionRepair {
		return releasegate.Verdict{}, false
	}
	return admission.gate.Verdict(admission.request.yard, prepared.gateSubject()), true
}

// earlyGate refuses before consent what Execute would refuse, on the
// admission's snapshot, and records the optional actions it leaves out.
func (prepared *preparedCommand) earlyGate() error {
	verdict, decided := prepared.gateVerdictNow()
	if !decided {
		return nil
	}
	prepared.gateSkip = verdict.Skip
	return verdict.Err()
}

// gateSkipped leaves out, and reports once, the targets the admission's
// snapshot does not let this command act on.
func (prepared *preparedCommand) gateSkipped(targets []settings.Target, report bool) []settings.Target {
	verdict, decided := prepared.gateVerdictNow()
	if !decided || len(verdict.Skip) == 0 {
		return targets
	}
	admission := prepared.gateRecord
	return slices.DeleteFunc(slices.Clone(targets), func(target settings.Target) bool {
		if !slices.Contains(verdict.Skip, target.Name) {
			return false
		}
		if report {
			fmt.Fprintf(prepared.CLI.options.Stderr, "yard: skipped yard %s: it needs attention; next: %s\n", target.Name, admission.gate.Step(target.Name, domain.Action{}))
		}
		return true
	})
}

// bindingCurrent requires the release history and installed source a repair
// admission was made on; under the owner barrier no writer can change them.
func (admission *gateAdmission) bindingCurrent(ctx context.Context, cli *CLI) error {
	stale := fmt.Errorf("%w: the release changed after the plan; plan the command again", domain.ErrPlanStale)
	current, err := cli.readReleaseHistory()
	if err != nil || current == nil || *current != admission.history {
		return stale
	}
	if admission.sources != nil {
		sources, err := cli.repairSources(ctx)
		if err != nil || *sources != *admission.sources {
			return stale
		}
	}
	return nil
}

// gateBindObserver, set only by tests, sees every prepared command that
// reaches its binding gate decision.
var gateBindObserver func(*preparedCommand)

// bindGate is the binding gate decision, in Execute after the owner barrier.
// An open admission decides its subject on the snapshot it was admitted on,
// without a new inspection. A repair is rechecked against fresh release state
// and its subject decided on that state; a bounded stop admits only stop.
func (prepared *preparedCommand) bindGate(ctx context.Context) error {
	if gateBindObserver != nil {
		gateBindObserver(prepared)
	}
	if planned := prepared.gatePlanned; planned != nil {
		if err := planned.bindingCurrent(ctx, prepared.CLI); err != nil {
			return err
		}
	}
	admission := prepared.gateAdmission()
	if admission == nil {
		return errors.New("internal error: a prepared command reached execution without a release gate admission")
	}
	subject := prepared.gateSubject()
	switch admission.kind {
	case admissionOpen:
		verdict := admission.gate.Verdict(admission.request.yard, subject)
		if err := verdict.Err(); err != nil {
			return err
		}
		if verdict.Repair {
			return fmt.Errorf("%w: yard %s needs repair since its admission; rerun the command", domain.ErrPlanStale, admission.request.yard)
		}
	case admissionRepair:
		if err := admission.recheck(ctx, prepared.CLI); err != nil {
			return err
		}
		verdict := admission.gate.Verdict(admission.request.yard, subject)
		if err := verdict.Err(); err != nil {
			return err
		}
		if !slices.Equal(verdict.Skip, prepared.gateSkip) {
			return fmt.Errorf("%w: the yards this command acts on changed after confirmation; rerun the command", domain.ErrPlanStale)
		}
		prepared.repairing = verdict.Repair
	case admissionBounded:
		if subject.Member != releasegate.MemberStop {
			return errors.New("over an unfinished activation only yard stop runs")
		}
		if err := admission.recheck(ctx, prepared.CLI); err != nil {
			return err
		}
	}
	return nil
}
