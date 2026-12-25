package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// newReleaseActivation reports whether a request activates another release, or
// resumes the exact incomplete cross-release journal after that activation.
// Service registration binds only then; the service update instead follows
// the broker engine identity on every gate.
func (cli *CLI) newReleaseActivation(request releasetransition.ProcessRequest) bool {
	links, err := releasetransition.NewRuntimeLinkStore(request.RuntimeRoot)
	if err != nil {
		return false
	}
	active, err := links.Observe()
	if err != nil || request.Direction != releasetransition.DirectionActivateTarget {
		return false
	}
	if active.Active != request.Target {
		return true
	}
	store, err := releasetransition.NewPOSIXV2Store(request.ConfigHome)
	if err != nil {
		return false
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil || !snapshot.Exists {
		return false
	}
	journal, err := releasetransition.ParseJournal(snapshot.Payload)
	return err == nil && journal.Checkpoint != releasetransition.JournalComplete &&
		journal.Goal == (releasetransition.Goal{Target: request.Target, Direction: request.Direction}) &&
		journal.Releases.From != journal.Releases.Target
}

// activationService returns the profile whose infrastructure service binds the
// native stage owner with this activation ID.
func (cli *CLI) activationService(activation string) (profile.Definition, bool) {
	for _, definition := range cli.catalog.Profiles() {
		if service := definition.InfrastructureService; service != nil && service.RegistrationActivation == activation {
			return definition, true
		}
	}
	return profile.Definition{}, false
}

// serviceStageApplicability observes the service default yard when it is a
// local runtime with the declared settings. A stopped runtime without running
// intent and an unfinished init are left to their own lifecycle. Settings
// without a finished runtime carry a warning that names the reinstall.
func (cli *CLI) serviceStageApplicability(ctx context.Context, activation string, names []string, load func(string) (config.Loaded, error)) (activationApplicability, error) {
	definition, ok := cli.activationService(activation)
	if !ok || !slices.Contains(names, definition.InfrastructureService.DefaultYard) {
		return activationApplicability{state: "absent"}, nil
	}
	loaded, err := load(definition.InfrastructureService.DefaultYard)
	if err != nil {
		return activationApplicability{}, err
	}
	if loaded.Context.AccessKind != domain.AccessLocal || !definition.InfrastructureService.Matches(loaded.Environment) {
		return activationApplicability{state: "absent"}, nil
	}
	yard := loaded.Context.YardName
	incus, _ := cli.statusPorts()
	instance, err := incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		warning, err := cli.serviceRuntimeMissing(definition, yard)
		if err != nil {
			return activationApplicability{}, err
		}
		return activationApplicability{state: "absent", declared: "active", warnings: []string{warning}}, nil
	}
	if err != nil && ports.LocalInstallationAbsent(incus) {
		return activationApplicability{state: "absent"}, nil
	}
	if err != nil {
		return activationApplicability{}, err
	}
	result := activationApplicability{state: "inactive", target: yard}
	if cli.serviceYardUninitialized(configTarget{Name: yard, Loaded: loaded}, instance) {
		service := definition.InfrastructureService
		pool, err := cli.serviceYardPool(service.ID, yard)
		if err != nil {
			return activationApplicability{}, err
		}
		result.warnings = []string{fmt.Sprintf("service %s in yard %s has not finished installing; run %s", service.ID, yard, serviceInstallCommand(service.ID, yard, pool))}
		result.declared = "active"
		return result, nil
	}
	switch {
	case strings.EqualFold(instance.Status, "running"), application.InstanceStoppedForRunningIntent(instance):
	case strings.EqualFold(instance.Status, "stopped"):
		return result, nil
	default:
		return activationApplicability{}, fmt.Errorf("yard %s is in unsupported state %q", yard, instance.Status)
	}
	result.state, result.applies = "active", true
	return result, nil
}

// serviceYardUninitialized is the release decision for a service default yard,
// made once per engine process like every other owner's. Outside release work
// the instance decides.
func (cli *CLI) serviceYardUninitialized(target configTarget, instance ports.InstanceInfo) bool {
	if cli.activation == nil {
		return instanceUninitialized(target, instance)
	}
	return cli.noteYardUninitialized(target, instance)
}

// serviceRuntimeMissing names the command that reinstalls a service runtime
// whose settings remain; it replaces a registration left by an interrupted
// teardown. Without a registration the pool is no longer recorded, so
// the default pool is named.
func (cli *CLI) serviceRuntimeMissing(definition profile.Definition, yard string) (string, error) {
	service := definition.InfrastructureService
	records, err := cli.serviceYardRecords(service.ID, yard)
	if err != nil {
		return "", err
	}
	if len(records) != 0 {
		pool := records[0].Pool
		return fmt.Sprintf("service %s has no runtime in yard %s but keeps its registration; run %s", service.ID, yard, serviceInstallCommand(service.ID, yard, pool)), nil
	}
	return fmt.Sprintf("service %s has no runtime in yard %s; run %s", service.ID, yard, serviceInstallCommand(service.ID, yard, "default")), nil
}

// serviceYardRecords lists a service's registrations of one yard.
func (cli *CLI) serviceYardRecords(id, yard string) ([]ownerservice.Registration, error) {
	home, _, _, err := cli.servicePaths()
	if err != nil {
		return nil, err
	}
	records, err := (ownerservice.Registry{Root: filepath.Join(home, "services")}).List(id)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(records, func(record ownerservice.Registration) bool { return record.Yard != yard }), nil
}

// serviceYardPool is the pool of a yard's single registration, or the default.
func (cli *CLI) serviceYardPool(id, yard string) (string, error) {
	records, err := cli.serviceYardRecords(id, yard)
	if err != nil || len(records) != 1 {
		return "default", err
	}
	return records[0].Pool, nil
}

func serviceInstallArguments(id, yard, pool string) []string {
	arguments := []string{"service", "install", id, "--yard", yard}
	if pool != "default" {
		arguments = append(arguments, "--pool", pool)
	}
	return arguments
}

func serviceInstallCommand(id, yard, pool string) string {
	return "yard " + strings.Join(serviceInstallArguments(id, yard, pool), " ")
}

func serviceRemoveCommand(id, pool string) string {
	if pool != "default" {
		return "yard service remove " + id + " --pool " + pool
	}
	return "yard service remove " + id
}

// serviceUpdate guards the in-place update of a service runtime whose engine
// differs from the target release's. It refuses a registration that does not
// prove this installation's ownership and asks before work that is live.
type serviceUpdate struct {
	cli        *CLI
	configHome string
	definition profile.Definition
	// target and operation scope a kept runtime to this update.
	target    releasetransition.ReleaseID
	operation string
	consent   liveWorkConsent
	// liveWork reads the runtime's live work; nil uses the profile handler.
	liveWork func(context.Context, *serviceSelection) []audit.ServiceLiveWork
	// kept is why this process left the runtime with its previous engine.
	kept string
}

const serviceLiveWorkKept = "the operator kept its live work during this update"

// serviceUpdatePlan is empty for an unregistered runtime, which the stage
// registers after its update. A refusal keeps the runtime and its engine.
type serviceUpdatePlan struct {
	selection *serviceSelection
	loaded    config.Loaded
	refusal   error
}

// serviceEngineObserver reports whether a stage's installed engine differs
// from the target release's; other drift needs no ownership proof.
type serviceEngineObserver interface {
	StageEngineChanged(context.Context, ports.ReconcileStageID) (bool, error)
}

var _ serviceEngineObserver = reconcileruntime.Runtime{}

func stageEngineChanged(ctx context.Context, platform ports.ReconcileStageRunner, stage ports.ReconcileStageID) (bool, error) {
	observer, ok := platform.(serviceEngineObserver)
	if !ok {
		return false, nil
	}
	return observer.StageEngineChanged(ctx, stage)
}

// assess proves the exact registered owner before any effect. Each ownership
// finding is collected independently and leaves the runtime as it is; a
// failed read is an error that blocks the stage for a retry.
func (update *serviceUpdate) assess(ctx context.Context, yard string) (serviceUpdatePlan, error) {
	cli, service := update.cli, update.definition.InfrastructureService
	home, _, owner, err := cli.servicePaths()
	if err != nil {
		return serviceUpdatePlan{}, err
	}
	registry := ownerservice.Registry{Root: filepath.Join(home, "services")}
	records, err := cli.serviceYardRecords(service.ID, yard)
	if err != nil {
		return serviceUpdatePlan{}, err
	}
	if len(records) == 0 {
		return serviceUpdatePlan{}, nil
	}
	loaded, err := cli.resolveReleaseTransitionContext(ctx, yard, update.configHome)
	if err != nil {
		return serviceUpdatePlan{}, err
	}
	record := records[0]
	selection := &serviceSelection{definition: update.definition, record: record, registry: registry, publication: filepath.Join(home, service.RouteRoot, "services")}
	var findings []error
	if len(records) > 1 {
		findings = append(findings, fmt.Errorf("yard %s has %d registrations", yard, len(records)))
	}
	if record.Owner != owner {
		findings = append(findings, fmt.Errorf("its registration belongs to installation %s", record.Owner))
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		findings = append(findings, errors.New("its yard is not a local runtime"))
	} else {
		uuid, ownership, err := cli.serviceRuntime(ctx, loaded, update.definition)
		var unproven serviceRuntimeUnproven
		switch {
		case errors.As(err, &unproven):
			findings = append(findings, err)
		case err != nil:
			return serviceUpdatePlan{}, err
		case uuid != record.UUID || ownership != record.Ownership || loaded.Context.IncusProject != record.Project || loaded.Context.YardInstanceName != record.Instance:
			findings = append(findings, errors.New("its infrastructure service runtime changed"))
		}
	}
	return serviceUpdatePlan{selection: selection, loaded: loaded, refusal: domain.CollectRefusals(findings...)}, nil
}

func serviceUpdateConsequencePrefix(service string) string {
	return "update service " + service + " in yard "
}

func (update *serviceUpdate) consequences(plan serviceUpdatePlan) []string {
	record := plan.selection.record
	lines := []string{serviceUpdateConsequencePrefix(record.Service) + record.Yard + " in place for the new release. " +
		"Its runtime, leases, VMs, open SSH sessions and settings stay"}
	// The work itself is read before the update, so it never makes a plan stale.
	if update.liveWork != nil || plan.selection.definition.InfrastructureService.LiveWorkHandler != "" {
		lines = append(lines, fmt.Sprintf("if service %s in yard %s has live work when it is updated, a separate question, default no, decides whether to update it now", record.Service, record.Yard))
	}
	return lines
}

// admit rechecks the exact owner and asks about live work immediately before
// the update. A no keeps the runtime and its previous engine for this update.
func (update *serviceUpdate) admit(ctx context.Context, plan serviceUpdatePlan) (bool, error) {
	if err := update.cli.checkServiceSelection(ctx, plan.loaded, plan.selection); err != nil {
		return false, err
	}
	var items []audit.ServiceLiveWork
	if update.liveWork != nil {
		items = update.liveWork(ctx, plan.selection)
	} else {
		items = update.cli.observeServiceLiveWork(ctx, plan.selection)
	}
	if len(items) == 0 {
		return true, nil
	}
	record := plan.selection.record
	proceed, err := update.consent.interrupt(ctx, describeLiveWork(record.Service, record.Yard, items))
	if err == nil && !proceed {
		update.keep(record.Yard, "declined", "", serviceLiveWorkKept, items)
	}
	return proceed, err
}

// keptBefore reports an update that failed before it changed the runtime: the
// previous engine keeps working, so the rest of the release update continues.
func (update *serviceUpdate) keptBefore(yard string, err error) bool {
	// A joined error, as from a failed restore of the yard's power, is not kept.
	failure, ok := err.(*ports.StageNotStartedError)
	if !ok {
		return false
	}
	fmt.Fprintf(update.cli.options.Stderr, "service update: %v\n", err)
	update.keep(yard, "failure", failure.Code, ports.StageNotStartedReason(failure.Code), nil)
	return true
}

// keep leaves the runtime with its previous engine for the rest of this
// update and records why, so a later process of the same update agrees.
func (update *serviceUpdate) keep(yard, status, code, reason string, items []audit.ServiceLiveWork) {
	update.kept = reason
	if err := update.record(yard, status, code, items); err != nil {
		fmt.Fprintf(update.cli.options.Stderr, "service history: %v\n", err)
	}
	fmt.Fprintln(update.cli.options.Stderr, update.keptWarning(yard, reason))
}

// keptReason is why this update already kept the yard's runtime, in this
// process or an earlier one; empty when it did not.
func (update *serviceUpdate) keptReason(yard string) string {
	if update.kept != "" || update.operation == "" {
		return update.kept
	}
	home, _, _, err := update.cli.servicePaths()
	if err != nil {
		return ""
	}
	events, err := (audit.ServiceHistory{Home: home}).Read(audit.ServiceHistoryRetention)
	if err != nil {
		return ""
	}
	for _, event := range events {
		if event.Service != update.definition.InfrastructureService.ID || event.Yard != yard {
			continue
		}
		if event.OperationID != update.operation || event.TargetRelease != string(update.target) {
			return ""
		}
		if event.Status == "declined" {
			return serviceLiveWorkKept
		}
		return ports.StageNotStartedReason(event.ErrorCode)
	}
	return ""
}

// record appends a kept runtime and its live work to the owner's service history.
func (update *serviceUpdate) record(yard, status, code string, items []audit.ServiceLiveWork) error {
	home, _, _, err := update.cli.servicePaths()
	if err != nil {
		return err
	}
	operation := update.operation
	if operation == "" {
		operation = update.cli.ensureOperationID()
	}
	// The service yard and each item's yard are recorded with their IDs, so
	// a yard renamed later still finds its items.
	configHome, _, _, _ := update.cli.yardRenameRoots()
	yardID := func(name string) string {
		if !filepath.IsAbs(configHome) || !domain.SafeName(name) {
			return ""
		}
		id, _, _ := config.ReadYardIdentity(configHome, name)
		return id
	}
	items = append([]audit.ServiceLiveWork{}, items...)
	for index := range items {
		items[index].YardID = yardID(items[index].Yard)
	}
	event := audit.ServiceEvent{
		OperationID: operation, Service: update.definition.InfrastructureService.ID, Yard: yard, YardID: yardID(yard),
		Action: "update", Reason: "release-update", Status: status, ErrorCode: code,
		TargetRelease: string(update.target), LiveWork: items,
	}
	history := audit.ServiceHistory{Home: home}
	if clock := update.cli.options.Clock; clock != nil {
		history.Now = clock.Now
	}
	return history.Record(event)
}

func (update *serviceUpdate) keptWarning(yard, reason string) string {
	return fmt.Sprintf("service %s in yard %s keeps its previous engine: %s; yard update repeats its update", update.definition.InfrastructureService.ID, yard, reason)
}

// refusalWarning names the commands that replace a runtime this installation
// does not own.
func (update *serviceUpdate) refusalWarning(yard string, refusal error) string {
	id := update.definition.InfrastructureService.ID
	pool, err := update.cli.serviceYardPool(id, yard)
	if err != nil {
		pool = "default"
	}
	return fmt.Sprintf("service %s in yard %s keeps its previous engine: %v; replace it with %s, then %s", id, yard, refusal, serviceRemoveCommand(id, pool), serviceInstallCommand(id, yard, pool))
}

// bindServiceUpdate lets every activation, including same-release gates and
// rollback, prove and disclose the update of a service runtime.
func (cli *CLI) bindServiceUpdate(request releasetransition.ProcessRequest, reconcilers []releasetransition.V2ActivationReconciler) []releasetransition.V2ActivationReconciler {
	for _, owner := range reconcilers {
		stage, ok := owner.(*activationStageReconciler)
		if !ok {
			continue
		}
		if definition, declared := cli.activationService(stage.ID()); declared {
			stage.update = &serviceUpdate{
				cli: cli, configHome: request.ConfigHome, definition: definition,
				target: request.Target, operation: cli.ensureOperationID(), consent: cli.migrationLiveWorkConsent(),
			}
		}
	}
	return reconcilers
}

// legacyTestYardName is the pre-v0.11 test-yard name. Release work never loads
// it and its init refuses; the operator recreates it explicitly.
const (
	legacyTestYardName       = "e2e-yard"
	legacyTestYardRecreation = "yard -Y e2e-yard teardown --reset-config, then yard service install test-vms"
	legacyTestYardWarning    = legacyTestYardName + " requires recreation and is not updated; preserve other sessions' VMs; run " + legacyTestYardRecreation
)
