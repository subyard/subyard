package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/resource"
)

// The release gate is host-wide only for host causes. A completed release whose
// remaining causes are all attributed to yards, through the engine's closed
// yard-attribution grammar, gates by the selected yard alone: an implicated yard
// that is not converged admits only its repair commands, a yard with only typed
// pending findings keeps the pending-configuration contract, and every other
// yard and host command is open. Anything outside the grammar, an unfinished or
// unmatched journal, pending migrations, host-owner drift or failure, target
// collisions and ambiguous topology keep every mutation gated.

// yardScopedOwners are the activation owners whose state is per yard.
func (cli *CLI) yardScopedOwners() []string {
	return cli.yardScopedOwnersFor(cli.profileRuntimeIDs())
}

func (*CLI) yardScopedOwnersFor(profileRuntimes []string) []string {
	return append(slices.Clone(profileRuntimes), "core-guest-runtime", "materialized-config")
}

// yardScopedGate classifies a refused gate. It succeeds only when every cause
// is attributed to yards and the completed history is clean.
func (cli *CLI) yardScopedGate(outcome *releasetransition.Outcome, inspection *releasetransition.Inspection) (releasegate.Gate, bool) {
	gate := releasegate.Gate{Yards: map[string]*releasegate.YardState{}}
	if outcome == nil || inspection == nil || inspection.Outcome != outcome || inspection.Resume != nil ||
		outcome.ReachedGoal || outcome.Active == "" || outcome.Active != outcome.Target {
		return gate, false
	}
	migrationRequired := outcome.Status == releasetransition.StatusMigrationRequired &&
		outcome.Code == releasetransition.CodeTransitionRequired && outcome.Transaction == nil
	operatorAction := outcome.Status == releasetransition.StatusOperatorActionRequired &&
		outcome.Code == releasetransition.CodeDependencyUnavailable
	if !migrationRequired && !operatorAction {
		return gate, false
	}
	type attributed struct{ kind, yard string }
	attribution := map[string][]attributed{}
	drift := map[string]bool{}
	for _, decision := range inspection.Decisions {
		switch {
		case decision.Scope == releasetransition.YardAttributionScope:
			owner, ok := activationOwner(decision.Resource)
			kind, yard, found := strings.Cut(decision.Result, " ")
			if !ok || !found || decision.Decision != releasetransition.DecisionPreserve || !domain.SafeName(yard) ||
				!slices.Contains([]string{releasetransition.YardFindingDrift, releasetransition.YardFindingFailed,
					releasetransition.YardFindingPending, releasetransition.YardFindingConfig, releasetransition.YardFindingUnreachable}, kind) {
				return gate, false
			}
			attribution[owner] = append(attribution[owner], attributed{kind, yard})
		case decision.Decision == releasetransition.DecisionPreserve:
		case decision.Decision == releasetransition.DecisionCanonicalize && decision.Scope == "activation":
			owner, ok := activationOwner(decision.Resource)
			if !ok {
				return gate, false
			}
			drift[owner] = true
		default:
			return gate, false
		}
	}
	if migrationRequired && len(drift) == 0 || operatorAction && len(inspection.Blockers) == 0 {
		return gate, false
	}
	yardScoped := cli.yardScopedOwners()
	owned := func(owner string, kinds ...string) bool {
		matched := false
		for _, item := range attribution[owner] {
			if !slices.Contains(yardScoped, owner) && item.kind != releasetransition.YardFindingConfig {
				return false // host owners are never one yard's, except a yard's invalid config
			}
			matched = matched || slices.Contains(kinds, item.kind)
		}
		return matched
	}
	for owner := range drift {
		if !owned(owner, releasetransition.YardFindingDrift) {
			return gate, false
		}
	}
	for _, blocker := range inspection.Blockers {
		if blocker.Code != releasetransition.CodeDependencyUnavailable {
			return gate, false
		}
		if owner, ok := activationOwner(strings.TrimSuffix(blocker.Resource, ".pending-configuration")); ok && strings.HasSuffix(blocker.Resource, ".pending-configuration") {
			if !owned(owner, releasetransition.YardFindingPending) {
				return gate, false
			}
			continue
		}
		owner, ok := activationOwner(blocker.Resource)
		if !ok || !owned(owner, releasetransition.YardFindingFailed, releasetransition.YardFindingConfig, releasetransition.YardFindingUnreachable) {
			return gate, false
		}
	}
	if !cli.completedHistoryClean(*outcome) {
		return gate, false
	}
	for _, items := range attribution {
		for _, item := range items {
			state := gate.Yards[item.yard]
			if state == nil {
				state = &releasegate.YardState{}
				gate.Yards[item.yard] = state
				gate.Order = append(gate.Order, item.yard)
			}
			switch item.kind {
			case releasetransition.YardFindingDrift:
				state.Drift = true
			case releasetransition.YardFindingFailed:
				state.Failed = true
			case releasetransition.YardFindingUnreachable:
				state.Unreachable = true
			case releasetransition.YardFindingPending:
				state.Pending = true
			case releasetransition.YardFindingConfig:
				state.Config = true
				gate.EveryYard = gate.EveryYard || item.yard == "default"
			}
		}
	}
	slices.Sort(gate.Order)
	if index := slices.Index(gate.Order, "default"); index > 0 {
		gate.Order = append([]string{"default"}, slices.Delete(gate.Order, index, index+1)...)
	}
	// An aggregate blocker joins its yards' findings; each yard shows its own
	// part. The text only groups messages for display, never for admission.
	for _, blocker := range inspection.Blockers {
		parts := strings.Split(blocker.Message, "; yard ")
		for index := 1; index < len(parts); index++ {
			parts[index] = "yard " + parts[index]
		}
		for _, part := range parts {
			for _, yard := range gate.Order {
				if strings.HasPrefix(part, "yard "+yard+":") || strings.HasPrefix(part, "yard "+yard+",") ||
					strings.HasPrefix(part, "yard "+yard+" ") {
					state := gate.Yards[yard]
					if !slices.Contains(state.Messages, part) {
						state.Messages = append(state.Messages, part)
					}
					if state.Retry == "" && strings.HasSuffix(blocker.Resource, ".pending-configuration") {
						state.Retry = blocker.Retry
					}
					break
				}
			}
		}
	}
	return gate, true
}

// activationOwner parses exactly activation.<owner> with a dotless safe owner.
func activationOwner(resource string) (string, bool) {
	owner, found := strings.CutPrefix(resource, "activation.")
	return owner, found && domain.SafeID(owner) && !strings.Contains(owner, ".")
}

// completedHistoryClean reads the protected journal and ledger itself: the
// completed journal of this exact release, and no pending migration.
func (cli *CLI) completedHistoryClean(outcome releasetransition.Outcome) bool {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return false
	}
	store, err := releasetransition.NewPOSIXV2Store(options.ConfigHome)
	if err != nil {
		return false
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil || !snapshot.Exists {
		return false
	}
	journal, err := releasetransition.ParseJournal(snapshot.Payload)
	if err != nil || journal.Checkpoint != releasetransition.JournalComplete ||
		journal.Goal.Target != outcome.Active || outcome.Transaction != nil && *outcome.Transaction != journal.Transaction {
		return false
	}
	registryPayload, err := readConfigApplyRegistry(cli.options.RepositoryRoot)
	if err != nil {
		return false
	}
	catalog := releasetransition.BuiltinCapabilityCatalog()
	registry, registryDigest, err := releasetransition.ParseRegistryV2(registryPayload, catalog)
	if err != nil || registryDigest != journal.RegistryDigest || catalog.Digest() != journal.CatalogDigest {
		return false
	}
	ledger, err := store.ReadMigrationLedger(registry, registryDigest)
	if err != nil || !ledger.AuthoritySnapshot.Exists {
		return false
	}
	pending, err := registry.PendingPath(ledger.Ledger)
	return err == nil && len(pending) == 0
}

// gateRequest is one invocation as the release gate decides it.
type gateRequest struct {
	yard, name      string
	family          command.Family
	arguments       []string
	definition      resource.Definition
	profileResource bool
}

// rpcGateRequest is the RPC form of an invocation, decided like the CLI's:
// profile resource verbs keep their definition.
func (cli *CLI) rpcGateRequest(yard string, definition command.Definition, arguments []string) gateRequest {
	request := gateRequest{yard: yard, family: definition.Family, name: definition.Name, arguments: arguments}
	if resourceDefinition, found := cli.resources.Lookup(definition.Name); found && definition.Family == command.FamilyResourceVerb {
		request.family, request.definition, request.profileResource = command.FamilyNone, resourceDefinition, true
	}
	return request
}

// admissionKind is how an invocation passed the release gate before
// dispatch. The kind travels with the prepared command; Execute decides
// on it under the owner barrier.
type admissionKind int

const (
	// admissionReady: the release is ready, or no gate applies.
	admissionReady admissionKind = iota
	// admissionRead: a reader that skipped the gate; it may run no effect.
	admissionRead
	// admissionExempt: the handler owns its own release admission.
	admissionExempt
	// admissionOpen: a non-ready yard-scoped gate admitted it as an ordinary
	// command; Execute decides its subject on the stored snapshot.
	admissionOpen
	// admissionRepair: a repair on a yard that needs repair; Execute rechecks
	// it against fresh release state.
	admissionRepair
	// admissionBounded: stop of one yard over an unfinished activation.
	admissionBounded
)

// gateAdmission is the admission of one invocation. A repair or bounded
// admission carries the release history it was decided on, and a repair the
// installed source binding; preparedCommand.Execute rechecks them once.
type gateAdmission struct {
	kind    admissionKind
	request gateRequest
	gate    *releasegate.Gate
	history releaseHistoryToken
	// sources binds the running tooling to the installed source of the
	// completed release, for every repair but the bounded stop.
	sources   *repairSourceBinding
	rechecked bool
}

func (admission *gateAdmission) repair() bool {
	return admission != nil && (admission.kind == admissionRepair || admission.kind == admissionBounded)
}

// decideGate is the one pre-dispatch admission decision of the direct CLI and
// RPC behind a non-ready gate. It decides by handler identity and the
// handler's own parser, on the selected yard only: what else a prepared
// command writes or acts on is its subject, decided before consent and again
// in Execute. refusal is a yard-scoped refusal; scoped is false for a
// host-wide one.
func (cli *CLI) decideGate(ctx context.Context, request gateRequest, outcome *releasetransition.Outcome, inspection *releasetransition.Inspection) (*gateAdmission, releasegate.Gate, error, bool) {
	if cli.boundedStopRequest(request) && cli.unfinishedActivationStop(ctx, request.yard, outcome, inspection) {
		return &gateAdmission{kind: admissionBounded, request: request}, releasegate.Gate{}, nil, false
	}
	gate, ok := cli.yardScopedGate(outcome, inspection)
	if !ok {
		return nil, gate, nil, false
	}
	gate = cli.withSource(ctx, gate)
	subject := cli.provisionalSubject(request)
	subject.Scope, subject.Named, subject.Acts = releasegate.ScopeSelected, nil, nil
	verdict := gate.Verdict(request.yard, subject)
	if err := verdict.Err(); err != nil {
		return nil, gate, err, true
	}
	kind := admissionOpen
	if verdict.Repair {
		kind = admissionRepair
	}
	return &gateAdmission{kind: kind, request: request, gate: &gate}, gate, nil, true
}

// provisionalSubject is the subject handler identity and the handler's real
// parser give before prepare. It is final for a non-prepared mutator; a
// prepared command replaces it with the subject its prepare attaches.
func (cli *CLI) provisionalSubject(request gateRequest) releasegate.Subject {
	if request.profileResource {
		subject := releasegate.Subject{Declared: true, Pending: true}
		if invocation, err := grammar.ParseResource(request.arguments); err == nil && request.definition.Shutdown != "" && invocation.Verb == request.definition.Shutdown {
			subject.Member = releasegate.MemberResourceShutdown
		}
		return subject
	}
	if subject, ok := releasegate.FamilySubject(request.family); ok {
		return subject
	}
	switch request.family {
	case command.FamilyInit:
		parsed, err := parseInitArguments(request.arguments)
		if err != nil {
			return releasegate.Subject{Declared: true, Member: releasegate.MemberInit, Unfit: err}
		}
		return initSubject(parsed)
	case command.FamilyTeardown:
		return releasegate.Subject{Declared: true, Member: releasegate.MemberTeardown, Pending: true}
	case command.FamilyLifecycle:
		return releasegate.LifecycleSubject(request.name)
	case command.FamilyConfig:
		// Authoring verbs read their requests with the handler's own parser.
		if verbs := grammar.ConfigVerbs(request.arguments); len(verbs) != 0 && slices.Contains([]string{"set", "unset", "import", "edit"}, verbs[0]) {
			if requests, err := parseConfigAuthoringRequests(verbs[0], verbs[1:], false); err == nil {
				return configAuthoringSubject(request.yard, requests)
			}
		}
		return releasegate.Subject{Declared: true, Member: releasegate.MemberConfig}
	case command.FamilyProfile:
		parsed, err := grammar.ParseProfile(request.arguments)
		if err != nil {
			return releasegate.Subject{Declared: true, Member: releasegate.MemberProfileDisable, Unfit: err}
		}
		return profileSubject(request.yard, parsed)
	case command.FamilyIntegration:
		parsed, err := grammar.ParseIntegration(request.arguments)
		if err != nil {
			return releasegate.Subject{Declared: true, Member: releasegate.MemberIntegrationDisable, Unfit: err}
		}
		return releasegate.VerbSubject(parsed.Verb, releasegate.MemberIntegrationDisable)
	}
	return releasegate.Subject{}
}

// admitGate is the one constructor of a gate admission. It reads the release
// history before and after the inspection; a repair admission requires both
// to agree, so its decision and token describe the same history. An outcome
// of nil is a ready release.
func (cli *CLI) admitGate(
	ctx context.Context, request gateRequest,
	inspect func() (*releasetransition.Outcome, *releasetransition.Inspection, error),
) (admitted *gateAdmission, outcome *releasetransition.Outcome, inspection *releasetransition.Inspection, refusal error, scoped bool, err error) {
	before, beforeErr := cli.readReleaseHistory()
	outcome, inspection, err = inspect()
	if err != nil {
		return nil, outcome, inspection, nil, false, err
	}
	if outcome == nil {
		return &gateAdmission{kind: admissionReady, request: request}, nil, inspection, nil, false, nil
	}
	admitted, _, refusal, scoped = cli.decideGate(ctx, request, outcome, inspection)
	if admitted == nil || !admitted.repair() {
		return admitted, outcome, inspection, refusal, scoped, nil
	}
	after, afterErr := cli.readReleaseHistory()
	if err = errors.Join(beforeErr, afterErr); err != nil {
		return nil, outcome, inspection, nil, scoped, err
	}
	if before == nil || after == nil || *before != *after {
		return nil, outcome, inspection, nil, scoped, fmt.Errorf("%w: the release changed during admission; rerun the command", domain.ErrPlanStale)
	}
	admitted.history = *after
	// A shell into a yard that needs repair diagnoses it with any tooling; its
	// history was still recorded above.
	if admitted.kind == admissionRepair && request.family != command.FamilyShell {
		if admitted.sources, err = cli.repairSources(ctx); err != nil {
			return nil, outcome, inspection, nil, scoped, err
		}
		// A yard that failed for a missing jq runs only init, which installs it,
		// and stop. Teardown names the package command itself.
		if admitted.gate.State(request.yard).Failed && !slices.Contains([]releasegate.Member{releasegate.MemberInit, releasegate.MemberInitReset, releasegate.MemberStop, releasegate.MemberTeardown}, cli.provisionalSubject(request).Member) {
			if refusal = cli.missingJQBeforeInit(request.yard); refusal != nil {
				return nil, outcome, inspection, refusal, true, nil
			}
		}
	}
	return admitted, outcome, inspection, nil, scoped, nil
}

// boundedStopRequest is stop of one yard, the one exit over an unfinished activation.
func (cli *CLI) boundedStopRequest(request gateRequest) bool {
	return !request.profileResource && request.family == command.FamilyLifecycle && request.name == "stop" && !grammar.HelpRequested(request.arguments)
}

// releaseHistoryToken identifies the protected release history: journal,
// ledger compatibility projection and checkpoint, as journal writers change
// them under the owner barrier.
type releaseHistoryToken struct {
	journal, ledger, checkpoint string
	checkpointed                bool
}

func (cli *CLI) readReleaseHistory() (*releaseHistoryToken, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return nil, err
	}
	store, err := releasetransition.NewPOSIXV2Store(options.ConfigHome)
	if err != nil {
		return nil, err
	}
	journal, err := store.ReadCurrentJournal()
	if err != nil {
		return nil, err
	}
	ledger, err := store.ReadLedger()
	if err != nil {
		return nil, err
	}
	checkpoint, err := store.ReadMigrationCheckpoint()
	if err != nil {
		return nil, err
	}
	return &releaseHistoryToken{journal: string(journal.Fingerprint), ledger: string(ledger.Fingerprint),
		checkpoint: string(checkpoint.Fingerprint), checkpointed: checkpoint.Exists}, nil
}

// repairSourceBinding is the installed source authority and tooling a repair
// runs with: the running CLI is the published runtime of the completed
// journal's target, and its source proof names that journal's transaction and
// artifact. A development build or another staged or retained runtime with
// the same registry and catalog is not that source.
type repairSourceBinding struct{ source, tooling string }

func (cli *CLI) repairSources(ctx context.Context) (*repairSourceBinding, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return nil, releasegate.SourceRefusal{Predicate: "release-options"}
	}
	store, err := releasetransition.NewPOSIXV2Store(options.ConfigHome)
	if err != nil {
		return nil, releasegate.SourceRefusal{Predicate: "store"}
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil || !snapshot.Exists {
		return nil, releasegate.SourceRefusal{Predicate: "journal-absent"}
	}
	journal, err := releasetransition.ParseJournal(snapshot.Payload)
	if err != nil || journal.Checkpoint != releasetransition.JournalComplete {
		return nil, releasegate.SourceRefusal{Predicate: "journal-not-complete"}
	}
	bind := cli.sourceBinding
	if bind == nil {
		bind = cli.completedSourceBindings
	}
	source, tooling, err := bind(ctx, journal)
	var refusal releasegate.SourceRefusal
	if errors.As(err, &refusal) {
		return nil, refusal
	}
	if err != nil {
		return nil, releasegate.SourceProofRefusal(err)
	}
	return &repairSourceBinding{source: source, tooling: tooling}, nil
}

// completedSourceBindings binds the current source authority and tooling to a completed journal.
func (cli *CLI) completedSourceBindings(ctx context.Context, journal releasetransition.JournalRecord) (string, string, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return "", "", releasegate.SourceRefusal{Predicate: "release-options"}
	}
	inspector := releaseruntime.NewSourceInspector(cli.options.RepositoryRoot, cli.options.Stderr)
	defer inspector.Close()
	want := filepath.Join(options.RuntimeRoot, "releases", string(journal.Goal.Target), "config")
	dir, tooling, err := inspector.InspectSourceTooling(ctx, options.RuntimeRoot, cli.options.RepositoryRoot)
	if err != nil {
		return "", "", releasegate.SourceRefusal{Predicate: "tooling-dir", Detail: "the running tooling is not a published release runtime; want " + want}
	}
	if dir != want {
		return "", "", releasegate.SourceRefusal{Predicate: "tooling-dir", Detail: "got " + dir + ", want " + want}
	}
	proof, err := cli.inspectConfigSourceAdmission(ctx, inspector)
	switch {
	case err != nil:
		return "", "", releasegate.SourceProofRefusal(err)
	case proof.Metadata.Journal == nil || proof.Metadata.Journal.Checkpoint != releasetransition.JournalComplete:
		return "", "", releasegate.SourceRefusal{Predicate: "source-proof", Detail: "the proof names no completed journal"}
	case proof.Metadata.Journal.Transaction != journal.Transaction:
		return "", "", releasegate.SourceRefusal{Predicate: "proof-transaction", Detail: "proof " + string(proof.Metadata.Journal.Transaction) + ", journal " + string(journal.Transaction)}
	case proof.Metadata.Journal.ArtifactDigest != journal.ArtifactDigest:
		return "", "", releasegate.SourceRefusal{Predicate: "proof-artifact"}
	}
	return proof.Binding, tooling, nil
}

// recheck is the one post-consent check of a repair admission. It runs in
// preparedCommand.Execute right after the owner barrier is acquired, which
// every release journal writer holds: the history must be the one admitted,
// and a fresh inspection, which binds the installed source and runtime links
// to that history, must admit the invocation again. It runs once.
func (admission *gateAdmission) recheck(ctx context.Context, cli *CLI) error {
	if !admission.repair() || admission.rechecked {
		return nil
	}
	if cli.ownerMutationLock == nil {
		return errors.New("a repair admitted behind the release gate runs only on the owner host under its owner barrier")
	}
	current, err := cli.readReleaseHistory()
	if err != nil {
		return err
	}
	if current == nil || *current != admission.history {
		return fmt.Errorf("%w: the release changed after confirmation; rerun the command", domain.ErrPlanStale)
	}
	if admission.sources != nil {
		sources, err := cli.repairSources(ctx)
		if err != nil || *sources != *admission.sources {
			return fmt.Errorf("%w: the installed release source changed after confirmation; rerun the command", domain.ErrPlanStale)
		}
	}
	outcome, inspection, err := cli.inspectMutationGateInspection(ctx, admission.request.yard)
	if err != nil {
		return err
	}
	if outcome != nil {
		again, gate, _, _ := cli.decideGate(ctx, admission.request, outcome, inspection)
		if again == nil {
			return fmt.Errorf("%w: the release changed after confirmation: %s", domain.ErrPlanStale, strings.TrimSpace(mutationGateRefusalText(outcome, inspection)))
		}
		if again.kind == admissionBounded {
			gate = releasegate.Gate{}
		}
		admission.gate = &gate
	} else {
		admission.gate = &releasegate.Gate{}
	}
	if current, err = cli.readReleaseHistory(); err != nil {
		return err
	}
	if current == nil || *current != admission.history {
		return fmt.Errorf("%w: the release changed after confirmation; rerun the command", domain.ErrPlanStale)
	}
	admission.rechecked = true
	return nil
}

// verifyAfterEffect checks, still under the owner barrier, that a repair left
// release history as admitted, and names what the yard still needs.
func (admission *gateAdmission) verifyAfterEffect(ctx context.Context, cli *CLI) error {
	if !admission.repair() || !admission.rechecked {
		return nil
	}
	current, err := cli.readReleaseHistory()
	if err != nil {
		return err
	}
	if current == nil || *current != admission.history {
		return errors.New("the repair changed release history; run yard migrate --check")
	}
	if admission.kind == admissionBounded || admission.request.family == command.FamilyInit || admission.request.family == command.FamilyTeardown {
		return nil // init verifies its own readiness; a removed yard has none
	}
	outcome, inspection, err := cli.inspectMutationGateInspection(ctx, admission.request.yard)
	if err != nil || outcome == nil {
		return nil
	}
	if gate, ok := cli.yardScopedGate(outcome, inspection); ok {
		if state := gate.State(admission.request.yard); state.RepairOnly() || state.Pending {
			fmt.Fprintf(cli.options.Stderr, "yard: yard %s still needs attention; next: %s\n", admission.request.yard, gate.Step(admission.request.yard, admission.attempted()))
		}
	}
	return nil
}

// consumerRefreshAdmission decides the refresh of the yards a published
// configuration change reaches, on the release state after publication. A
// ready release runs the ordinary child. Otherwise the refresh is a repair of
// those consumer yards and carries what such a repair carries: a yard-scoped
// gate in which each consumer is open or limited to repair only by drift, the
// installed source bound, this inspection made under the owner barrier the
// sync holds, and release history unchanged by the refresh. Anything else is
// refused with each consumer's own next step.
func (cli *CLI) consumerRefreshAdmission(ctx context.Context, yard string, names []string) (bool, func() error, error) {
	done := func() error { return nil }
	const published = "configuration was published, but its refresh is refused: "
	refuse := func(cause string) (bool, func() error, error) {
		steps := make([]string, 0, len(names))
		for _, name := range names {
			steps = append(steps, domain.RenderAction(domain.Action{Verb: domain.VerbConfigApply, Yard: name}))
		}
		return false, nil, fmt.Errorf("%s%s; next: %s", published, cause, strings.Join(steps, ", "))
	}
	if cli.ownerMutationLock == nil {
		return refuse("it runs only under the owner barrier")
	}
	outcome, inspection, err := cli.inspectMutationGateInspection(ctx, yard)
	if err != nil {
		return false, nil, err
	}
	if outcome == nil {
		return false, done, nil
	}
	gate, ok := cli.yardScopedGate(outcome, inspection)
	if !ok {
		// A host-wide refusal carries its owner's own next step.
		return false, nil, errors.New(published + strings.TrimSpace(mutationGateRefusalText(outcome, inspection)))
	}
	gate = cli.withSource(ctx, gate)
	// Each consumer that config apply cannot refresh now is reported with the
	// one step it needs. Another yard's refused installed source refuses only
	// the consumers that need that repair.
	attempted := func(name string) domain.Action { return domain.Action{Verb: domain.VerbConfigApply, Yard: name} }
	var refusals []error
	repair := false
	for _, name := range names {
		if !gate.Admits(attempted(name)) {
			refusals = append(refusals, fmt.Errorf("%syard %s: next: %s", published, name, gate.Step(name, attempted(name))))
		}
		repair = repair || gate.State(name).RepairOnly()
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return false, nil, err
	}
	if !repair {
		// Open consumers refresh through the ordinary child, admitted on its own.
		return false, done, nil
	}
	history, err := cli.readReleaseHistory()
	if err != nil || history == nil {
		return refuse("its release history cannot be read")
	}
	admission := &gateAdmission{kind: admissionRepair, request: gateRequest{yard: yard, family: command.FamilyConfig, name: "config", arguments: []string{"apply"}}, history: *history, rechecked: true}
	return true, func() error {
		for _, name := range names {
			admission.request.yard = name
			if err := admission.verifyAfterEffect(ctx, cli); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// guardEffects refuses an adapter while a repair admission has not passed its
// recheck, so no repair reaches an effect outside preparedCommand.Execute.
func (cli *CLI) guardEffects(context.Context) error {
	if admission := cli.gateAdmitted; admission.repair() && !admission.rechecked {
		return errors.New("a repair admitted behind the release gate runs only through its confirmed plan")
	}
	return nil
}

// skipInvalidYards keeps a multi-yard verb going when other yards' own
// configuration cannot be loaded: those yards are skipped and reported. The
// selected yard's, or any other, refusal stays the verb's error.
func (cli *CLI) skipInvalidYards(targets []settings.Target, err error, loaded config.Loaded, report bool) ([]settings.Target, error) {
	if err == nil {
		return targets, nil
	}
	home := loaded.Context.Paths.ConfigHome
	findings, ok := activationYardFindings(err, "", true, home)
	for _, finding := range findings {
		ok = ok && finding.Kind == releasetransition.YardFindingConfig && finding.Yard != loaded.Context.YardName && finding.Yard != "default"
	}
	if !ok {
		return targets, err
	}
	if report {
		reported := map[string]bool{}
		for _, finding := range findings {
			if !reported[finding.Yard] {
				reported[finding.Yard] = true
				fmt.Fprintf(cli.options.Stderr, "yard: skipped yard %s: its configuration is invalid; next: yard -Y %s config validate\n", finding.Yard, finding.Yard)
			}
		}
	}
	return targets, nil
}

// statusYardGate classifies the local release for status when it is neither
// ready nor unknown; only then is the release reported once for all yards.
func (cli *CLI) statusYardGate(ctx context.Context, readiness *domain.ReleaseReadiness) (releasegate.Gate, bool) {
	if readiness == nil || readiness.Status == string(releasetransition.StatusReady) || readiness.Status == "unknown" {
		return releasegate.Gate{}, false
	}
	outcome, inspection, err := cli.inspectMutationGateInspection(ctx, "default")
	if err != nil || outcome == nil {
		return releasegate.Gate{}, false
	}
	gate, ok := cli.yardScopedGate(outcome, inspection)
	if ok {
		gate = cli.withSource(ctx, gate)
	}
	return gate, ok
}

// printYardAttention prints one yard's findings under it, with its next step.
func (cli *CLI) printYardAttention(gate releasegate.Gate, yard string) {
	state := gate.State(yard)
	if _, implicated := gate.Yards[yard]; !implicated && !gate.EveryYard {
		return
	}
	if gate.EveryYard && yard != "default" {
		fmt.Fprintln(cli.options.Stdout, "  attention the default yard's configuration is invalid; it underlies this yard")
		fmt.Fprintf(cli.options.Stdout, "    next: %s\n", gate.Step("default", domain.Action{}))
		return
	}
	messages := state.Messages
	if len(messages) == 0 {
		messages = []string{"this yard needs attention"}
	}
	for _, message := range messages {
		fmt.Fprintf(cli.options.Stdout, "  attention %s\n", message)
	}
	fmt.Fprintf(cli.options.Stdout, "    next: %s\n", gate.Step(yard, domain.Action{}))
}

// unfinishedActivationStop admits stopping one local yard while an activation
// of the active release is unfinished. A stopped yard is deferred like any
// stopped yard, so the release can complete without it; stop keeps its own
// session guards, and --force its own consent. Nothing else is admitted there.
func (cli *CLI) unfinishedActivationStop(ctx context.Context, yard string, outcome *releasetransition.Outcome, inspection *releasetransition.Inspection) bool {
	// An unfinished journal reports recovering, or operator-action-required
	// when an observation, such as of a lost guest agent, is refused.
	if outcome.Status != releasetransition.StatusRecovering && outcome.Status != releasetransition.StatusOperatorActionRequired ||
		outcome.Active == "" || outcome.Active != outcome.Target ||
		inspection == nil || inspection.Outcome != outcome || inspection.Resume == nil {
		return false
	}
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return false
	}
	store, err := releasetransition.NewPOSIXV2Store(options.ConfigHome)
	if err != nil {
		return false
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil || !snapshot.Exists {
		return false
	}
	journal, err := releasetransition.ParseJournal(snapshot.Payload)
	if err != nil || journal.Checkpoint != releasetransition.JournalReconciling || journal.Transaction != *inspection.Resume ||
		journal.Goal.Target != outcome.Active {
		return false
	}
	loaded, err := cli.loadContext(yard)
	return err == nil && loaded.Context.AccessKind == domain.AccessLocal
}
