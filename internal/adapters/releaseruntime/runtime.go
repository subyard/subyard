package releaseruntime

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/blang/semver/v4"
	"golang.org/x/sys/unix"
)

type Config struct {
	// OwnerLockHeld reports whether the calling operation already owns the
	// installation barrier that the transition child inherits.
	OwnerLockHeld  func() bool
	Inputs         CommandInputs
	Context        RuntimeContext
	Installer      string
	RepositoryRoot string
	OperatorInput  *os.File
	// AssumeYes reports the confirmed command's --yes, which also answers the
	// engine's separate live work question.
	AssumeYes                 func() bool
	Stdout                    io.Writer
	Stderr                    io.Writer
	Progress                  io.Writer
	HTTPClient                *http.Client
	InstalledRuntimePresence  func(context.Context, string, config.Loaded, string) (ports.RuntimePresence, error)
	ProfileRuntimeObservation func(context.Context, string, config.Loaded, string) (ports.RuntimeObservation, error)
	// The active release's rollback-observe and rollback-apply of one owner.
	ProfileRuntimeRollbackObservation func(context.Context, string, config.Loaded, string) (ports.RuntimeObservation, error)
	ProfileRuntimeRollbackApply       func(ctx context.Context, root string, loaded config.Loaded, id, operation, actual, desired, consequence string) error
	YardInstance                      func(context.Context, config.Loaded) (ports.InstanceInfo, error)
	// ConfigurationState supplies configuration state that update --check
	// reports beside its inspection, such as ignored operator assignments.
	ConfigurationState func() []config.ConfigurationState
}

type Prepared struct {
	Request releasetransition.ProcessRequest `json:"-"`
	Action  domain.ActionID
	Changed bool
	// Consequences includes the candidate assessment, operation steps and release notices.
	Consequences []string
	// AgentCleanup reports accepted rollback limitations, without authorizing cleanup.
	AgentCleanup        []releasetransition.RollbackBoundary `json:",omitempty"`
	AgentCleanupWarning string                               `json:",omitempty"`
	RefreshConfigs      bool
	ActiveLauncher      string
	SourceRelease       string
	SourceVersion       string
	TargetRelease       string
	TargetVersion       string
	Steps               []domain.OperationStep
	Binding             string       `json:"-"`
	Close               func() error `json:"-"`
	// RepairCurrent identifies protected recovery of the active release before release selection.
	RepairCurrent bool
	// UpdatePath lists the versions of a multi-hop update; this update
	// activates its second entry, whose launcher continues the walk.
	UpdatePath []string `json:",omitempty"`
	// UpdatePathNotices are plan notices for the hop and the retired rollback target.
	UpdatePathNotices []string `json:",omitempty"`
	// BootstrapRepositoryRoot is the canonical repository to use for a fresh
	// post-activation repair after the bootstrap's own repository was moved.
	BootstrapRepositoryRoot string `json:"-"`
	run                     func(context.Context) error
	check                   func(context.Context) (releasetransition.Inspection, error)
	nativePlan              releasetransition.PlanToken
	currentReport           *currentReport
	// Set only after the verified owner returns a validated ready convergence.
	convergedOutcome *releasetransition.Outcome
	// Set only for an ordinary resume of an unfinished journal.
	newerRelease func(context.Context) NewerRelease
	// Set only for a rollback preparation: the observation its plan binds.
	preparation *formatObservation
}

type verifiedPreparationError struct {
	cause    error
	prepared Prepared
}

func (failure verifiedPreparationError) Error() string { return failure.cause.Error() }
func (failure verifiedPreparationError) Unwrap() error { return failure.cause }

func VerifiedPreparation(err error) (Prepared, bool) {
	var failure verifiedPreparationError
	if !errors.As(err, &failure) {
		return Prepared{}, false
	}
	return failure.prepared, true
}

func (prepared Prepared) Execute(ctx context.Context) error {
	if prepared.run == nil {
		return errors.New("release operation was not prepared")
	}
	return prepared.run(ctx)
}

// Check reinspects the exact release selected by this operation without fetching
// another release or authorizing any further changes. Like update --check, it
// supports retained owners whose configuration refresh is completed by the caller.
func (prepared Prepared) Check(ctx context.Context) (releasetransition.Inspection, error) {
	if prepared.check == nil {
		return releasetransition.Inspection{}, errors.New("release check was not prepared")
	}
	return prepared.check(ctx)
}

type Runtime struct {
	config                 Config
	pinnedCandidateRoot    *os.File
	pinnedCandidateRelease releasetransition.ReleaseID
	relocatedCandidates    map[string]string
}

func New(config Config) *Runtime {
	if config.HTTPClient == nil {
		config.HTTPClient = http.DefaultClient
	}
	return &Runtime{config: config}
}

func (runtime *Runtime) Close() error {
	if runtime == nil {
		return nil
	}
	if runtime.pinnedCandidateRoot == nil {
		return nil
	}
	root := runtime.pinnedCandidateRoot
	runtime.pinnedCandidateRoot = nil
	runtime.pinnedCandidateRelease = ""
	return root.Close()
}

type protectedTransitionInspection struct {
	journal                       releasetransition.JournalRecord
	journalSnapshot               releasetransition.ProtectedSnapshot
	owner                         candidateVerification
	target                        candidateVerification
	request                       releasetransition.ProcessRequest
	inspection                    releasetransition.Inspection
	activationReconciliationOwned bool
	recoveryRequest               *releasetransition.RecoveryProcessRequest
}

// unsupportedReleaseOwnerError prevents historical compatibility from adopting experimental metadata.
type unsupportedReleaseOwnerError struct{}

func (unsupportedReleaseOwnerError) Error() string {
	return "experimental release-owner metadata is unsupported; use an ordinary Go runtime"
}

// inspectionFailure renders a failed protected inspection: a public outcome
// keeps its diagnostics, any other cause stays redacted.
func (runtime *Runtime) inspectionFailure(parsed options, err error) (Prepared, error) {
	var public publicReleaseInspectionError
	if errors.As(err, &public) {
		if parsed.check {
			return runtime.preparePublicInspectionOutcome(parsed, public.outcome, public.cause), nil
		}
		return Prepared{}, public.publicError()
	}
	return Prepared{}, redactReleaseInspectionError(err)
}

func allowsCompletedMetadataAdmission(protected *protectedTransitionInspection, err error) bool {
	var selected unsupportedReleaseOwnerError
	if errors.As(err, &selected) || errors.Is(err, releasetransition.ErrCompatibilityIngressUnavailable) {
		return false
	}
	return err != nil || protected != nil &&
		protected.journal.Checkpoint == releasetransition.JournalComplete &&
		protected.inspection.Outcome.Status == releasetransition.StatusOperatorActionRequired
}

type redactedReleaseInspectionError struct{ cause error }

type publicReleaseInspectionError struct {
	cause    error
	outcome  releasetransition.Outcome
	blockers []releasetransition.Blocker
}

func (err publicReleaseInspectionError) Error() string { return err.cause.Error() }

func (err publicReleaseInspectionError) Unwrap() error { return err.cause }

// publicError preserves an already typed public cause, including complete local
// rollback findings, while arbitrary inspection causes retain their redaction.
func (err publicReleaseInspectionError) publicError() error {
	if _, public := TransitionOutcome(err.cause); public {
		return err.cause
	}
	return transitionOutcomeError(err.outcome)
}

func (err redactedReleaseInspectionError) Error() string {
	return "release transition inspection failed"
}

func (err redactedReleaseInspectionError) Unwrap() error { return err.cause }

func redactReleaseInspectionError(err error) error {
	if err == nil {
		return nil
	}
	return redactedReleaseInspectionError{cause: err}
}

// InspectMutationGate reads an existing protected v2 transition and delegates
// its exact read-only inspection to the verified transition owner. A nil
// outcome means there is no v2 journal or its complete state is semantically ready.
func (runtime *Runtime) InspectMutationGate(
	ctx context.Context,
	runtimeRoot string,
	configHome string,
	yard string,
) (*releasetransition.Outcome, error) {
	inspection, err := runtime.InspectMutationGateInspection(ctx, runtimeRoot, configHome, yard)
	if err != nil || inspection == nil || inspection.Outcome.Status == releasetransition.StatusReady {
		return nil, err
	}
	outcome := *inspection.Outcome
	return &outcome, nil
}

// InspectMutationGateInspection retains the verified owner's structured blockers
// for bounded local recovery admission. It confers no execution authority.
func (runtime *Runtime) InspectMutationGateInspection(
	ctx context.Context, runtimeRoot, configHome, yard string,
) (*releasetransition.Inspection, error) {
	inheritedSettingIDs := runtime.config.Inputs.InheritedSettingIDs()
	ctx = context.WithValue(ctx, journalGateInspectionKey{}, &journalGateInspection{})
	inspection, err := runtime.inspectProtectedTransition(
		ctx, runtimeRoot, configHome, yard, inheritedSettingIDs,
	)
	if err == nil && inspection != nil && yard == "default" &&
		inspection.journal.Checkpoint != releasetransition.JournalComplete && currentScopeBlocker(inspection.inspection) {
		before, readErr := runtime.readCurrentSnapshot(runtimeRoot, configHome)
		if readErr != nil {
			return nil, redactReleaseInspectionError(readErr)
		}
		inspection, err = runtime.recoverCurrentScope(ctx, runtimeRoot, configHome, before, inspection)
	}
	if err != nil {
		var public publicReleaseInspectionError
		if errors.As(err, &public) {
			return &releasetransition.Inspection{Outcome: &public.outcome}, nil
		}
		return nil, redactReleaseInspectionError(err)
	}
	if inspection == nil {
		return nil, nil
	}
	return &inspection.inspection, nil
}

func (runtime *Runtime) inspectProtectedTransition(
	ctx context.Context,
	runtimeRoot string,
	configHome string,
	yard string,
	inheritedSettingIDs []string,
) (result *protectedTransitionInspection, resultErr error) {
	store, err := releasetransition.NewPOSIXV2Store(configHome)
	if err != nil {
		return nil, err
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil {
		return nil, newPublicReleaseInspectionError(
			err, runtimeRoot, "unknown", nil, releasetransition.CodeJournalInvalid,
			"the protected release transition journal cannot be inspected safely",
			"restore protected release metadata from backup, then run yard update --check",
		)
	}
	if !snapshot.Exists {
		return nil, nil
	}
	journal, err := releasetransition.ParseJournal(snapshot.Payload)
	if err != nil {
		return nil, newPublicReleaseInspectionError(
			err, runtimeRoot, "unknown", nil, releasetransition.CodeJournalInvalid,
			"the protected release transition journal is invalid",
			"restore protected release metadata from backup, then run yard update --check",
		)
	}
	if err := journal.CheckIngressSupport(); err != nil {
		return nil, newPublicReleaseInspectionError(err, runtimeRoot, journal.Goal.Target, &journal.Transaction,
			releasetransition.CodePreconditionBlocked, err.Error(),
			"restore protected release metadata from backup, then run yard update --check")
	}
	if err := store.ValidateCurrentRecovery(journal); err != nil {
		return nil, newPublicReleaseInspectionError(err, runtimeRoot, journal.Goal.Target, &journal.Transaction,
			releasetransition.CodeJournalInvalid, "the activation recovery receipt is missing or invalid",
			"restore protected release metadata from backup, then run yard update --check")
	}
	root, err := validateReleaseRoot(runtimeRoot, "runtime root")
	if err != nil {
		return nil, newPublicReleaseInspectionError(
			err, runtimeRoot, journal.Goal.Target, &journal.Transaction,
			releasetransition.CodeDependencyUnavailable,
			"the journal-selected release store cannot be inspected safely",
			"restore the journal-selected release, then run yard update --check",
		)
	}
	target := publishedCandidate{
		release: journal.Goal.Target,
		root:    filepath.Join(root, "releases", string(journal.Goal.Target)),
	}
	verifiedTarget, err := runtime.verifyPublishedCandidate(
		ctx, target, root, &journal.ArtifactDigest,
	)
	if err != nil {
		return nil, newPublicReleaseInspectionError(
			fmt.Errorf("verify journal-selected release: %w", err), runtimeRoot,
			journal.Goal.Target, &journal.Transaction,
			releasetransition.CodeDependencyUnavailable,
			"the journal-selected release is unavailable or unverified",
			"restore the journal-selected release, then run yard update --check",
		)
	}
	defer verifiedTarget.Close()
	if !strings.HasPrefix(string(target.release), verifiedTarget.version+"-") {
		return nil, newPublicReleaseInspectionError(
			errors.New("published release name does not match the verified engine version"),
			runtimeRoot, journal.Goal.Target, &journal.Transaction,
			releasetransition.CodeDependencyUnavailable,
			"the journal-selected release identity is inconsistent",
			"restore the journal-selected release, then run yard update --check",
		)
	}
	completedRollback := journal.Goal.Direction == releasetransition.DirectionActivatePrevious &&
		journal.Checkpoint == releasetransition.JournalComplete
	publicCandidateFailure := func(cause error) error {
		return newPublicReleaseInspectionError(
			cause, runtimeRoot, journal.Goal.Target, &journal.Transaction,
			releasetransition.CodeDependencyUnavailable,
			"the journal-selected release cannot provide a valid transition inspection",
			"restore the journal-selected release, then run yard update --check",
		)
	}
	var completedLinks runtimeLinkSnapshot
	if completedRollback {
		completedLinks.current = runtimeLinkState{present: true, target: "releases/" + string(journal.Goal.Target)}
		previous := journal.Releases.Previous
		if journal.Releases.From != journal.Releases.Target {
			from := journal.Releases.From
			previous = &from
		}
		if previous != nil {
			completedLinks.previous = runtimeLinkState{present: true, target: "releases/" + string(*previous)}
		}
		observed, err := runtime.inspectRuntimeLinks(root)
		if err != nil || observed != completedLinks {
			return nil, publicCandidateFailure(errors.New("completed rollback completion does not match actual runtime links"))
		}
	}
	verifiedOwner := verifiedTarget
	owner := target
	if verifiedTarget.registryDigest != journal.RegistryDigest {
		if journal.Goal.Direction != releasetransition.DirectionActivatePrevious {
			return nil, publicCandidateFailure(
				errors.New("journal target does not own the protected transition registry"),
			)
		}
		owner = publishedCandidate{
			release: journal.Releases.From,
			root:    filepath.Join(root, "releases", string(journal.Releases.From)),
		}
		verifiedOwner, err = runtime.verifyPublishedCandidate(ctx, owner, root, nil)
		if err != nil {
			return nil, publicCandidateFailure(
				fmt.Errorf("verify journal transition owner: %w", err),
			)
		}
		defer verifiedOwner.Close()
		if !strings.HasPrefix(string(owner.release), verifiedOwner.version+"-") ||
			verifiedOwner.registryDigest != journal.RegistryDigest {
			return nil, publicCandidateFailure(
				errors.New("journal transition owner does not match the protected registry"),
			)
		}
	}
	request := releasetransition.ProcessRequest{
		SchemaVersion:       releasetransition.ProcessProtocolSchemaV1,
		Mode:                releasetransition.ProcessInspect,
		RuntimeRoot:         root,
		ConfigHome:          configHome,
		Yard:                yard,
		Target:              journal.Goal.Target,
		Direction:           journal.Goal.Direction,
		ArtifactDigest:      journal.ArtifactDigest,
		RegistryDigest:      journal.RegistryDigest,
		InheritedSettingIDs: slices.Clone(inheritedSettingIDs),
		SourceIngress:       journal.SourceIngress,
	}
	if request.Direction == releasetransition.DirectionActivatePrevious {
		if err := runtime.inspectRollbackCompatibility(ctx, verifiedTarget, request, nil); err != nil {
			var public publicReleaseInspectionError
			if errors.As(err, &public) {
				return nil, err
			}
			return nil, publicCandidateFailure(err)
		}
	}
	// Command admission tries the owner barrier without waiting.
	// Bind this read-only launch to the exact journal we already inspected.
	_, gate := ctx.Value(journalGateInspectionKey{}).(*journalGateInspection)
	var before currentSnapshot
	if gate {
		before, err = runtime.readCurrentSnapshot(root, configHome)
		if err != nil || !sameProtectedSnapshot(before.journal, snapshot) {
			return nil, staleRetainedSelection(root, request.Target)
		}
		ctx = context.WithValue(ctx, journalGateInspectionKey{}, &journalGateInspection{request: request, fingerprint: snapshot.Fingerprint})
	}
	response, err := runtime.invokeVerifiedCandidateTransition(ctx, verifiedOwner, request, "")
	if err != nil {
		if gate && errors.Is(err, domain.ErrPlanStale) {
			return nil, err
		}
		return nil, publicCandidateFailure(err)
	}
	if gate {
		after, err := runtime.readCurrentSnapshot(root, configHome)
		if err != nil || !sameCurrentSnapshot(before, after) {
			return nil, staleRetainedSelection(root, request.Target)
		}
	}
	if response.Inspection == nil && response.Outcome != nil &&
		journal.Goal.Direction == releasetransition.DirectionActivatePrevious {
		outcome := *response.Outcome
		if outcome.Status == releasetransition.StatusOperatorActionRequired &&
			outcome.Code == releasetransition.CodeRollbackIncompatible &&
			outcome.Transaction != nil && *outcome.Transaction == journal.Transaction &&
			releasetransition.ValidateProcessOutcome(journal.Goal, outcome) == nil {
			observed, err := runtime.inspectRuntimeLinks(root)
			actual := releaseLinksFromRuntimeSnapshot(observed)
			if err == nil && outcome.Active == actual.Active &&
				(outcome.Previous == nil) == (actual.Previous == nil) &&
				(outcome.Previous == nil || *outcome.Previous == *actual.Previous) {
				return nil, publicReleaseInspectionError{cause: transitionOutcomeError(outcome), outcome: outcome}
			}
		}
	}
	if response.Inspection == nil || response.Outcome != nil {
		return nil, publicCandidateFailure(errors.New("candidate returned an invalid release inspection"))
	}
	inspection := response.Inspection
	if err := releasetransition.ValidateProcessInspection(journal.Goal, *inspection); err != nil {
		return nil, publicCandidateFailure(
			fmt.Errorf("candidate returned an inconsistent release inspection: %w", err),
		)
	}
	if completedRollback {
		observed, err := runtime.inspectRuntimeLinks(root)
		expected := releaseLinksFromRuntimeSnapshot(completedLinks)
		outcome := inspection.Outcome
		if err != nil || observed != completedLinks || outcome.Active != expected.Active ||
			(outcome.Previous == nil) != (expected.Previous == nil) ||
			(outcome.Previous != nil && *outcome.Previous != *expected.Previous) {
			return nil, publicCandidateFailure(errors.New("completed rollback inspection does not report the actual runtime links"))
		}
	}
	completedRepair := journal.Checkpoint == releasetransition.JournalComplete &&
		inspection.Outcome.Status == releasetransition.StatusMigrationRequired &&
		inspection.Outcome.Transaction == nil
	if !completedRepair && (inspection.Outcome.Transaction == nil ||
		*inspection.Outcome.Transaction != journal.Transaction) {
		return nil, publicCandidateFailure(
			errors.New("candidate returned an inconsistent release inspection transaction"),
		)
	}
	if journal.Checkpoint != releasetransition.JournalComplete {
		if inspection.Resume == nil || *inspection.Resume != journal.Transaction ||
			inspection.Plan != journal.ResumePlan {
			return nil, publicCandidateFailure(
				errors.New("candidate returned an inconsistent release inspection resume plan"),
			)
		}
	} else if inspection.Resume != nil {
		return nil, publicCandidateFailure(
			errors.New("candidate returned a resume plan for a complete release transition"),
		)
	}
	if journal.Checkpoint == releasetransition.JournalComplete &&
		inspection.Outcome.Status == releasetransition.StatusRecovering &&
		inspection.Outcome.Code == releasetransition.CodeRecoveryPending {
		// Older protected callers need the historical transaction on the V1
		// wire. Restore the canonical fresh-plan status only after validating
		// that history, the absent Resume, and the actual completed links.
		observed, err := runtime.inspectRuntimeLinks(root)
		actual := releaseLinksFromRuntimeSnapshot(observed)
		outcome := *inspection.Outcome
		if err != nil || actual.Active != journal.Goal.Target || outcome.Active != actual.Active ||
			(outcome.Previous == nil) != (actual.Previous == nil) ||
			(outcome.Previous != nil && *outcome.Previous != *actual.Previous) {
			return nil, publicCandidateFailure(errors.New("activation repair inspection does not report the actual completed links"))
		}
		outcome.Status = releasetransition.StatusMigrationRequired
		outcome.Code = releasetransition.CodeTransitionRequired
		outcome.Transaction = nil
		inspection.Outcome = &outcome
	}
	protected := &protectedTransitionInspection{
		journal: journal, journalSnapshot: snapshot,
		owner: candidateVerification{
			candidate: owner, digest: verifiedOwner.manifestDigest, version: verifiedOwner.version,
			registryDigest: verifiedOwner.registryDigest,
		},
		target: candidateVerification{
			candidate: target, digest: verifiedTarget.manifestDigest, version: verifiedTarget.version,
			registryDigest: verifiedTarget.registryDigest,
		},
		request: request, inspection: *inspection,
		activationReconciliationOwned: response.ActivationReconciliationOwned,
	}
	return runtime.inspectActivationRecovery(ctx, verifiedOwner, protected)
}

func newPublicReleaseInspectionError(
	cause error,
	runtimeRoot string,
	target releasetransition.ReleaseID,
	transaction *releasetransition.TransactionID,
	code releasetransition.OutcomeCode,
	message string,
	retry string,
) error {
	outcome := observedPublicReleaseOutcome(
		runtimeRoot, target, transaction, code, message, retry,
	)
	return publicReleaseInspectionError{cause: cause, outcome: outcome}
}

// ReleaseStateChanging is the transient refusal of a gate that met an owner
// writer: a retry may pass.
const ReleaseStateChanging = releasetransition.ReleaseStateChanging

func observedPublicReleaseOutcome(
	runtimeRoot string,
	target releasetransition.ReleaseID,
	transaction *releasetransition.TransactionID,
	code releasetransition.OutcomeCode,
	message string,
	retry string,
) releasetransition.Outcome {
	links := releasetransition.ReleaseLinks{}
	if store, err := releasetransition.NewRuntimeLinkStore(runtimeRoot); err == nil {
		if observed, observeErr := store.Observe(); observeErr == nil {
			links = observed
		}
	}
	return publicReleaseOutcome(links, target, transaction, code, message, retry)
}

func publicReleaseOutcome(
	links releasetransition.ReleaseLinks,
	target releasetransition.ReleaseID,
	transaction *releasetransition.TransactionID,
	code releasetransition.OutcomeCode,
	message string,
	retry string,
) releasetransition.Outcome {
	return releasetransition.Outcome{
		Status: releasetransition.StatusOperatorActionRequired,
		Active: links.Active, Previous: links.Previous, Target: target,
		Code: code, Message: message, Retry: retry, Transaction: transaction,
	}
}

// PrepareTransition downloads a private draft and performs verified, candidate-owned
// inspection before confirmation. Execute publishes that approved draft when needed
// and carries the exact inspected plan into candidate-owned convergence.
func (runtime *Runtime) PrepareTransition(
	ctx context.Context,
	arguments []string,
	configHome string,
	yard string,
) (Prepared, error) {
	return runtime.prepareTransition(ctx, arguments, configHome, yard, false, nil)
}

// prepareTransition prepares one update. walk is the update path whose first
// hop this preparation selects; nil otherwise.
func (runtime *Runtime) prepareTransition(
	ctx context.Context,
	arguments []string,
	configHome string,
	yard string,
	rerun bool,
	walk []string,
) (Prepared, error) {
	prepared, err := runtime.prepareTransitionStep(ctx, arguments, configHome, yard, rerun, walk)
	if err == nil && prepared.Action == "update.activate" && prepared.UpdatePath == nil {
		prepared.UpdatePath = slices.Clone(walk)
		prepared.UpdatePathNotices = updatePathNotices(walk, runtime.config.Inputs.value(UpdatePathInput, runtime.config.Context), prepared.TargetVersion)
		prepared.Consequences = append(prepared.Consequences, prepared.UpdatePathNotices...)
	}
	return prepared, err
}

func (runtime *Runtime) prepareTransitionStep(
	ctx context.Context,
	arguments []string,
	configHome string,
	yard string,
	rerun bool,
	walk []string,
) (Prepared, error) {
	inheritedSettingIDs := runtime.config.Inputs.InheritedSettingIDs()
	parsed, help, err := runtime.parse(arguments)
	if err != nil {
		return Prepared{}, err
	}
	// A rerun repeats the admission without its progress.
	parsed.quiet = rerun
	parsed.updatePath = walk
	parsed.rerun = func(ctx context.Context) (Prepared, error) {
		return runtime.prepareTransition(ctx, arguments, configHome, yard, true, walk)
	}
	if help {
		return runtime.prepareHelp(), nil
	}
	if !filepath.IsAbs(configHome) {
		return Prepared{}, errors.New("release transition config home must be absolute")
	}
	// Retired ingress must refuse before even a version probe executes its owner.
	// Other metadata failures retain their ordinary inspection diagnostics below.
	if store, readErr := releasetransition.NewPOSIXV2Store(configHome); readErr == nil {
		if snapshot, readErr := store.ReadCurrentJournal(); readErr == nil && snapshot.Exists {
			if journal, parseErr := releasetransition.ParseJournal(snapshot.Payload); parseErr == nil {
				if ingressErr := journal.CheckIngressSupport(); ingressErr != nil {
					return runtime.inspectionFailure(parsed, newPublicReleaseInspectionError(
						ingressErr, parsed.root, journal.Goal.Target, &journal.Transaction,
						releasetransition.CodePreconditionBlocked, ingressErr.Error(),
						"restore protected release metadata from backup, then run yard update --check"))
				}
			}
		}
	}
	bootstrapDraft := runtime.config.Inputs.bootstrapDraft
	var draftRoot string
	var verified *verifiedPublishedCandidate
	closeDraft := func() error {
		var err error
		if verified != nil {
			err = errors.Join(verified.cleanupDraft(), verified.Close())
		}
		if draftRoot != "" && bootstrapDraft == "" {
			err = errors.Join(err, cleanupDraftWrapper(draftRoot))
		}
		if err != nil {
			err = fmt.Errorf("release draft preserved at %q: %w", draftRoot, err)
			if runtime.config.Stderr != nil {
				fmt.Fprintln(runtime.config.Stderr, err)
			}
		}
		return err
	}
	draftOwned := true
	defer func() {
		if draftOwned {
			_ = closeDraft()
		}
	}()
	adoptBootstrapDraft := func(inspectEntrypoints bool) error {
		if err := requirePreparedReleaseRoots(parsed, true); err != nil {
			return err
		}
		root, candidate, err := runtime.verifyBootstrapDraft(ctx, parsed, bootstrapDraft)
		draftRoot, verified = root, candidate
		if err != nil {
			return fmt.Errorf("bootstrap release draft is not verified: %w", err)
		}
		if entrypoints := runtime.config.Inputs.values["SUBYARD_INSTALL_ENTRYPOINTS"]; inspectEntrypoints && entrypoints != "" {
			if err := runtime.runVerifiedCandidate(ctx, verified, parsed.root, []string{"_installation", "inspect"}, strings.NewReader(entrypoints), io.Discard, ""); err != nil {
				return fmt.Errorf("inspect installation with verified bootstrap candidate: %w", err)
			}
		}
		return nil
	}
	retainDraft := func(prepared *Prepared) {
		if bootstrapDraft != "" {
			prepared.BootstrapRepositoryRoot = filepath.Join(parsed.root, "releases", prepared.TargetRelease)
		}
		originalClose := prepared.Close
		prepared.Close = func() error {
			var closeErr error
			if originalClose != nil {
				closeErr = originalClose()
			}
			return errors.Join(closeErr, closeDraft())
		}
		draftOwned = false
	}
	if !parsed.check && runtime.config.Progress != nil && walk == nil {
		version, ok := runtime.activeVersion(ctx, parsed.root)
		if !ok {
			version = "unknown"
		}
		runtime.progress(parsed, "Installed version: %s", version)
	}
	runtime.progress(parsed, "Inspecting the installed release...")
	protected, err := runtime.inspectProtectedTransition(
		ctx, parsed.root, configHome, yard, inheritedSettingIDs,
	)
	if parsed.versionExplicit {
		if refusal := runtime.unfinishedSourceAnchorError(ctx, parsed.root, configHome); refusal != nil {
			// The protected inspection's own public refusal or blockers are
			// independent of the source anchor. An inspection that could not be
			// read adds nothing.
			var public publicReleaseInspectionError
			if errors.As(err, &public) {
				return Prepared{}, domain.CollectRefusals(refusal, public.publicError())
			}
			if err == nil {
				return Prepared{}, domain.CollectRefusals(append([]error{refusal}, protectedInspectionRefusals(protected)...)...)
			}
			return Prepared{}, refusal
		}
	}
	var completedAdmission *SourceAdmission
	// The original inspection result stays the answer for a same-target retry.
	originalProtected, originalErr := protected, err
	// A validated fresh repair still belongs to the exact original owner.
	// Metadata admission is only a fallback for unavailable or blocked inspection.
	if !parsed.rollback && allowsCompletedMetadataAdmission(protected, err) {
		proof, proofErr := runtime.InspectSourceAdmission(ctx, parsed.root, configHome)
		if proofErr == nil && proof.Metadata.Journal != nil && proof.Metadata.Journal.Checkpoint == releasetransition.JournalComplete && proof.Metadata.Journal.SourceIngress == nil {
			completedAdmission = &proof
			err = nil
			protected = nil
		}
	}
	var newerRelease *releasetransition.JournalReplacement
	// replaced is the unfinished journal a newer release would replace, by its source
	// and target versions.
	var replaced unfinishedHop
	if err != nil {
		if newerRelease = newerReleaseAfterInspectionError(parsed, configHome, err); newerRelease != nil {
			err, protected = nil, nil
		}
	}
	if err != nil {
		return runtime.inspectionFailure(parsed, err)
	}
	if protected != nil {
		unfinished := protected.journal.Checkpoint != releasetransition.JournalComplete ||
			protected.inspection.Outcome.Status != releasetransition.StatusReady
		exactCompletedTarget := !parsed.offline && protected.journal.SourceIngress != nil &&
			parsed.version != "" && parsed.version == protected.target.version &&
			(parsed.tag == "" || parsed.tag == "v"+protected.target.version) && !parsed.rollback && !parsed.force
		// Owners prepared for rollback report their converted state as drift;
		// only that drift leaves the rollback admitted.
		if (unfinished || exactCompletedTarget) && !(parsed.rollback && runtime.preparedDriftOnly(ctx, parsed.root, protected)) {
			if unfinished {
				newerRelease = newerReleaseReplacement(parsed, configHome)
				if newerRelease != nil {
					source, _ := runtime.releaseVersion(ctx, parsed.root, protected.journal.Releases.From)
					replaced = forwardHop(protected.journal.Goal.Direction, source, protected.target.version)
				}
			}
			if newerRelease == nil {
				runtime.setV0111StandaloneRetry(ctx, parsed.root, protected)
				runtime.setV0173StandaloneRetry(ctx, parsed.root, protected)
				if bootstrapDraft != "" {
					if err := adoptBootstrapDraft(parsed.version == protected.target.version); err != nil {
						return Prepared{}, err
					}
				}
				prepared, err := runtime.prepareProtectedTransition(ctx, parsed, protected)
				if err == nil && verified != nil && !parsed.check {
					retainDraft(&prepared)
				}
				if err == nil && unfinished {
					prepared.newerRelease = runtime.newerReleaseProbe(parsed, configHome)
				}
				return prepared, err
			}
		}
	}
	if parsed.rollback {
		return runtime.prepareRetainedTransition(
			ctx, parsed, configHome, yard, inheritedSettingIDs,
		)
	}
	sourceIngress, err := sourceIngressRequestFromEnvironment(runtime.config.Inputs.values)
	if err != nil {
		return Prepared{}, err
	}
	if newerRelease != nil && parsed.offline {
		if verified, standalone := runtime.verifiedStandaloneCandidateRoot(ctx, parsed.root); standalone {
			defer verified.Close()
			if verified.version == parsed.version {
				prepared, err := runtime.prepareVerifiedReplacementTransition(ctx, parsed, verified, releasetransition.ProcessRequest{
					SchemaVersion: releasetransition.ProcessProtocolSchemaV1,
					Mode:          releasetransition.ProcessInspect,
					RuntimeRoot:   parsed.root, ConfigHome: configHome, Yard: yard,
					Target: verified.candidate.release, Direction: releasetransition.DirectionActivateTarget,
					ArtifactDigest:      verified.manifestDigest,
					InheritedSettingIDs: slices.Clone(inheritedSettingIDs),
					SourceIngress:       sourceIngress, Replacement: newerRelease,
				})
				if err != nil {
					return runtime.inspectionFailure(parsed, err)
				}
				return prepared, nil
			}
		}
	}
	current, err := inspectRuntimeLink(parsed.root, "current")
	if err != nil {
		return Prepared{}, err
	}
	if !current.present {
		return Prepared{}, errors.New(
			"release-transition-uninitialized: current runtime is missing; use the verified bootstrap installer",
		)
	}
	if bootstrapDraft == "" {
		publishOnly, err := installerSupportsPublishOnly(runtime.config.Installer)
		if err != nil {
			return Prepared{}, err
		}
		if !publishOnly {
			return Prepared{}, errors.New(
				"release-transition-unsupported: active runtime requires a bridge release with immutable publication support",
			)
		}
	}
	discovered := parsed.version == ""
	walkable := updatePathEligible(walk != nil, parsed.tag != "", bootstrapDraft != "", completedAdmission != nil)
	if discovered {
		if parsed.offline {
			return Prepared{}, errors.New("offline mode requires --version")
		}
		runtime.progress(parsed, "Checking for the latest stable release...")
		parsed.tag, err = runtime.latestTag(ctx, parsed.repository)
		if err != nil {
			return Prepared{}, err
		}
		parsed.version = strings.TrimPrefix(parsed.tag, "v")
	} else if parsed.tag == "" {
		parsed.tag = "v" + parsed.version
	}
	if !safeVersion(parsed.version) {
		return Prepared{}, fmt.Errorf("unsafe version %q", parsed.version)
	}
	if err := requirePreparedReleaseRoots(parsed, true); err != nil {
		return Prepared{}, err
	}
	linksBefore, err := runtime.inspectRuntimeLinks(parsed.root)
	if err != nil {
		return Prepared{}, err
	}
	// The only release-selection decision for a plain update: discovery never
	// selects a release older than the active one. Equal versions keep the
	// ordinary verified same-release inspection.
	if installed, newer := installedVersionNewerThan(
		releaseLinksFromRuntimeSnapshot(linksBefore).Active, parsed.version,
	); discovered && newer {
		return runtime.prepareInstalledNewer(parsed, linksBefore, installed, originalProtected, originalErr)
	}
	parsed.expectedLinks = &linksBefore
	rootBefore, err := os.Lstat(parsed.root)
	if err != nil {
		return Prepared{}, err
	}
	releasesBefore, err := os.Lstat(filepath.Join(parsed.root, "releases"))
	if err != nil {
		return Prepared{}, err
	}
	if bootstrapDraft != "" {
		if err := adoptBootstrapDraft(true); err != nil {
			return Prepared{}, err
		}
	} else {
		draftRoot, err = os.MkdirTemp(filepath.Dir(parsed.root), releaseDraftPrefix)
		if err != nil {
			return Prepared{}, err
		}
		if err := os.Chmod(draftRoot, 0o700); err != nil {
			return Prepared{}, err
		}
		draftOptions := parsed
		draftOptions.root = draftRoot
		candidate, _, err := runtime.publishCandidate(ctx, draftOptions)
		if err != nil {
			return Prepared{}, err
		}
		verified, err = runtime.verifyPublishedCandidate(ctx, candidate, draftRoot, nil)
		if err != nil {
			return Prepared{}, fmt.Errorf("published runtime is not verified: %w", err)
		}
	}
	candidate := verified.candidate
	if verified.version != parsed.version {
		return Prepared{}, errors.New("published runtime version does not match the requested release")
	}
	if !strings.HasPrefix(string(candidate.release), verified.version+"-") {
		return Prepared{}, errors.New("published release name does not match the verified engine version")
	}
	if walkable {
		path, err := runtime.updatePath(ctx, parsed, verified)
		if err != nil {
			return Prepared{}, err
		}
		if path = updatePathSelection(path, newerRelease != nil, replaced); path != nil {
			if parsed.offline {
				if err := offlineUpdatePathRefusals(parsed.cache, path, replaced.target); err != nil {
					return Prepared{}, err
				}
			}
			// The first hop is an ordinary update; its own launcher continues.
			if err := closeDraft(); err != nil {
				return Prepared{}, err
			}
			verified, draftRoot = nil, ""
			runtime.progress(parsed, "Update path: %s; updating to v%s first", releasetransition.RenderUpdatePath(path), path[1])
			return runtime.prepareTransition(ctx, withVersion(arguments, path[1]), configHome, yard, rerun, path)
		}
	}
	canonicalCandidate := publishedCandidate{release: candidate.release, root: filepath.Join(parsed.root, "releases", string(candidate.release))}
	retainedTarget := linksBefore.previous.target == "releases/"+string(candidate.release)
	canonicalPresent := false
	inspectionCandidate := verified
	if _, err := os.Lstat(canonicalCandidate.root); err == nil {
		canonicalPresent = true
		existing, err := runtime.verifyPublishedCandidate(ctx, canonicalCandidate, parsed.root, &verified.manifestDigest)
		if err != nil {
			if retainedTarget && ctx.Err() == nil {
				return runtime.inspectionFailure(parsed, staleRetainedSelection(parsed.root, candidate.release))
			}
			return Prepared{}, fmt.Errorf("existing release differs from candidate: %w", err)
		}
		matching := existing.version == verified.version && existing.registryDigest == verified.registryDigest
		defer existing.Close()
		if !matching {
			return Prepared{}, errors.New("existing release differs from candidate")
		}
		// A completed journal may already pin this release. Inspect that same
		// immutable directory, rather than a second inode with identical bytes.
		inspectionCandidate = existing
	} else if !errors.Is(err, os.ErrNotExist) {
		return Prepared{}, err
	} else if retainedTarget {
		return runtime.inspectionFailure(parsed, staleRetainedSelection(parsed.root, candidate.release))
	}
	request := releasetransition.ProcessRequest{
		SchemaVersion: releasetransition.ProcessProtocolSchemaV1,
		Mode:          releasetransition.ProcessInspect,
		RuntimeRoot:   parsed.root, ConfigHome: configHome, Yard: yard,
		Target: candidate.release, Direction: releasetransition.DirectionActivateTarget,
		ArtifactDigest:      verified.manifestDigest,
		InheritedSettingIDs: slices.Clone(inheritedSettingIDs),
		SourceIngress:       sourceIngress, Replacement: newerRelease,
	}
	parsed.selection, err = runtime.captureTransitionSelection(ctx, inspectionCandidate, request, linksBefore, !canonicalPresent)
	if err != nil {
		return runtime.inspectionFailure(parsed, err)
	}
	if bootstrapDraft != "" && canonicalPresent && unapprovedBootstrapPublication(parsed.selection) {
		parsed.selection.refusal = "the candidate is already published without a matching authorized transition and its migration registry differs from the active release's registry"
		parsed.selection.retry = "keep the current release active and rerun bootstrap with a different verified forward release"
	}
	ctx = selectionContext(ctx, parsed.selection)
	runtime.progress(parsed, "Checking update requirements...")
	prepared, err := runtime.prepareVerifiedCandidateTransition(ctx, parsed, inspectionCandidate, request)
	if err == nil && completedAdmission != nil {
		if request.Target == completedAdmission.Metadata.Journal.Goal.Target {
			// Same-target convergence belongs to the exact sealed original owner and
			// stays refused; the refusal reports that owner's inspection, which names
			// the blocker.
			if originalErr != nil {
				return runtime.inspectionFailure(parsed, originalErr)
			}
			if originalProtected != nil && originalProtected.inspection.Outcome != nil {
				return runtime.inspectionFailure(parsed, publicReleaseInspectionError{
					cause:   errors.New("same-target convergence must use the exact sealed original owner"),
					outcome: *originalProtected.inspection.Outcome,
				})
			}
			return Prepared{}, errors.New("same-target convergence must use the exact sealed original owner")
		}
		// The candidate's ordinary plan must bind this exact proof inside its
		// existing release lock. An older candidate without that observation
		// remains unsupported for this NEW admission path.
		response, inspectErr := runtime.invokeVerifiedCandidateTransition(ctx, inspectionCandidate, request, "")
		if errors.Is(inspectErr, domain.ErrPlanStale) {
			return runtime.inspectionFailure(parsed, inspectErr)
		}
		if inspectErr != nil || response.Inspection == nil || response.Inspection.Resume != nil || !slices.ContainsFunc(response.Inspection.Decisions, func(decision releasetransition.RedactedDecision) bool {
			return decision.Resource == "transition.source-metadata" && decision.Decision == releasetransition.DecisionPreserve && decision.Result == completedAdmission.Binding
		}) {
			return Prepared{}, errors.New("candidate does not bind supported completed history to a new ordinary plan; stage a compatible candidate supporting protected metadata admission")
		}
	}
	if err == nil {
		if parsed.check {
			return prepared, nil
		}
		originalRun := prepared.run
		publication := domain.OperationStep{ID: "release.publish", Target: filepath.Join(parsed.root, "releases", string(candidate.release)), Observed: "verified private release draft", Desired: "publish the exact verified candidate", Decision: domain.StepApply, Preconditions: []string{"native inspected plan and runtime directory identities remain unchanged"}, Verify: "reverify published manifest, registry and engine", Consequence: "publish immutable release " + string(candidate.release)}
		if canonicalPresent {
			publication.Observed = "exact verified candidate already published"
			publication.Decision = domain.StepSkip
		} else {
			prepared.Consequences = append([]string{publication.Consequence}, prepared.Consequences...)
		}
		for index := range prepared.Steps {
			prepared.Steps[index].DependsOn = append(prepared.Steps[index].DependsOn, publication.ID)
		}
		prepared.Steps = append([]domain.OperationStep{publication}, prepared.Steps...)
		prepared.run = func(ctx context.Context) error {
			ctx = selectionContext(ctx, parsed.selection)
			if err := requirePreparedReleaseRoots(parsed, false); err != nil {
				return err
			}
			if parsed.expectedLinks != nil {
				links, err := runtime.inspectRuntimeLinks(parsed.root)
				if err != nil || links != *parsed.expectedLinks {
					if parsed.selection != nil {
						return staleRetainedSelection(request.RuntimeRoot, request.Target)
					}
					return fmt.Errorf("%w: runtime links changed after inspection", domain.ErrPlanStale)
				}
			}
			fresh := verified
			if canonicalPresent {
				fd, err := openApprovedReleaseDirectory(parsed.root, rootBefore, releasesBefore)
				if err != nil {
					return err
				}
				if err := unix.Close(fd); err != nil {
					return err
				}
				fresh, err = runtime.verifyPublishedCandidate(ctx, canonicalCandidate, parsed.root, &verified.manifestDigest)
				if err != nil {
					if ctx.Err() == nil {
						return staleRetainedSelection(request.RuntimeRoot, request.Target)
					}
					return err
				}
				defer fresh.Close()
			}
			if err := runtime.inspectRollbackCompatibility(ctx, fresh, request, parsed.selection); err != nil {
				return err
			}
			rechecked, err := runtime.invokeVerifiedCandidateTransition(ctx, fresh, request, "")
			if err != nil {
				return err
			}
			if rechecked.Inspection == nil || rechecked.Outcome != nil || rechecked.Inspection.Plan != prepared.nativePlan {
				return fmt.Errorf("%w: release inspection changed before publication", domain.ErrPlanStale)
			}
			canonical := filepath.Join(parsed.root, "releases", string(candidate.release))
			if !canonicalPresent {
				if err := publishApprovedDraft(verified, parsed.root, rootBefore, releasesBefore); err != nil {
					if !errors.Is(err, unix.EEXIST) {
						return fmt.Errorf("publish approved release: %w", err)
					}
					return staleRetainedSelection(request.RuntimeRoot, request.Target)
				}
				if runtime.relocatedCandidates == nil {
					runtime.relocatedCandidates = map[string]string{}
				}
				runtime.relocatedCandidates[candidate.root] = canonical
			}
			return originalRun(ctx)
		}
		retainDraft(&prepared)
		return prepared, nil
	}
	verifiedPreparation := Prepared{
		TargetRelease: string(candidate.release), TargetVersion: verified.version,
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Prepared{}, verifiedPreparationError{cause: err, prepared: verifiedPreparation}
	}
	var public publicReleaseInspectionError
	if errors.As(err, &public) {
		if parsed.check {
			return runtime.preparePublicInspectionOutcome(parsed, public.outcome, public.cause), nil
		}
		return Prepared{}, verifiedPreparationError{
			cause: public.publicError(), prepared: verifiedPreparation,
		}
	}
	outcome := observedPublicReleaseOutcome(
		parsed.root, request.Target, nil,
		releasetransition.CodeDependencyUnavailable,
		"the verified candidate cannot provide a valid release transition inspection",
		"install a compatible release, then run yard update --check",
	)
	if parsed.check {
		return runtime.preparePublicInspectionOutcome(parsed, outcome), nil
	}
	return Prepared{}, verifiedPreparationError{
		cause: transitionOutcomeError(outcome), prepared: verifiedPreparation,
	}
}

// negotiatedRecoveryRelease names published owners whose unfinished journals
// keep their own exact recovery contracts.
func negotiatedRecoveryRelease(target releasetransition.ReleaseID) bool {
	version, err := releasetransition.ReleaseIDVersion(target)
	if err != nil {
		return false
	}
	switch version.String() {
	case "0.11.1", "0.17.3", "0.21.0":
		return true
	}
	return false
}

// newerReleaseAfterInspectionError lets a newer release take over from an owner
// that cannot inspect its own journal. Historical compatibility still never
// adopts experimental owner metadata.
func newerReleaseAfterInspectionError(
	parsed options,
	configHome string,
	inspection error,
) *releasetransition.JournalReplacement {
	var experimental unsupportedReleaseOwnerError
	if errors.As(inspection, &experimental) {
		return nil
	}
	return newerReleaseReplacement(parsed, configHome)
}

// newerReleaseReplacement reads the journal directly, because its pinned owner
// may be the broken release. The candidate engine decides whether it qualifies.
func newerReleaseReplacement(parsed options, configHome string) *releasetransition.JournalReplacement {
	if !parsed.versionExplicit || parsed.rollback || parsed.force ||
		(parsed.tag != "" && parsed.tag != "v"+parsed.version) {
		return nil
	}
	requested, err := semver.Parse(parsed.version)
	if err != nil {
		return nil
	}
	journal, snapshot, ok := replaceableJournal(configHome, requested)
	if !ok {
		return nil
	}
	return &releasetransition.JournalReplacement{
		Transaction: journal.Transaction, Fingerprint: snapshot.Fingerprint,
		Reason: releasetransition.JournalReplacementNewerRelease,
	}
}

func (runtime *Runtime) verifiedStandaloneCandidateRoot(
	ctx context.Context,
	runtimeRoot string,
) (*verifiedPublishedCandidate, bool) {
	if runtime.config.RepositoryRoot == "" {
		return nil, false
	}
	repositoryRoot, err := filepath.EvalSymlinks(runtime.config.RepositoryRoot)
	if err != nil || !filepath.IsAbs(repositoryRoot) {
		return nil, false
	}
	releaseID := releasetransition.ReleaseID(filepath.Base(repositoryRoot))
	if repositoryRoot != filepath.Join(runtimeRoot, "releases", string(releaseID)) {
		return nil, false
	}
	candidate := publishedCandidate{release: releaseID, root: repositoryRoot}
	verified, err := runtime.verifyPublishedCandidate(ctx, candidate, runtimeRoot, nil)
	if err != nil {
		return nil, false
	}
	if verified.registryDigest == "" {
		verified.Close()
		return nil, false
	}
	version, err := semver.Parse(verified.version)
	if err != nil || version.String() != verified.version ||
		!version.GT(semver.MustParse("0.11.1")) {
		verified.Close()
		return nil, false
	}
	return verified, true
}

func (runtime *Runtime) setV0111StandaloneRetry(
	ctx context.Context,
	runtimeRoot string,
	protected *protectedTransitionInspection,
) {
	if !isV0111ScopeBlocker(protected) {
		return
	}
	retry := "install a verified standalone release newer than v0.11.1, then run it with --offline and its exact --version"
	if candidate, available := runtime.verifiedStandaloneCandidateRoot(ctx, runtimeRoot); available {
		candidate.Close()
		retry = "run the verified standalone release with --offline and its exact --version"
	}
	protected.inspection.Blockers[0].Retry = retry
	protected.inspection.Outcome.Retry = retry
}

func isV0111ScopeBlocker(protected *protectedTransitionInspection) bool {
	return protected != nil && protected.target.version == "0.11.1" &&
		protected.journal.Checkpoint == releasetransition.JournalReconciling &&
		protected.journal.SourceIngress == nil &&
		protected.journal.Goal.Direction == releasetransition.DirectionActivateTarget &&
		protected.inspection.Resume != nil &&
		*protected.inspection.Resume == protected.journal.Transaction &&
		protected.inspection.Outcome != nil &&
		protected.inspection.Outcome.Status == releasetransition.StatusOperatorActionRequired &&
		protected.inspection.Outcome.Code == releasetransition.CodePlanStale &&
		len(protected.inspection.Blockers) == 1 &&
		protected.inspection.Blockers[0].Code == releasetransition.CodePlanStale &&
		protected.inspection.Blockers[0].Resource == "transition.observation-scope"
}

func sourceIngressRequestFromEnvironment(
	environment map[string]string,
) (*releasetransition.SourceIngressRequest, error) {
	roles := []struct {
		name string
		set  func(*releasetransition.SourceIngressRequest, string)
	}{
		{"SUBYARD_SOURCE_INGRESS_V1_ROOT", func(value *releasetransition.SourceIngressRequest, path string) { value.SourceRoot = path }},
		{"SUBYARD_SOURCE_INGRESS_V1_DATA", func(value *releasetransition.SourceIngressRequest, path string) { value.DataHome = path }},
		{"SUBYARD_SOURCE_INGRESS_V1_BIN", func(value *releasetransition.SourceIngressRequest, path string) { value.BinDir = path }},
		{"SUBYARD_SOURCE_INGRESS_V1_RC", func(value *releasetransition.SourceIngressRequest, path string) { value.RC = path }},
		{"SUBYARD_SOURCE_INGRESS_V1_LOGIN_RC", func(value *releasetransition.SourceIngressRequest, path string) { value.LoginRC = path }},
	}
	request := &releasetransition.SourceIngressRequest{
		SchemaVersion: releasetransition.SourceIngressRequestSchemaV1,
		Kind:          releasetransition.SourceIngressPreGoV1,
	}
	present := 0
	for _, role := range roles {
		if path := environment[role.name]; path != "" {
			role.set(request, path)
			present++
		}
	}
	if present == 0 {
		return nil, nil
	}
	if present != len(roles) {
		return nil, errors.New("source ingress environment is incomplete")
	}
	if err := request.Validate(); err != nil {
		return nil, fmt.Errorf("source ingress environment is invalid: %w", err)
	}
	return request, nil
}

func (runtime *Runtime) prepareProtectedTransition(
	ctx context.Context,
	parsed options,
	protected *protectedTransitionInspection,
) (Prepared, error) {
	exactTag := "v" + protected.target.version
	if parsed.rollback || parsed.force ||
		(parsed.version != "" && parsed.version != protected.target.version) ||
		(parsed.tag != "" && parsed.tag != exactTag) {
		retry := "restore the verified journal-selected release before retrying"
		if protected.inspection.Outcome != nil && protected.inspection.Outcome.Retry != "" {
			// Same-release recovery is yard migrate; a cross-release or
			// specific owner step stays as the owner named it.
			retry = CurrentReleaseRetry(*protected.inspection.Outcome)
		}
		return Prepared{}, fmt.Errorf(
			"an unfinished or unsafe release transition permits only exact target %s; next: %s",
			protected.target.candidate.release, retry,
		)
	}
	prepared, err := runtime.prepareInspectedCandidateTransitionWithRecovery(
		ctx, parsed, protected.owner, protected.target,
		protected.request, protected.inspection,
		protected.activationReconciliationOwned, protected.recoveryRequest, protected.journal.Releases.From,
	)
	if err == nil && !parsed.check {
		prepared.RepairCurrent = protected.inspection.Outcome.Active == protected.request.Target &&
			protected.inspection.Outcome.Status != releasetransition.StatusReady
	}
	return prepared, err
}

func (runtime *Runtime) prepareRetainedTransition(
	ctx context.Context,
	parsed options,
	configHome string,
	yard string,
	inheritedSettingIDs []string,
) (Prepared, error) {
	if err := requirePreparedReleaseRoots(parsed, false); err != nil {
		return Prepared{}, err
	}
	links, err := runtime.inspectRuntimeLinks(parsed.root)
	observed := releaseLinksFromRuntimeSnapshot(links)
	if err != nil {
		return Prepared{}, transitionOutcomeError(publicReleaseOutcome(
			observed, "unknown", nil,
			releasetransition.CodeRollbackIncompatible,
			"the runtime links do not provide a safe rollback horizon",
			"restore valid runtime links, then run yard update --rollback",
		))
	}
	if !links.current.present {
		return Prepared{}, transitionOutcomeError(publicReleaseOutcome(
			observed, "unknown", nil, releasetransition.CodeRollbackIncompatible,
			"the active release is unavailable for rollback",
			"restore the active release, then run yard update --rollback",
		))
	}
	if !links.previous.present {
		return Prepared{}, transitionOutcomeError(publicReleaseOutcome(
			observed, "unknown", nil, releasetransition.CodeRollbackExpired,
			"the retained previous release is no longer available for rollback",
			"install a new release to establish a fresh rollback horizon",
		))
	}
	release := releasetransition.ReleaseID(strings.TrimPrefix(links.previous.target, "releases/"))
	for _, state := range []runtimeLinkState{links.current, links.previous} {
		if err := validateRuntimeEngine(parsed.root, state); err != nil {
			return Prepared{}, transitionOutcomeError(publicReleaseOutcome(
				observed, release, nil, releasetransition.CodeRollbackIncompatible,
				"the retained rollback horizon is not executable",
				"restore a compatible retained release, then run yard update --rollback",
			))
		}
	}
	candidate := publishedCandidate{
		release: release,
		root:    filepath.Join(parsed.root, links.previous.target),
	}
	verified, err := runtime.verifyPublishedCandidate(ctx, candidate, parsed.root, nil)
	if err != nil {
		return Prepared{}, transitionOutcomeError(publicReleaseOutcome(
			observed, release, nil, releasetransition.CodeRollbackIncompatible,
			"the retained release is not verified for rollback",
			"restore a compatible retained release, then run yard update --rollback",
		))
	}
	defer verified.Close()
	if version, err := semver.Parse(verified.version); err == nil && version.LT(semver.MustParse(UpdateAnchorVersion)) {
		return Prepared{}, transitionOutcomeError(publicReleaseOutcome(
			observed, release, nil, releasetransition.CodeRollbackIncompatible,
			fmt.Sprintf("rollback target v%s is below the supported v%s boundary", verified.version, UpdateAnchorVersion),
			"keep the current release active and retain a verified release at v"+UpdateAnchorVersion+" or newer for rollback",
		))
	}
	verifiedPreparation := func(cause error) error {
		return verifiedPreparationError{cause: cause, prepared: Prepared{
			TargetRelease: string(verified.candidate.release), TargetVersion: verified.version,
		}}
	}
	parsed.expectedLinks = &links
	if err := sourceVersionError(verified.version); err != nil {
		return Prepared{}, err
	}
	request := releasetransition.ProcessRequest{
		SchemaVersion: releasetransition.ProcessProtocolSchemaV1,
		Mode:          releasetransition.ProcessInspect,
		RuntimeRoot:   parsed.root, ConfigHome: configHome, Yard: yard,
		Target: release, Direction: releasetransition.DirectionActivatePrevious,
		ArtifactDigest:      verified.manifestDigest,
		InheritedSettingIDs: slices.Clone(inheritedSettingIDs),
	}
	parsed.selection, err = runtime.captureReleaseSelection(ctx, verified, request, links)
	if err != nil {
		return Prepared{}, verifiedPreparation(err)
	}
	ctx = selectionContext(ctx, parsed.selection)
	// Owners the active release still has to prepare are not a refusal here;
	// once every other admission passes, they are the whole plan.
	pending, compatErr := runtime.rollbackCompatibility(ctx, verified, request, parsed.selection, true)
	var compatRefusal publicReleaseInspectionError
	if compatErr != nil && !errors.As(compatErr, &compatRefusal) {
		return Prepared{}, verifiedPreparation(compatErr)
	}
	refused := func(err error, outcome releasetransition.Outcome) (Prepared, error) {
		if parsed.check {
			return runtime.preparePublicInspectionOutcome(parsed, outcome, err), nil
		}
		return Prepared{}, verifiedPreparation(err)
	}
	if compatErr != nil && compatRefusal.outcome.Code == releasetransition.CodePlanStale {
		return refused(compatErr, compatRefusal.outcome)
	}
	activeRoot := filepath.Join(parsed.root, links.current.target)
	// Absence of the optional query advertises no profile owners. Identical
	// public core payloads retain their existing historical compatibility path.
	targetOwners := map[string]bool{}
	applicable, err := retainedRuntimeApplicable(activeRoot)
	if err != nil {
		return Prepared{}, verifiedPreparation(domain.CollectOrderedRefusals(compatErr, err))
	}
	if applicable && verified.registryDigest != "" {
		capabilities, capabilityErr := runtime.invokeVerifiedRecoveryTransition(ctx, verified, parsed.root, releasetransition.RecoveryProcessRequest{SchemaVersion: releasetransition.ProcessRecoverySchemaV2, Mode: releasetransition.RecoveryProcessRuntimeCapabilities}, "")
		if capabilityErr == nil {
			for _, id := range capabilities.ActivationOwners {
				targetOwners[id] = true
			}
		} else if errors.Is(capabilityErr, domain.ErrPlanStale) || errors.Is(capabilityErr, context.Canceled) || errors.Is(capabilityErr, context.DeadlineExceeded) {
			return Prepared{}, verifiedPreparation(capabilityErr)
		}
	}
	// A failed optional query grants no activation owners. The historical path
	// still requires the independent runtime binding below AND a successful
	// ordinary V1 inspection before returning a plan. Neither an exit status nor
	// a version claim proves compatibility; execution rechecks both proofs.
	// Both admissions are independent; a refusal reports both.
	runtimeBinding, bindingErr := runtime.retainedRuntimeBinding(ctx, activeRoot, candidate.root, configHome, targetOwners)
	if compatErr != nil && bindingErr != nil {
		joined := joinReleaseRefusals(compatRefusal, retainedBindingMessage, bindingErr)
		return refused(joined, joined.outcome)
	}
	if compatErr != nil {
		return refused(compatErr, compatRefusal.outcome)
	}
	if bindingErr != nil {
		return Prepared{}, verifiedPreparation(retainedBindingRefusal(observed, release, bindingErr))
	}
	if pending != nil {
		prepared, err := runtime.prepareRollbackPreparation(parsed, request, verified, *pending, runtimeBinding)
		if refusal := (publicReleaseInspectionError{}); errors.As(err, &refusal) {
			return refused(err, refusal.outcome)
		}
		return prepared, err
	}
	prepared, err := runtime.inspectVerifiedTransition(ctx, parsed, verified, verified, request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Prepared{}, verifiedPreparation(err)
		}
		var boundaries []releasetransition.RollbackBoundary
		if parsed.selection != nil {
			boundaries = parsed.selection.agentCleanup
		}
		return Prepared{}, verifiedPreparation(retainedInspectionRefusal(err, observed, release, boundaries))
	}
	return runtime.guardRetainedRuntimeInputs(prepared, runtimeBinding, activeRoot, candidate.root, configHome, targetOwners), nil
}

func retainedInspectionRefusal(err error, observed releasetransition.ReleaseLinks, target releasetransition.ReleaseID, boundaries []releasetransition.RollbackBoundary) error {
	const fallback = "the retained release cannot provide a safe rollback plan"
	const fallbackRetry = "restore a compatible retained release, then run yard update --rollback"
	outcome := publicReleaseOutcome(observed, target, nil, releasetransition.CodeRollbackIncompatible, fallback, fallbackRetry)
	var refusal publicReleaseInspectionError
	var message, retry string
	keepOutcome := false
	hasPublicRefusal := errors.As(err, &refusal)
	if hasPublicRefusal && refusal.outcome.Status == releasetransition.StatusOperatorActionRequired {
		// The public fields have passed wire validation or come from a local guard.
		message, retry = cleanRollbackDiagnostic(refusal.outcome.Message), cleanRollbackDiagnostic(refusal.outcome.Retry)
		keepOutcome = message != "" && (refusal.outcome.Code == releasetransition.CodeRollbackIncompatible || refusal.outcome.Code == releasetransition.CodePlanStale)
		if keepOutcome {
			outcome = refusal.outcome
		}
	}
	outcome.Message, outcome.Retry = fallback, fallbackRetry
	var boundary error
	if message != "" {
		outcome.Message = message
		if retry != "" {
			outcome.Retry = retry
		}
	}
	stale := errors.Is(err, domain.ErrPlanStale)
	if len(boundaries) != 0 && !stale && refusal.outcome.Code != releasetransition.CodePlanStale {
		limitations, recovery := boundaryInspectionRefusal(boundaries)
		if message == "" {
			outcome.Message += "; " + limitations
			outcome.Retry = recovery
		} else {
			boundary = fmt.Errorf("%s; next: %s", limitations, recovery)
		}
	}
	cause := transitionOutcomeError(outcome)
	if outcome.Code == releasetransition.CodePlanStale && stale {
		cause = fmt.Errorf("%w: %w", domain.ErrPlanStale, cause)
	}
	cause = domain.CollectOrderedRefusals(cause, boundary, retainedInspectionBlockers(refusal.blockers))
	if hasPublicRefusal || stale {
		cause = retainedInspectionCause{error: cause, original: err}
	}
	if keepOutcome {
		return publicReleaseInspectionError{cause: cause, outcome: outcome}
	}
	return cause
}

// retainedInspectionCause keeps the original error chain behind the cleaned rendering.
type retainedInspectionCause struct {
	error
	original error
}

func (failure retainedInspectionCause) Unwrap() []error {
	return []error{failure.error, failure.original}
}

func cleanRollbackDiagnostic(text string) string {
	return strings.TrimSpace(rpc.BoundText(text, rpc.MaxRefusalText))
}

func retainedInspectionBlockers(blockers []releasetransition.Blocker) error {
	if len(blockers) <= 1 {
		return nil
	}
	// The first blocker is already in the validated outcome. Keep that
	// outcome first and report the remaining independent blockers.
	var details []error
	for _, blocker := range blockers[1:] {
		message, retry := cleanRollbackDiagnostic(blocker.Message), cleanRollbackDiagnostic(blocker.Retry)
		label := string(blocker.Code)
		if blocker.Resource != "" {
			label = fmt.Sprintf("%s (%s)", blocker.Resource, blocker.Code)
		}
		details = append(details, fmt.Errorf("%s: %s; next: %s", label, message, retry))
	}
	return domain.CollectRefusals(details...)
}

type candidateVerification struct {
	candidate      publishedCandidate
	digest         releasetransition.Fingerprint
	version        string
	registryDigest releasetransition.Fingerprint
}

// VerifyRollbackTarget derives internal compatibility facts from the exact sealed
// artifact. V1 requests and V2 journals bind that artifact digest without adding
// fields their retained readers cannot understand. The parsed sealed registry
// is returned separately. It is nil for a registryless target or one this
// engine cannot parse; the engine then admits only identical sealed bytes.
func VerifyRollbackTarget(ctx context.Context, runtimeRoot string, target releasetransition.ReleaseID,
	artifactDigest releasetransition.Fingerprint,
) (*releasetransition.RollbackTarget, *releasetransition.RegistryV2, error) {
	runtime := New(Config{})
	verified, err := runtime.verifyPublishedCandidate(ctx, publishedCandidate{
		release: target, root: filepath.Join(runtimeRoot, "releases", string(target)),
	}, runtimeRoot, &artifactDigest)
	if err != nil {
		return nil, nil, fmt.Errorf("verify rollback target: %w", err)
	}
	defer verified.Close()
	if !strings.HasPrefix(string(target), verified.version+"-") {
		return nil, nil, errors.New("rollback target identity does not match its sealed version")
	}
	facts := &releasetransition.RollbackTarget{Version: verified.version, RegistryDigest: verified.registryDigest}
	_, facts.RegistryFeatures, err = verifiedRollbackReader(verified)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", rollbackDeclarationRefusal, err)
	}
	if err := facts.Validate(); err != nil {
		return nil, nil, err
	}
	if verified.registryDigest == "" {
		return facts, nil, nil
	}
	registry, _, err := readVerifiedTransitionRegistry(verified)
	if err != nil {
		return facts, nil, nil
	}
	return facts, &registry, nil
}

// VerifyMigrationCheckpointReader derives the source capability from its exact
// sealed artifact. Presence in the current engine cannot prove an older source
// will safely read the checkpoint when retained for rollback.
func VerifyMigrationCheckpointReader(ctx context.Context, runtimeRoot string, source releasetransition.ReleaseID) (bool, error) {
	runtime := New(Config{})
	verified, err := runtime.verifyPublishedCandidate(ctx, publishedCandidate{
		release: source, root: filepath.Join(runtimeRoot, "releases", string(source)),
	}, runtimeRoot, nil)
	if err != nil {
		return false, fmt.Errorf("verify checkpoint source owner: %w", err)
	}
	defer verified.Close()
	return verifiedMigrationCheckpointReader(verified)
}

func verifiedMigrationCheckpointReader(verified *verifiedPublishedCandidate) (bool, error) {
	file, err := openCandidateFile(int(verified.root.Fd()), "config/release-checkpoint.json")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, releasetransition.MaxMigrationCheckpointCapabilityBytes+1))
	if err != nil {
		return false, err
	}
	if sha256.Sum256(payload) != verified.checkpointDigest || !bytes.Equal(payload, verified.checkpointRaw) {
		return false, errors.New("source checkpoint capability does not match its verified manifest")
	}
	if err := releasetransition.ValidateMigrationCheckpointCapability(payload); err != nil {
		return false, err
	}
	return true, nil
}

func (runtime *Runtime) prepareVerifiedCandidateTransition(
	ctx context.Context,
	parsed options,
	verified *verifiedPublishedCandidate,
	request releasetransition.ProcessRequest,
) (Prepared, error) {
	return runtime.prepareVerifiedTransition(ctx, parsed, verified, verified, request)
}

func (runtime *Runtime) prepareVerifiedReplacementTransition(
	ctx context.Context,
	parsed options,
	verified *verifiedPublishedCandidate,
	request releasetransition.ProcessRequest,
) (Prepared, error) {
	links, err := runtime.inspectRuntimeLinks(request.RuntimeRoot)
	if err != nil {
		return Prepared{}, err
	}
	parsed.expectedLinks = &links
	parsed.selection, err = runtime.captureReleaseSelection(ctx, verified, request, links)
	if err != nil {
		return Prepared{}, err
	}
	return runtime.prepareVerifiedTransition(ctx, parsed, verified, verified, request)
}

func (runtime *Runtime) prepareVerifiedTransition(
	ctx context.Context,
	parsed options,
	owner *verifiedPublishedCandidate,
	target *verifiedPublishedCandidate,
	request releasetransition.ProcessRequest,
) (Prepared, error) {
	if err := runtime.inspectRollbackCompatibility(ctx, target, request, parsed.selection); err != nil {
		return Prepared{}, err
	}
	return runtime.inspectVerifiedTransition(ctx, parsed, owner, target, request)
}

func (runtime *Runtime) inspectVerifiedTransition(
	ctx context.Context,
	parsed options,
	owner *verifiedPublishedCandidate,
	target *verifiedPublishedCandidate,
	request releasetransition.ProcessRequest,
) (Prepared, error) {
	ctx = selectionContext(ctx, parsed.selection)
	response, err := runtime.invokeVerifiedCandidateTransition(ctx, owner, request, "")
	if err != nil {
		return Prepared{}, err
	}
	if response.Outcome != nil {
		if response.Inspection != nil {
			return Prepared{}, errors.New("candidate returned an invalid release inspection")
		}
		goal := releasetransition.Goal{Target: request.Target, Direction: request.Direction}
		if err := releasetransition.ValidateProcessOutcome(goal, *response.Outcome); err != nil {
			return Prepared{}, fmt.Errorf("candidate returned an inconsistent release outcome: %w", err)
		}
		if parsed.check {
			return runtime.preparePublicInspectionOutcome(parsed, *response.Outcome), nil
		}
		return Prepared{}, publicReleaseInspectionError{
			cause: transitionOutcomeError(*response.Outcome), outcome: *response.Outcome,
		}
	}
	if response.Inspection == nil {
		return Prepared{}, errors.New("candidate returned an invalid release inspection")
	}
	goal := releasetransition.Goal{Target: request.Target, Direction: request.Direction}
	if err := releasetransition.ValidateProcessInspection(goal, *response.Inspection); err != nil {
		return Prepared{}, fmt.Errorf("candidate returned an inconsistent release inspection: %w", err)
	}
	if outcome, err := runtime.inspectRollbackSourceActivation(ctx, owner, target, request, *response.Inspection); err != nil {
		return Prepared{}, err
	} else if outcome != nil {
		if parsed.check {
			return runtime.preparePublicInspectionOutcome(parsed, *outcome), nil
		}
		return Prepared{}, publicReleaseInspectionError{cause: transitionOutcomeError(*outcome), outcome: *outcome}
	}
	return runtime.prepareInspectedCandidateTransition(
		ctx, parsed,
		candidateVerification{
			candidate: owner.candidate, digest: owner.manifestDigest, version: owner.version,
			registryDigest: owner.registryDigest,
		},
		candidateVerification{
			candidate: target.candidate, digest: target.manifestDigest, version: target.version,
			registryDigest: target.registryDigest,
		},
		request, *response.Inspection,
		response.ActivationReconciliationOwned,
	)
}

func (runtime *Runtime) prepareInspectedCandidateTransition(
	ctx context.Context,
	parsed options,
	owner candidateVerification,
	target candidateVerification,
	request releasetransition.ProcessRequest,
	inspection releasetransition.Inspection,
	activationReconciliationOwned bool,
) (Prepared, error) {
	return runtime.prepareInspectedCandidateTransitionWithRecovery(
		ctx, parsed, owner, target, request, inspection, activationReconciliationOwned, nil, "",
	)
}

func (runtime *Runtime) prepareInspectedCandidateTransitionWithRecovery(
	ctx context.Context,
	parsed options,
	owner candidateVerification,
	target candidateVerification,
	request releasetransition.ProcessRequest,
	inspection releasetransition.Inspection,
	activationReconciliationOwned bool,
	recoveryRequest *releasetransition.RecoveryProcessRequest,
	cleanupSource releasetransition.ReleaseID,
) (prepared Prepared, err error) {
	if recoveryRequest != nil {
		requestCopy := *recoveryRequest
		requestCopy.InheritedSettingIDs = slices.Clone(requestCopy.InheritedSettingIDs)
		if requestCopy.Recovery != nil {
			replacement := *requestCopy.Recovery
			requestCopy.Recovery = &replacement
		}
		recoveryRequest = &requestCopy
	}
	var cleanup []releasetransition.RollbackBoundary
	var cleanupWarning string
	if parsed.selection != nil {
		cleanup = slices.Clone(parsed.selection.agentCleanup)
	} else if !parsed.check && cleanupSource != "" && cleanupSource != target.candidate.release {
		var cleanupErr error
		cleanup, cleanupErr = runtime.protectedAgentCleanup(ctx, request.RuntimeRoot, cleanupSource, target)
		if cleanupErr != nil {
			cleanup = nil
			cleanupWarning = fmt.Sprintf("Warning: cleanup notices could not be read for release %s; recovery proceeds.", cleanupSource)
		}
	}
	defer func() {
		if err == nil && !parsed.check {
			prepared.nativePlan = inspection.Plan
			prepared.Steps = releaseOperationSteps(request, inspection)
			prepared.Consequences = append(prepared.Consequences, domain.OperationStepConsequences(prepared.Steps)...)
			prepared.AgentCleanup = cleanup
			prepared.AgentCleanupWarning = cleanupWarning
			prepared.Consequences = append(prepared.Consequences, prepared.AgentCleanupConsequences()...)
			prepared.Binding = releaseOperationBinding(request, inspection, owner, target, parsed.expectedLinks)
			prepared.Binding = activationRecoveryOperationBinding(prepared.Binding, recoveryRequest)
		}
	}()
	goal := releasetransition.Goal{Target: request.Target, Direction: request.Direction}
	if err := releasetransition.ValidateProcessInspection(goal, inspection); err != nil {
		return Prepared{}, fmt.Errorf("candidate returned an inconsistent release inspection: %w", err)
	}
	if parsed.check {
		return Prepared{
			Action: "update.check", Changed: false, Consequences: nil,
			ActiveLauncher: filepath.Join(parsed.root, "current", "bin", "yard"),
			run: func(context.Context) error {
				return runtime.writeInspection(parsed, struct {
					releasetransition.Inspection
					Configuration []config.ConfigurationState `json:"configuration,omitempty"`
				}{inspection, runtime.configurationState()})
			},
		}, nil
	}
	if inspection.Outcome.Status == releasetransition.StatusOperatorActionRequired {
		return Prepared{}, publicReleaseInspectionError{
			cause: transitionOutcomeError(*inspection.Outcome), outcome: *inspection.Outcome,
			blockers: inspection.Blockers,
		}
	}
	consequences := slices.Clone(inspection.Assessment.Consequences)
	if request.Direction == releasetransition.DirectionActivatePrevious {
		consequences = append([]string{"reactivate the verified retained previous runtime"}, consequences...)
	}
	changed := inspection.Assessment.Changed
	if inspection.Resume != nil {
		changed = false
	}
	convergedOutcome := new(releasetransition.Outcome)
	return Prepared{
		Request: request,
		Action: map[bool]domain.ActionID{
			true: rollbackAction, false: "update.activate",
		}[request.Direction == releasetransition.DirectionActivatePrevious],
		Changed: changed, Consequences: consequences,
		RefreshConfigs:   !activationReconciliationOwned,
		ActiveLauncher:   filepath.Join(parsed.root, "current", "bin", "yard"),
		SourceRelease:    string(inspection.Outcome.Active),
		SourceVersion:    "",
		TargetRelease:    string(target.candidate.release),
		TargetVersion:    target.version,
		convergedOutcome: convergedOutcome,
		check: func(ctx context.Context) (releasetransition.Inspection, error) {
			checked, _, err := runtime.inspectCompletedTransition(ctx, request.RuntimeRoot, request.ConfigHome, request.Target, owner, request)
			return checked, err
		},
		run: func(ctx context.Context) error {
			ctx = selectionContext(ctx, parsed.selection)
			*convergedOutcome = releasetransition.Outcome{}
			if err := requirePreparedReleaseRoots(parsed, false); err != nil {
				return err
			}
			verifiedTarget, err := runtime.verifyPublishedCandidate(
				ctx, target.candidate, request.RuntimeRoot, &target.digest,
			)
			if err != nil {
				if parsed.selection != nil && ctx.Err() == nil {
					return staleRetainedSelection(request.RuntimeRoot, request.Target)
				}
				return fmt.Errorf("reverify target runtime: %w", err)
			}
			defer verifiedTarget.Close()
			if verifiedTarget.version != target.version {
				return fmt.Errorf("%w: target runtime version changed after inspection", domain.ErrPlanStale)
			}
			if verifiedTarget.registryDigest != target.registryDigest {
				return fmt.Errorf("%w: target runtime registry changed after inspection", domain.ErrPlanStale)
			}
			if parsed.selection != nil || inspection.Resume == nil || request.Direction == releasetransition.DirectionActivatePrevious {
				if err := runtime.inspectRollbackCompatibility(ctx, verifiedTarget, request, parsed.selection); err != nil {
					return err
				}
			}
			verifiedOwner := verifiedTarget
			if owner.candidate.release != target.candidate.release {
				verifiedOwner, err = runtime.verifyPublishedCandidate(
					ctx, owner.candidate, request.RuntimeRoot, &owner.digest,
				)
				if err != nil {
					return fmt.Errorf("reverify transition owner: %w", err)
				}
				defer verifiedOwner.Close()
				if verifiedOwner.version != owner.version {
					return fmt.Errorf("%w: transition owner version changed after inspection", domain.ErrPlanStale)
				}
			}
			if parsed.expectedLinks != nil {
				observed, err := runtime.inspectRuntimeLinks(parsed.root)
				if err != nil || observed != *parsed.expectedLinks {
					if parsed.selection != nil {
						return staleRetainedSelection(request.RuntimeRoot, request.Target)
					}
					return fmt.Errorf("%w: runtime links changed after inspection", domain.ErrPlanStale)
				}
			}
			grant := releasetransition.Authorization("")
			if inspection.Resume == nil && inspection.Assessment.Changed {
				var grantErr error
				grant, grantErr = newReleaseTransitionGrant()
				if grantErr != nil {
					return grantErr
				}
			}
			request.Mode = releasetransition.ProcessConverge
			request.Execution = &releasetransition.Execution{
				Plan: inspection.Plan, Authorization: grant,
			}
			converged, convergeErr := runtime.invokePreparedTransitionExecution(ctx, verifiedOwner, request, grant, recoveryRequest)
			if convergeErr != nil {
				return convergeErr
			}
			if converged.Outcome == nil || converged.Inspection != nil {
				return errors.New("candidate returned an invalid release transition outcome")
			}
			goal := releasetransition.Goal{
				Target: request.Target, Direction: request.Direction,
			}
			if err := releasetransition.ValidateProcessConvergence(goal, inspection, *converged.Outcome); err != nil {
				return fmt.Errorf("candidate returned an inconsistent release transition outcome: %w", err)
			}
			if converged.Outcome.Status != releasetransition.StatusReady {
				if converged.Outcome.Code == releasetransition.CodePlanStale {
					request.Mode = releasetransition.ProcessInspect
					request.Execution = nil
					rechecked, recheckErr := runtime.invokePreparedTransitionExecution(ctx, verifiedOwner, request, "", recoveryRequest)
					if recheckErr != nil {
						return recheckErr
					}
					if rechecked.Inspection == nil || rechecked.Outcome != nil {
						return errors.New("candidate returned an invalid release reinspection")
					}
					if err := releasetransition.ValidateProcessInspection(goal, *rechecked.Inspection); err != nil {
						return fmt.Errorf("candidate returned an inconsistent release reinspection: %w", err)
					}
					if rechecked.Inspection.Outcome.Status == releasetransition.StatusReady {
						return nil
					}
					outcome := *converged.Outcome
					outcome.Retry = CurrentReleaseRetry(outcome)
					return transitionOutcomeError(outcome)
				}
				return transitionOutcomeError(*converged.Outcome)
			}
			if converged.ActivationReconciliationOwned {
				*convergedOutcome = *converged.Outcome
				convergedOutcome.Warnings = slices.Clone(converged.Outcome.Warnings)
			}
			return nil
		},
	}, nil
}

func sameProtectedSnapshot(
	left releasetransition.ProtectedSnapshot,
	right releasetransition.ProtectedSnapshot,
) bool {
	return left.Exists == right.Exists && left.Fingerprint == right.Fingerprint &&
		bytes.Equal(left.Payload, right.Payload)
}

func (runtime *Runtime) writeInspection(parsed options, value any) error {
	if len(parsed.updatePath) != 0 {
		// The report describes the first hop; name the whole path with it.
		// Standard output stays one JSON document.
		if !parsed.json && runtime.config.Stderr != nil {
			fmt.Fprintf(runtime.config.Stderr, "Update path: %s\n", releasetransition.RenderUpdatePath(parsed.updatePath))
		}
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			return err
		}
		if fields["updatePath"], err = json.Marshal(parsed.updatePath); err != nil {
			return err
		}
		value = fields
	}
	encoder := json.NewEncoder(runtime.config.Stdout)
	if !parsed.json {
		encoder.SetIndent("", "  ")
	}
	return encoder.Encode(value)
}

func (runtime *Runtime) configurationState() []config.ConfigurationState {
	if runtime.config.ConfigurationState == nil {
		return nil
	}
	return runtime.config.ConfigurationState()
}

func (runtime *Runtime) preparePublicInspectionOutcome(parsed options, outcome releasetransition.Outcome, causes ...error) Prepared {
	return Prepared{
		Action: "update.check",
		run: func(context.Context) error {
			var detail rollbackConfigDetails
			if runtime.config.Stderr != nil && errors.As(domain.CollectRefusals(causes...), &detail) {
				fmt.Fprintln(runtime.config.Stderr, detail)
			}
			return runtime.writeInspection(parsed, struct {
				Outcome       releasetransition.Outcome   `json:"outcome"`
				Configuration []config.ConfigurationState `json:"configuration,omitempty"`
			}{Outcome: outcome, Configuration: runtime.configurationState()})
		},
	}
}

func installerSupportsPublishOnly(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false, errors.New("runtime installer is not a regular file")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false, errors.New("runtime installer changed while opening")
	}
	payload, err := io.ReadAll(io.LimitReader(file, 1<<20+1))
	if err != nil {
		return false, err
	}
	if len(payload) > 1<<20 {
		return false, errors.New("runtime installer is too large")
	}
	return bytes.Contains(payload, []byte("--publish-only")), nil
}

type publishedCandidate struct {
	release releasetransition.ReleaseID
	root    string
}

func (runtime *Runtime) progress(options options, format string, arguments ...any) {
	if !options.check && !options.quiet && runtime.config.Progress != nil {
		fmt.Fprintf(runtime.config.Progress, format+"\n", arguments...)
	}
}

func (runtime *Runtime) publishCandidate(
	ctx context.Context,
	options options,
) (publishedCandidate, string, error) {
	osName, arch := goruntime.GOOS, goruntime.GOARCH
	if osName != "linux" || arch != "amd64" && arch != "arm64" {
		return publishedCandidate{}, "", fmt.Errorf("unsupported platform %s/%s", osName, arch)
	}
	name := fmt.Sprintf("subyard-%s-%s-%s.tar.gz", options.version, osName, arch)
	directory := filepath.Join(options.cache, options.version)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return publishedCandidate{}, "", err
	}
	paths := make([]string, 4)
	for index, suffix := range []string{"", ".sha256", ".manifest.json", ".provenance.json"} {
		paths[index] = filepath.Join(directory, name+suffix)
		if !options.offline {
			runtime.progress(options, "Downloading %s...", name+suffix)
		}
		if err := runtime.fetch(ctx, options, name+suffix, paths[index]); err != nil {
			return publishedCandidate{}, "", fmt.Errorf(
				"release download failed; current runtime was not changed: %w", err,
			)
		}
	}
	runtime.progress(options, "Verifying and unpacking release %s...", options.version)
	target, digest, err := releaseBundleIdentity(options.version, paths[0])
	if err != nil {
		return publishedCandidate{}, "", fmt.Errorf("derive downloaded release identity: %w", err)
	}
	var output bytes.Buffer
	if err := runtime.installWithOutput(ctx, &output,
		"--runtime-root", options.root, "--publish-only",
		"--bundle", paths[0], "--checksum", paths[1],
		"--manifest", paths[2], "--provenance", paths[3],
	); err != nil {
		return publishedCandidate{}, "", err
	}
	if strings.TrimSpace(output.String()) != target {
		return publishedCandidate{}, "", errors.New("installer returned an unexpected published release identity")
	}
	release := releasetransition.ReleaseID(strings.TrimPrefix(target, "releases/"))
	root := filepath.Join(options.root, target)
	return publishedCandidate{release: release, root: root}, digest, nil
}

func newReleaseTransitionGrant() (releasetransition.Authorization, error) {
	var value [32]byte
	if _, err := crand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate release transition authorization: %w", err)
	}
	return releasetransition.Authorization("grant-v1-" + hex.EncodeToString(value[:])), nil
}

type transitionOutcomeFailure struct {
	outcome releasetransition.Outcome
}

// TransitionOutcome returns the validated public outcome retained by a release failure.
func TransitionOutcome(err error) (releasetransition.Outcome, bool) {
	var failure transitionOutcomeFailure
	if !errors.As(err, &failure) {
		return releasetransition.Outcome{}, false
	}
	return failure.outcome, true
}

func transitionOutcomeError(outcome releasetransition.Outcome) error {
	return transitionOutcomeFailure{outcome: outcome}
}

func (failure transitionOutcomeFailure) Error() string {
	outcome := failure.outcome
	previous := "none"
	if outcome.Previous != nil {
		previous = string(*outcome.Previous)
	}
	transaction := "none"
	if outcome.Transaction != nil {
		transaction = string(*outcome.Transaction)
	}
	return fmt.Sprintf(
		"release transition %s: code=%s active=%s previous=%s target=%s transaction=%s; %s; next: %s",
		outcome.Status, outcome.Code, outcome.Active, previous, outcome.Target,
		transaction, outcome.Message, outcome.Retry,
	)
}

type options struct {
	selection                                               *releaseSelection
	expectedLinks                                           *runtimeLinkSnapshot
	channel, version, root, cache, repository, baseURL, tag string
	offline, check, rollback, force, versionExplicit, json  bool
	rootExplicit, quiet                                     bool
	// updatePath is the walk whose first hop this preparation selects.
	updatePath []string
	// rerun plans this same command again.
	rerun func(context.Context) (Prepared, error)
}

func (runtime *Runtime) prepareHelp() Prepared {
	return Prepared{Action: "update.help", run: func(context.Context) error {
		fmt.Fprintln(runtime.config.Stdout, "Usage: yard update [--check [--json]] [--version VERSION] [--offline] [--rollback] [--force]")
		return nil
	}}
}

type runtimeLinkState struct {
	present bool
	target  string
}

type runtimeLinkSnapshot struct {
	current  runtimeLinkState
	previous runtimeLinkState
}

func (runtime *Runtime) inspectRuntimeLinks(root string) (runtimeLinkSnapshot, error) {
	current, err := inspectRuntimeLink(root, "current")
	if err != nil {
		return runtimeLinkSnapshot{}, err
	}
	previous, err := inspectRuntimeLink(root, "previous")
	if err != nil {
		return runtimeLinkSnapshot{current: current}, err
	}
	snapshot := runtimeLinkSnapshot{current: current, previous: previous}
	return snapshot, nil
}

func releaseLinksFromRuntimeSnapshot(snapshot runtimeLinkSnapshot) releasetransition.ReleaseLinks {
	links := releasetransition.ReleaseLinks{}
	if snapshot.current.present {
		links.Active = releasetransition.ReleaseID(strings.TrimPrefix(snapshot.current.target, "releases/"))
	}
	if snapshot.previous.present {
		previous := releasetransition.ReleaseID(strings.TrimPrefix(snapshot.previous.target, "releases/"))
		links.Previous = &previous
	}
	return links
}

func validateRuntimeEngine(root string, state runtimeLinkState) error {
	engine := filepath.Join(root, state.target, "bin", "yard-engine")
	info, err := os.Lstat(engine)
	if err != nil {
		return config.OwnerMetadataError(engine, "runtime yard-engine", config.MetadataAccessReason(err), "", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o111 == 0 {
		return config.OwnerMetadataError(engine, "runtime yard-engine", "has no executable yard-engine; "+config.FileMetadata(info)+"; required type=regular, executable mask nonzero (mask=0111)", "", nil)
	}
	return nil
}

func inspectRuntimeLink(root, name string) (runtimeLinkState, error) {
	path := filepath.Join(root, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return runtimeLinkState{}, nil
	}
	if err != nil {
		return runtimeLinkState{}, fmt.Errorf("inspect runtime %s link: %w", name, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return runtimeLinkState{}, fmt.Errorf("runtime %s must be a symbolic link", name)
	}
	target, err := os.Readlink(path)
	if err != nil {
		return runtimeLinkState{}, fmt.Errorf("read runtime %s link: %w", name, err)
	}
	clean := filepath.Clean(target)
	relative := strings.TrimPrefix(target, "releases/")
	if clean != target || filepath.IsAbs(target) || !strings.HasPrefix(target, "releases/") ||
		relative == "" || relative == "." || relative == ".." || strings.HasPrefix(relative, "../") {
		return runtimeLinkState{}, fmt.Errorf("runtime %s link has an unsafe target", name)
	}
	destinationInfo, err := os.Stat(filepath.Join(root, target))
	if err != nil || !destinationInfo.IsDir() {
		return runtimeLinkState{}, fmt.Errorf("runtime %s link target is unavailable", name)
	}
	return runtimeLinkState{present: true, target: target}, nil
}

func (runtime *Runtime) parse(arguments []string) (options, bool, error) {
	home := runtime.config.Inputs.value("SUBYARD_HOME", runtime.config.Context)
	if home == "" {
		home = filepath.Join(runtime.config.Inputs.value("HOME", runtime.config.Context), ".subyard")
	}
	result := options{channel: "stable", root: filepath.Join(home, "runtime"), cache: filepath.Join(home, "releases"),
		repository: first(runtime.config.Inputs.value("YARD_RELEASE_REPOSITORY", runtime.config.Context), "Subyard/Subyard"),
		version:    runtime.config.Inputs.value("YARD_RELEASE_VERSION", runtime.config.Context), baseURL: runtime.config.Inputs.value("YARD_RELEASE_BASE_URL", runtime.config.Context),
		tag: runtime.config.Inputs.value("YARD_RELEASE_TAG", runtime.config.Context)}
	if value := runtime.config.Inputs.value("YARD_RUNTIME_ROOT", runtime.config.Context); value != "" {
		result.root = value
	}
	if value := runtime.config.Inputs.value("YARD_RELEASE_CACHE", runtime.config.Context); value != "" {
		result.cache = value
	}
	for index := 0; index < len(arguments); index++ {
		switch arguments[index] {
		case "--channel", "--version", "--runtime-root":
			index++
			if index >= len(arguments) || strings.HasPrefix(arguments[index], "-") {
				return result, false, domain.UsageError{Cause: fmt.Errorf("%s needs a value", arguments[index-1])}
			}
			switch arguments[index-1] {
			case "--channel":
				result.channel = arguments[index]
			case "--version":
				result.version = arguments[index]
				result.versionExplicit = true
			case "--runtime-root":
				result.root = arguments[index]
				result.rootExplicit = true
			}
		case "--offline":
			result.offline = true
		case "--check":
			result.check = true
		case "--json":
			result.json = true
		case "--rollback":
			result.rollback = true
		case "--force":
			result.force = true
		case "-y", "--yes":
		case "-h", "--help":
			return result, true, nil
		default:
			return result, false, domain.UsageError{Cause: fmt.Errorf("unknown option %q", arguments[index])}
		}
	}
	if result.json && !result.check {
		return result, false, domain.UsageError{Cause: errors.New("--json requires --check")}
	}
	if result.channel != "stable" {
		return result, false, domain.UsageError{Cause: fmt.Errorf("unsupported channel %q", result.channel)}
	}
	if result.rollback && (result.offline || result.check || result.force || result.version != "") {
		return result, false, domain.UsageError{Cause: errors.New("--rollback cannot be combined with update options")}
	}
	validatedRoot, err := validateReleaseRoot(result.root, "runtime root")
	if err != nil {
		return result, false, err
	}
	validatedCache, err := validateReleaseRoot(result.cache, "release cache")
	if err != nil {
		return result, false, err
	}
	result.root = validatedRoot
	result.cache = validatedCache
	return result, false, nil
}

func validateReleaseRoot(path, name string) (string, error) {
	clean := filepath.Clean(path)
	if path == "" || !filepath.IsAbs(path) || clean == string(filepath.Separator) {
		return "", fmt.Errorf("%s must be an absolute non-root path", name)
	}
	current := string(filepath.Separator)
	components := strings.Split(strings.TrimPrefix(clean, string(filepath.Separator)), string(filepath.Separator))
	operatorUID := uint32(os.Getuid())
	privateAncestor := false
	for index, component := range components {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return clean, nil
		}
		if err != nil {
			return "", fmt.Errorf("inspect %s path %s: %w", name, current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("%s path has a symlink or non-directory ancestor: %s", name, current)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 && stat.Uid != operatorUID {
			return "", fmt.Errorf("%s path has unsafe ownership: %s", name, current)
		}
		final := index == len(components)-1
		stickySystemAncestor := stat.Uid == 0 && info.Mode()&os.ModeSticky != 0 && !final
		containedOperatorAncestor := stat.Uid == operatorUID && privateAncestor && !final
		if info.Mode().Perm()&0o022 != 0 && !stickySystemAncestor && !containedOperatorAncestor {
			return "", fmt.Errorf("%s path has unsafe permissions: %s", name, current)
		}
		if stat.Uid == operatorUID && info.Mode().Perm()&0o077 == 0 {
			privateAncestor = true
		}
		if final && stat.Uid != operatorUID {
			return "", fmt.Errorf("%s is not operator-owned: %s", name, current)
		}
	}
	return clean, nil
}

func requirePreparedReleaseRoots(options options, requireCache bool) error {
	for _, root := range []struct {
		path, name string
	}{
		{path: options.root, name: "runtime root"},
		{path: options.cache, name: "release cache"},
	} {
		if root.name == "release cache" && !requireCache {
			continue
		}
		validated, err := validateReleaseRoot(root.path, root.name)
		if err != nil || validated != root.path {
			if err != nil {
				return fmt.Errorf("%w: %s changed after planning: %v", domain.ErrPlanStale, root.name, err)
			}
			return fmt.Errorf("%w: %s changed after planning", domain.ErrPlanStale, root.name)
		}
	}
	return nil
}

func releaseBundleIdentity(version, bundle string) (string, string, error) {
	file, err := openReleaseBundle(bundle)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", "", err
	}
	encoded := hex.EncodeToString(digest.Sum(nil))
	return filepath.Join("releases", version+"-"+encoded[:12]), encoded, nil
}

func openReleaseBundle(bundle string) (*os.File, error) {
	info, err := os.Lstat(bundle)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("downloaded release bundle is not a regular file")
	}
	file, err := os.OpenFile(bundle, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		file.Close()
		return nil, errors.New("downloaded release bundle changed while opening")
	}
	return file, nil
}

func releaseMigrationEnvironment(
	inputs CommandInputs,
	context RuntimeContext,
	repositoryRoot string,
	runtimeRoot string,
) []string {
	environment := inputs.environment(context)
	delete(environment, "YARD_ENGINE_PATH")
	delete(environment, "SUBYARD_RELEASE_TRANSITION_GRANT_FD")
	environment["SUBYARD_REPOSITORY_ROOT"] = repositoryRoot
	environment["YARD_RUNTIME_ROOT"] = runtimeRoot
	environment["SUBYARD_INTERNAL_MIGRATION_CHILD"] = "1"
	return commandEnvironment(environment)
}

func (runtime *Runtime) fetch(ctx context.Context, options options, name, destination string) error {
	if options.offline {
		info, err := os.Lstat(destination)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("cached release asset is unavailable")
		}
		return nil
	}
	// The destination is checked at publication, after the source, as the rename was before.
	pending, err := safefs.Create(destination, safefs.Options{TempPattern: ".download-*", CheckAtPublish: true})
	if err != nil {
		return err
	}
	defer pending.Abort()
	temporary := pending.File()
	var reader io.ReadCloser
	if strings.HasPrefix(options.baseURL, "file://") {
		reader, err = os.Open(filepath.Join(strings.TrimPrefix(options.baseURL, "file://"), name))
	} else {
		url := options.baseURL
		if url == "" {
			url = fmt.Sprintf("https://github.com/%s/releases/download/%s", options.repository, options.tag)
		}
		if !strings.HasPrefix(url, "https://") {
			return errors.New("release base URL must use https:// or file://")
		}
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(url, "/")+"/"+name, nil)
		if requestErr != nil {
			return requestErr
		}
		response, requestErr := runtime.config.HTTPClient.Do(request)
		if requestErr != nil {
			return requestErr
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return fmt.Errorf("download returned %s", response.Status)
		}
		reader = response.Body
	}
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(temporary, reader)
	closeReaderErr := reader.Close()
	var syncFileErr error
	if copyErr == nil && closeReaderErr == nil {
		syncFileErr = temporary.Sync()
	}
	closeFileErr := temporary.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeReaderErr != nil {
		return closeReaderErr
	}
	if syncFileErr != nil {
		return syncFileErr
	}
	if closeFileErr != nil {
		return closeFileErr
	}
	return pending.Commit()
}

func (runtime *Runtime) latestTag(ctx context.Context, repository string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://github.com/"+repository+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	// Keep the caller's transport, timeout and redirect policy without mutating
	// its client. Reject insecure hops before sending another request.
	client := *runtime.config.HTTPClient
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many latest release redirects")
		}
		if runtime.config.HTTPClient.CheckRedirect != nil {
			if err := runtime.config.HTTPClient.CheckRedirect(request, via); err != nil {
				return err
			}
		}
		if request.URL.Scheme != "https" {
			return errors.New("latest release redirects must use https")
		}
		if request.URL.Host != "github.com" || request.URL.User != nil {
			return errors.New("latest release redirects must stay on github.com")
		}
		// GitHub canonicalizes renamed/transferred repositories through their
		// latest endpoint. Keep tag validation bound to that canonical repository.
		parts := strings.Split(request.URL.EscapedPath(), "/")
		if len(parts) == 5 && parts[1] != "" && parts[2] != "" &&
			parts[3] == "releases" && parts[4] == "latest" &&
			request.URL.RawQuery == "" && !request.URL.ForceQuery && request.URL.Fragment == "" {
			repository = parts[1] + "/" + parts[2]
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("could not resolve the stable release: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests ||
		(response.StatusCode == http.StatusForbidden &&
			(response.Header.Get("X-RateLimit-Remaining") == "0" || response.Header.Get("Retry-After") != "")) {
		return "", &releaseRateLimitError{
			StatusCode: response.StatusCode,
			Reset:      response.Header.Get("X-RateLimit-Reset"),
			RetryAfter: response.Header.Get("Retry-After"),
		}
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub latest release request returned %s", response.Status)
	}
	if response.Request == nil || response.Request.URL == nil {
		return "", errors.New("latest release response has no redirect URL")
	}
	resolved := response.Request.URL
	parts := strings.Split(resolved.EscapedPath(), "/")
	if resolved.Scheme != "https" || resolved.Host != "github.com" || resolved.User != nil ||
		resolved.RawQuery != "" || resolved.ForceQuery || resolved.Fragment != "" ||
		len(parts) != 6 || !strings.EqualFold(parts[1]+"/"+parts[2], repository) ||
		parts[3] != "releases" || parts[4] != "tag" {
		return "", errors.New("latest release redirect does not name a valid stable release tag")
	}
	components := strings.Split(strings.TrimPrefix(parts[5], "v"), ".")
	if len(components) != 3 {
		return "", errors.New("latest release redirect does not name a valid stable release tag")
	}
	var version [3]uint64
	for index, component := range components {
		value, err := strconv.ParseUint(component, 10, 64)
		if err != nil {
			return "", errors.New("latest release redirect does not name a valid stable release tag")
		}
		version[index] = value
	}
	// Only reconstructed integers leave this HTTP boundary for filesystem paths.
	tag := fmt.Sprintf("v%d.%d.%d", version[0], version[1], version[2])
	if tag != parts[5] {
		return "", errors.New("latest release redirect does not name a valid stable release tag")
	}
	return tag, nil
}

type releaseRateLimitError struct {
	StatusCode int
	Reset      string
	RetryAfter string
}

func (failure *releaseRateLimitError) Error() string {
	message := fmt.Sprintf("GitHub rate limit refused latest release request (HTTP %d)", failure.StatusCode)
	if failure.Reset != "" {
		message += " (reset at Unix time " + failure.Reset + ")"
	} else {
		message += " (reset time unavailable)"
	}
	if failure.RetryAfter != "" {
		retryAfter := failure.RetryAfter
		if _, err := strconv.ParseUint(retryAfter, 10, 64); err == nil {
			retryAfter += " seconds"
		}
		message += " (retry after " + retryAfter + ")"
	}
	return message
}

func (runtime *Runtime) installWithOutput(
	ctx context.Context,
	stdout io.Writer,
	arguments ...string,
) error {
	command := exec.CommandContext(ctx, runtime.config.Installer, arguments...)
	command.Env = commandEnvironment(runtime.config.Inputs.environment(runtime.config.Context))
	// This leaf is used only for the verified private draft prepared above.
	// Its runtime scope must not claim the canonical bootstrap inventory.
	command.Env = append(command.Env, "SUBYARD_INSTALL_RUNTIME_SCOPE=private-draft")
	home := runtime.config.Inputs.value("SUBYARD_HOME", runtime.config.Context)
	if home == "" {
		home = filepath.Join(runtime.config.Inputs.value("HOME", runtime.config.Context), ".subyard")
	}
	owner, borrowErr := uninstall.BorrowOwnerLock(home)
	if borrowErr != nil {
		return borrowErr
	}
	if owner != nil {
		defer owner.Close()
		epoch, epochErr := uninstall.ReadOwnerEpoch(home)
		if epochErr != nil {
			return epochErr
		}
		command.ExtraFiles = []*os.File{owner}
		command.Env = append(command.Env, "SUBYARD_INSTALL_OWNER_FD=3", fmt.Sprintf("SUBYARD_INSTALL_OWNER_EPOCH=%d", epoch))
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	command.WaitDelay = 2 * time.Second
	command.Stdout = stdout
	command.Stderr = runtime.config.Stderr
	return command.Run()
}

func commandEnvironment(values map[string]string) []string {
	if values == nil {
		return os.Environ()
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}

func safeVersion(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character != '.' && character != '_' && character != '+' && character != '-' && (character < '0' || character > '9') && (character < 'A' || character > 'Z') && (character < 'a' || character > 'z') {
			return false
		}
	}
	return true
}

func first(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func releaseDecisionConsequence(decision releasetransition.RedactedDecision) string {
	if strings.HasPrefix(decision.Scope, "yard.") {
		return "yard " + strings.TrimPrefix(decision.Scope, "yard.") + ": " + decision.Resource + " " + decision.Result
	}
	kind := "setting"
	if decision.Scope == "activation" {
		kind = "runtime"
	}
	consequence := fmt.Sprintf("%s %s %s %s", decision.Decision, decision.Scope, kind, decision.Resource)
	if decision.Result != "" {
		consequence += " to " + decision.Result
	}
	return consequence
}
